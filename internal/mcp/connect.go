package mcp

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/audit"
	"github.com/lukatedev/whosqu-agents/internal/mcp/sandbox"
	"github.com/lukatedev/whosqu-agents/internal/tools/safehttp"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	connectTimeout = 15 * time.Second
	maxFrameBytes  = 4 << 20 // one message, or one HTTP response
	maxTools       = 128
	maxPages       = 20
)

// ErrBlocked means the server does not match what the operator approved.
var ErrBlocked = errors.New("mcp: server blocked until the operator approves it")

// Info is what an operator reviews before approving a server.
type Info struct {
	Version      string
	BinarySHA256 string // command servers
	Manifest     string
	Tools        []*sdk.Tool // sorted by name; their text is untrusted
}

// Inspect connects to a server and reports the values to pin. It runs the
// configured command, so only an operator may ask for it. Existing binary pins
// are still enforced.
func Inspect(ctx context.Context, tenant core.TenantID, name string, s Server, secrets ext.TenantSecretResolver) (Info, error) {
	if !core.ValidTenantID(tenant) {
		return Info{}, core.ErrInvalidIdentity
	}
	if err := s.Validate(name); err != nil {
		return Info{}, err
	}
	var info Info
	if s.Command != "" {
		sum, err := sandbox.HashFile(s.Command)
		if err != nil {
			return info, err
		}
		if s.SHA256 == "" {
			s.SHA256 = sum
		}
		info.BinarySHA256 = sum
	}
	ctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	c, err := dial(ctx, tenant, s, secrets)
	if err != nil {
		return info, err
	}
	defer c.Close()
	if r := c.InitializeResult(); r != nil && r.ServerInfo != nil {
		info.Version = r.ServerInfo.Version
	}
	info.Tools, info.Manifest, err = manifest(ctx, c.ClientSession)
	return info, err
}

// conn is an open session and the secrets it was given.
type conn struct {
	*sdk.ClientSession
	secrets []string
	idle    func()
	proc    *process // stdio servers only
}

// redactedStderrTail returns diagnostics safe to pass to the logger.
func (p *process) redactedStderrTail(secrets []string) string {
	if p == nil {
		return ""
	}
	tail := p.stderr.String()
	for _, secret := range secrets {
		tail = strings.ReplaceAll(tail, secret, "[secret]")
	}
	return audit.Redact(tail)
}

// tailBuffer keeps the last tailBytes written to it.
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
}

const tailBytes = 4 << 10

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > tailBytes {
		t.buf = slices.Clone(t.buf[len(t.buf)-tailBytes:])
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(strings.ToValidUTF8(string(t.buf), "?"))
}

func (c *conn) Close() error {
	if c.idle != nil {
		defer c.idle()
	}
	return c.ClientSession.Close()
}

// dial verifies the binary pins, starts or reaches the server and initializes a
// session. It does not check the version or the manifest.
func dial(ctx context.Context, tenant core.TenantID, s Server, secrets ext.TenantSecretResolver) (*conn, error) {
	var values []string
	resolve := func(ref string) (string, error) {
		if secrets == nil {
			return "", errors.New("mcp: no secret resolver")
		}
		v, err := secrets.SecretFor(ctx, tenant, ext.PurposeMCP, ref)
		if err != nil {
			return "", errors.New("mcp: tenant secret is unavailable")
		}
		if v != "" {
			values = append(values, v)
		}
		return v, nil
	}
	var transport sdk.Transport
	var proc *process
	var idle func()
	if s.Command != "" {
		variables := make(map[string]string, len(s.Env)+len(s.SecretEnv))
		for k, v := range s.Env {
			variables[k] = v
		}
		for k, ref := range s.SecretEnv {
			v, err := resolve(ref)
			if err != nil {
				return nil, err
			}
			variables[k] = v
		}
		pins := map[string]string{s.Command: s.SHA256}
		for path, pin := range s.Files {
			pins[path] = pin
		}
		cmd, release, err := sandbox.PinnedCommandNet(s.Command, s.Args, pins, variables, s.Network)
		if errors.Is(err, sandbox.ErrPinMismatch) {
			return nil, fmt.Errorf("%w: %w", ErrBlocked, err)
		}
		if err != nil {
			return nil, err
		}
		proc, err = start(cmd)
		release()
		if err != nil {
			return nil, err
		}
		transport = &sdk.IOTransport{Reader: proc.stdout, Writer: proc, MaxLineLength: maxFrameBytes}
	} else {
		client := safehttp.NewClient(defaultTimeout)
		rt := &roundTripper{base: client.Transport}
		idle = client.CloseIdleConnections
		client.Transport = rt
		client.CheckRedirect = func(*http.Request, []*http.Request) error {
			return errors.New("mcp: redirects are refused")
		}
		if s.Bearer != "" {
			v, err := resolve(s.Bearer)
			if err != nil {
				return nil, err
			}
			rt.bearer = v
		}
		transport = &sdk.StreamableClientTransport{
			Endpoint:   s.URL,
			HTTPClient: client,
			MaxRetries: -1, DisableStandaloneSSE: true, MaxEventSize: maxFrameBytes,
		}
	}
	// No roots, sampling or elicitation: a server cannot ask anything of us.
	client := sdk.NewClient(&sdk.Implementation{Name: "whosqu-agents", Version: "1"}, &sdk.ClientOptions{
		Capabilities:   &sdk.ClientCapabilities{},
		MultiRoundTrip: &sdk.MultiRoundTripOptions{Disabled: true},
	})
	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		if proc != nil {
			_ = proc.Close()
		}
		if idle != nil {
			idle()
		}
		if tail := proc.redactedStderrTail(values); tail != "" {
			return nil, fmt.Errorf("mcp: connect: %w (server stderr: %s)", err, tail)
		}
		return nil, fmt.Errorf("mcp: connect: %w", err)
	}
	return &conn{ClientSession: session, secrets: values, idle: idle, proc: proc}, nil
}

// manifest lists the tools and hashes everything the server says about them.
func manifest(ctx context.Context, c *sdk.ClientSession) ([]*sdk.Tool, string, error) {
	var all []*sdk.Tool
	var params *sdk.ListToolsParams // nil is never answered from the SDK cache
	for page := 0; ; page++ {
		res, err := c.ListTools(ctx, params)
		if err != nil {
			return nil, "", fmt.Errorf("mcp: list tools: %w", err)
		}
		if res == nil || slices.Contains(res.Tools, nil) {
			return nil, "", fmt.Errorf("%w: malformed tool list", ErrBlocked)
		}
		all = append(all, res.Tools...)
		if len(all) > maxTools || page >= maxPages {
			return nil, "", fmt.Errorf("%w: too many tools", ErrBlocked)
		}
		if res.NextCursor == "" {
			break
		}
		params = &sdk.ListToolsParams{Cursor: res.NextCursor}
	}
	slices.SortFunc(all, func(a, b *sdk.Tool) int { return cmp.Compare(a.Name, b.Name) })
	for i := 1; i < len(all); i++ {
		if all[i].Name == all[i-1].Name {
			return nil, "", fmt.Errorf("%w: duplicate tool name", ErrBlocked)
		}
	}
	// Decoding into any and encoding again sorts every object key.
	raw, err := json.Marshal(all)
	if err != nil {
		return nil, "", fmt.Errorf("mcp: manifest: %w", err)
	}
	var v any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return nil, "", fmt.Errorf("mcp: manifest: %w", err)
	}
	if raw, err = json.Marshal(v); err != nil {
		return nil, "", fmt.Errorf("mcp: manifest: %w", err)
	}
	sum := sha256.Sum256(raw)
	return all, hex.EncodeToString(sum[:]), nil
}

// process is a stdio server in its own process group. Close ends the group.
type process struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser
	done   chan struct{}
	once   sync.Once
	stderr *tailBuffer
}

func start(cmd *exec.Cmd) (*process, error) {
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("mcp: start: %w", err)
	}
	// Our own pipe, so that Wait does not close it under the reader.
	r, w, err := os.Pipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("mcp: start: %w", err)
	}
	cmd.Stdout = w
	stderr := &tailBuffer{}
	cmd.Stderr = stderr
	cmd.WaitDelay = 2 * time.Second
	err = cmd.Start()
	_ = w.Close()
	if err != nil {
		_ = r.Close()
		_ = stdin.Close()
		return nil, fmt.Errorf("mcp: start: %w", err)
	}
	p := &process{cmd: cmd, stdin: stdin, stdout: r, done: make(chan struct{}), stderr: stderr}
	go func() {
		_ = cmd.Wait()
		close(p.done)
	}()
	return p, nil
}

func (p *process) Write(b []byte) (int, error) { return p.stdin.Write(b) }

// Close gives the helper an opportunity to exit before killing the sandbox.
func (p *process) Close() error {
	p.once.Do(func() {
		_ = p.stdin.Close()
		timer := time.NewTimer(250 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-p.done:
		case <-timer.C:
			_ = p.cmd.Process.Kill()
			<-p.done
		}
		_ = p.stdout.Close()
	})
	return nil
}

// roundTripper adds the bearer token and bounds every response.
type roundTripper struct {
	base   http.RoundTripper
	bearer string
}

func (t *roundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	if t.bearer != "" {
		r = r.Clone(r.Context())
		r.Header.Set("Authorization", "Bearer "+t.bearer)
	}
	res, err := t.base.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	res.Body = &limitedBody{res.Body, maxFrameBytes}
	return res, nil
}

func (t *roundTripper) CloseIdleConnections() {
	if base, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		base.CloseIdleConnections()
	}
}

type limitedBody struct {
	io.ReadCloser
	left int
}

func (b *limitedBody) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if b.left == 0 {
		n, err := b.ReadCloser.Read(p[:1])
		if n != 0 {
			return 0, errors.New("mcp: response is too large")
		}
		return 0, err
	}
	n, err := b.ReadCloser.Read(p[:min(len(p), b.left)])
	b.left -= n
	return n, err
}
