package brainclient

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// MaxBytes is the payload limit for raw files, Markdown and combined chunk text.
const MaxBytes = 10 << 20

// JSON escaping can expand one byte of text to six. The envelope also carries
// bounded metadata, and raw files are base64 encoded.
const maxWireBytes = 6*MaxBytes + 2<<20

var ErrTooLarge = errors.New("brain: payload exceeds 10 MiB")

// Errors for the HTTP statuses of the brain. A *StatusError matches the one for
// its status with errors.Is, so callers can tell bad input (400, do not retry)
// from an unavailable sandbox or model server (503, retry later).
var (
	ErrBadRequest   = errors.New("brain: invalid request or document") // 400
	ErrUnauthorized = errors.New("brain: unauthorized")                // 401
	ErrForbidden    = errors.New("brain: forbidden")                   // 403
	ErrUnavailable  = errors.New("brain: backend unavailable")         // 503
)

// StatusError is a non-200 reply of the brain.
type StatusError struct {
	Status  int
	Message string
}

func (e *StatusError) Error() string { return fmt.Sprintf("brain: HTTP %d: %s", e.Status, e.Message) }

// Is maps the status to the sentinel errors. 413 matches ErrTooLarge.
func (e *StatusError) Is(target error) bool {
	switch target {
	case ErrBadRequest:
		return e.Status == http.StatusBadRequest
	case ErrUnauthorized:
		return e.Status == http.StatusUnauthorized
	case ErrForbidden:
		return e.Status == http.StatusForbidden
	case ErrTooLarge:
		return e.Status == http.StatusRequestEntityTooLarge
	case ErrUnavailable:
		return e.Status == http.StatusServiceUnavailable
	}
	return false
}

// Retryable reports whether a later attempt with the same input can succeed.
func Retryable(err error) bool { return errors.Is(err, ErrUnavailable) }

// Config is supplied by trusted engine assembly. Key is 32 random bytes shared
// with this brain process via an inherited descriptor.
type Config struct {
	Socket    string
	Key       []byte
	Callbacks *Callbacks
	// Acquire supplies the current process key and holds the process until the
	// request finishes. Unmanaged clients supply Key instead.
	Acquire func(context.Context) ([]byte, func(), error)
	// Timeout bounds one brain request; zero means two minutes. Setup makes two
	// sequential model callbacks and gets twice this time.
	Timeout time.Duration
}

type UnixClient struct {
	key       []byte
	acquire   func(context.Context) ([]byte, func(), error)
	http      *http.Client
	callbacks *Callbacks
	timeout   time.Duration
}

var _ Client = (*UnixClient)(nil)

func New(c Config) (*UnixClient, error) {
	if !filepath.IsAbs(c.Socket) || (c.Acquire == nil && len(c.Key) != 32) {
		return nil, errors.New("brain: absolute socket path and 32-byte key required")
	}
	if c.Timeout <= 0 {
		c.Timeout = 2 * time.Minute
	}
	tr := &http.Transport{
		IdleConnTimeout: 30 * time.Second,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			if err := checkSocket(c.Socket); err != nil {
				return nil, err
			}
			var dialer net.Dialer
			return dialer.DialContext(ctx, "unix", c.Socket)
		},
	}
	return &UnixClient{key: bytes.Clone(c.Key), acquire: c.Acquire, callbacks: c.Callbacks, timeout: c.Timeout, http: &http.Client{
		Transport:     tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

func checkPrivateDir(path string) error {
	info, err := os.Lstat(filepath.Dir(path))
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm() != 0700 {
		return errors.New("brain: socket requires a private 0700 directory")
	}
	return nil
}

func checkSocket(path string) error {
	if err := checkPrivateDir(path); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSocket == 0 || info.Mode().Perm() != 0600 {
		return errors.New("brain: expected a 0600 Unix socket")
	}
	return nil
}

func sign(key []byte, route string, tenant core.TenantID, body []byte) string {
	digest := sha256.Sum256(body)
	claims := fmt.Sprintf("v1.%d.%s.%s.%x", time.Now().Unix(), tenant, rand.Text(), digest)
	mac := hmac.New(sha256.New, key)
	fmt.Fprintf(mac, "POST\n%s\n%s", route, claims)
	return claims + "." + hex.EncodeToString(mac.Sum(nil))
}

func (c *UnixClient) call(ctx context.Context, id core.Identity, route string, payload, dest any) error {
	return c.callWithin(ctx, c.timeout, id, route, payload, dest)
}

// callWithin is call with an explicit time limit covering the whole exchange.
func (c *UnixClient) callWithin(ctx context.Context, limit time.Duration, id core.Identity, route string, payload, dest any) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	if !id.Valid() {
		return core.ErrInvalidIdentity
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("brain: encode: %w", err)
	}
	if len(raw) > maxWireBytes {
		return ErrTooLarge
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://brain"+route, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	key := c.key
	if c.acquire != nil {
		var release func()
		key, release, err = c.acquire(ctx)
		if err != nil {
			return fmt.Errorf("brain: %w: %w", ErrUnavailable, err)
		}
		defer release()
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+sign(key, route, id.Tenant, raw))
	res, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("brain: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		var reply struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(res.Body, 1024)).Decode(&reply)
		return &StatusError{Status: res.StatusCode, Message: reply.Error}
	}
	return readJSON(res.Body, maxWireBytes, dest)
}

func readJSON(r io.Reader, limit int64, dest any) error {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return err
	}
	if int64(len(data)) > limit {
		return ErrTooLarge
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dest); err != nil {
		return fmt.Errorf("brain: decode: %w", err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return errors.New("brain: trailing JSON data")
	}
	return nil
}

func checkText(s string) error {
	if len(s) > MaxBytes {
		return ErrTooLarge
	}
	if !utf8.ValidString(s) {
		return core.ErrInvalidArgs
	}
	return nil
}

func checkFile(path string, data []byte) error {
	if len(data) > MaxBytes {
		return ErrTooLarge
	}
	if !filepath.IsLocal(path) || path == "." || path != filepath.Base(path) || strings.ContainsAny(path, "\\\x00") {
		return core.ErrInvalidArgs
	}
	return nil
}

func checkChunks(chunks []Chunk) error {
	total := 0
	for i, c := range chunks {
		if c.Ordinal != i || c.Text == "" || !utf8.ValidString(c.Text) {
			return core.ErrInvalidArgs
		}
		total += len(c.Text)
		if total > MaxBytes {
			return ErrTooLarge
		}
	}
	return nil
}

func (c *UnixClient) Parse(ctx context.Context, req ParseRequest) (out ParseResponse, err error) {
	if err := checkFile(req.Path, req.Data); err != nil {
		return out, err
	}
	if req.Data == nil {
		req.Data = []byte{}
	}
	if err = c.call(ctx, req.Identity, "/v1/parse", req, &out); err == nil {
		err = checkText(out.Markdown)
	}
	return out, err
}

func (c *UnixClient) Chunk(ctx context.Context, req ChunkRequest) ([]Chunk, error) {
	if err := checkText(req.Markdown); err != nil {
		return nil, err
	}
	var out struct {
		Chunks []Chunk `json:"chunks"`
	}
	if err := c.call(ctx, req.Identity, "/v1/chunk", req, &out); err != nil {
		return nil, err
	}
	return out.Chunks, checkChunks(out.Chunks)
}

func (c *UnixClient) Embed(ctx context.Context, req EmbedRequest) (out EmbedResponse, err error) {
	total := 0
	for _, input := range req.Texts {
		if err := checkText(input); err != nil {
			return out, err
		}
		total += len(input)
		if total > MaxBytes {
			return out, ErrTooLarge
		}
	}
	if len(req.Texts) == 0 || len(req.Texts) > 32 {
		return out, core.ErrInvalidArgs
	}
	err = c.call(ctx, req.Identity, "/v1/embed", req, &out)
	return out, err
}

func (c *UnixClient) Extract(ctx context.Context, req ExtractRequest) (out ExtractResponse, err error) {
	token, revoke, err := c.callbacks.issue(ctx, req.Identity, "consolidation", 1)
	if err != nil {
		return out, err
	}
	defer revoke()
	err = c.call(ctx, req.Identity, "/v1/extract", struct {
		ExtractRequest
		Callback string `json:"callback_token"`
	}{req, token}, &out)
	return out, err
}

func (c *UnixClient) Setup(ctx context.Context, req SetupRequest) (out SetupResponse, err error) {
	if err := checkText(req.Markdown); err != nil {
		return out, err
	}
	token, revoke, err := c.callbacks.issue(ctx, req.Identity, "rag_setup", 2)
	if err != nil {
		return out, err
	}
	defer revoke()
	err = c.callWithin(ctx, 2*c.timeout, req.Identity, "/v1/setup", struct {
		SetupRequest
		Callback string `json:"callback_token"`
	}{req, token}, &out)
	if err == nil {
		err = checkChunks(out.Chunks)
	}
	return out, err
}

func (c *UnixClient) Eval(ctx context.Context, req EvalRequest) (out EvalResponse, err error) {
	err = c.call(ctx, req.Identity, "/v1/eval", req, &out)
	return out, err
}

func (c *UnixClient) ChatImport(ctx context.Context, req ChatImportRequest) (out ChatImportResponse, err error) {
	if err := checkFile(req.Path, req.Data); err != nil {
		return out, err
	}
	if req.Data == nil {
		req.Data = []byte{}
	}
	err = c.call(ctx, req.Identity, "/v1/chat-import", req, &out)
	return out, err
}
