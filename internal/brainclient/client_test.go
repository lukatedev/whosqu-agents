package brainclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
	"github.com/lukatedev/whosqu-agents/pkg/ext/extfake"
)

func testIdentity(t *testing.T) core.Identity {
	t.Helper()
	profile := core.Profile{ID: "owner", TenantID: "synthetic", Kind: core.ProfileOwner}
	id, err := core.NewIdentity(profile.TenantID, profile, "synthetic-owner", core.TrustOwner, core.OriginDirect, "", "")
	if err != nil {
		t.Fatal(err)
	}
	return id
}

type example struct {
	Request  json.RawMessage
	Response json.RawMessage
}

type testContract struct {
	MaxBytes int `json:"max_bytes"`
	Parse    example
	Chunk    example
	Extract  example
}

func readContract(t *testing.T) testContract {
	t.Helper()
	f, err := os.Open("../../brain/tests/contract.json")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var fixture testContract
	if err := readJSON(f, 64<<10, &fixture); err != nil {
		t.Fatal(err)
	}
	return fixture
}

func decodeExample(t *testing.T, raw json.RawMessage, value any) {
	t.Helper()
	if err := readJSON(bytes.NewReader(raw), 64<<10, value); err != nil {
		t.Fatal(err)
	}
}

func TestBrainSharedContract(t *testing.T) {
	c := readContract(t)
	if c.MaxBytes != MaxBytes {
		t.Fatalf("contract cap = %d, Go cap = %d", c.MaxBytes, MaxBytes)
	}
	var parseRequest ParseRequest
	var parsed ParseResponse
	var chunkRequest ChunkRequest
	var chunkResponse struct {
		Chunks []Chunk `json:"chunks"`
	}
	var extractRequest ExtractRequest
	var extracted ExtractResponse
	decodeExample(t, c.Parse.Request, &parseRequest)
	decodeExample(t, c.Parse.Response, &parsed)
	decodeExample(t, c.Chunk.Request, &chunkRequest)
	decodeExample(t, c.Chunk.Response, &chunkResponse)
	decodeExample(t, c.Extract.Request, &extractRequest)
	decodeExample(t, c.Extract.Response, &extracted)
	requests := []struct {
		value any
		raw   json.RawMessage
	}{
		{parseRequest, c.Parse.Request},
		{chunkRequest, c.Chunk.Request},
		{extractRequest, c.Extract.Request},
	}
	for _, pair := range requests {
		raw, err := json.Marshal(pair.value)
		if err != nil {
			t.Fatal(err)
		}
		var actual, expected any
		decodeExample(t, raw, &actual)
		decodeExample(t, pair.raw, &expected)
		if !reflect.DeepEqual(actual, expected) {
			t.Fatalf("Go encoded %s, want %s", raw, pair.raw)
		}
	}
	if parseRequest.Path != "sample.md" || parsed.Title != "sample" ||
		string(parseRequest.Data) != parsed.Markdown || parsed.Markdown != chunkRequest.Markdown {
		t.Fatalf("parse and chunk fixture do not agree: %+v %+v %+v", parseRequest, parsed, chunkRequest)
	}
	if err := checkChunks(chunkResponse.Chunks); err != nil || len(chunkResponse.Chunks) != 2 ||
		chunkResponse.Chunks[0].Text != "abc" || chunkResponse.Chunks[1].Text != "🙂" {
		t.Fatalf("chunk contract mismatch: %+v, err = %v", chunkResponse, err)
	}
	if len(extracted.Ops) != 1 || extracted.Ops[0].Action != MemoryAdd || extracted.Ops[0].Scope != ScopePrivate ||
		extracted.Ops[0].Provenance != core.TrustOwner || extracted.Ops[0].Content != "Green locker" {
		t.Fatalf("extract contract mismatch: %+v", extracted)
	}
}

func TestBrainPayloadLimit(t *testing.T) {
	size := readContract(t).MaxBytes
	id := testIdentity(t)
	// Deliberately omit the transport. Oversized inputs must fail before dialing.
	client := &UnixClient{}
	atCap := strings.Repeat("é", size/2)
	overCap := atCap + "a"
	if err := checkText(atCap); err != nil {
		t.Fatal(err)
	}
	if err := checkFile("test.md", []byte(atCap)); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	call := Call{Identity: id}
	if _, err := client.Parse(ctx, ParseRequest{Call: call, Path: "test.md", Data: []byte(overCap)}); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("oversized parse: %v", err)
	}
	if _, err := client.Chunk(ctx, ChunkRequest{Call: call, Markdown: overCap}); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("oversized chunk: %v", err)
	}
	if _, err := client.ChatImport(ctx, ChatImportRequest{Call: call, Path: "test.txt", Data: []byte(overCap)}); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("oversized chat import: %v", err)
	}
	if err := checkChunks([]Chunk{{Text: atCap}, {Ordinal: 1, Text: "a"}}); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("oversized chunk response: %v", err)
	}
}

func startBrain(t *testing.T) (*UnixClient, string, []byte) {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	python, err = filepath.Abs(python)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp("/tmp", "p4-brain-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socketPath := filepath.Join(dir, "brain.sock")
	key := bytes.Repeat([]byte{'T'}, 32)
	const boot = `
import hashlib, signal, sys
from pathlib import Path
from whosqu_brain.embed import LocalEmbeddings
from whosqu_brain.server import BrainServer

path = Path(sys.argv[1])
model = path.with_name("synthetic.gguf")
model.write_bytes(b"synthetic model")
stub = path.with_name("llama-server")
stub.write_bytes(("#!" + sys.executable + "\n").encode() + Path("tests/llama_stub.py").read_bytes())
stub.chmod(0o700)
config = {"embeddinggemma-2": (str(model), hashlib.sha256(model.read_bytes()).hexdigest())}
embeddings = LocalEmbeddings(str(path.parent), str(stub), config)

def stop(*_):
    raise SystemExit()

signal.signal(signal.SIGTERM, stop)
key = sys.stdin.buffer.read(32)
with BrainServer(str(path), key, embeddings) as brain:
    brain.serve_forever()
`
	log, err := os.Create(filepath.Join(dir, "brain.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	cmd := exec.Command(python, "-B", "-c", boot, socketPath)
	cmd.Dir = "../../brain"
	cmd.Stdin = bytes.NewReader(key)
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait(); close(done) }()
	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
	})
	deadline := time.Now().Add(5 * time.Second)
	for {
		conn, err := net.DialTimeout("unix", socketPath, 100*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			break
		}
		select {
		case err := <-done:
			output, _ := os.ReadFile(log.Name())
			t.Fatalf("Python brain exited before listening: %v\n%s", err, output)
		case <-time.After(20 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			output, _ := os.ReadFile(log.Name())
			t.Fatalf("Python brain did not start: %v\n%s", err, output)
		}
	}
	c, err := New(Config{Socket: socketPath, Key: key, Timeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.http.CloseIdleConnections)
	return c, dir, key
}

func TestBrainAuth_RejectsMissingOrForeignTokenAndUnboundRoot(t *testing.T) {
	t.Run("llama socket policy", func(t *testing.T) {
		python, err := exec.LookPath("python3")
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), python, "-I", "-B", "../../brain/whosqu_brain/llama_exec.py",
			python, "-I", "-B", "../../brain/tests/llama_stub.py", "--check-socket-policy")
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("llama launcher socket policy: %v\n%s", err, output)
		}
	})
	c, dir, key := startBrain(t)
	id := testIdentity(t)
	for _, route := range []string{"/v1/parse", "/v1/chunk", "/v1/chat-import", "/v1/embed", "/v1/extract", "/v1/setup", "/v1/eval"} {
		t.Run(route, func(t *testing.T) {
			foreignKey := bytes.Repeat([]byte{'F'}, 32)
			for _, tc := range []struct {
				name, body, token string
				status            int
			}{
				{"missing", "{}", "", 401},
				{"arbitrary", "{}", "arbitrary", 401},
				{"foreign signer", "{}", sign(foreignKey, route, "foreign", []byte("{}")), 401},
				{"foreign tenant claim", `{"tenant":"foreign"}`, sign(key, route, id.Tenant, []byte(`{"tenant":"foreign"}`)), 403},
				{"root", `{"allowed_root":"/"}`, sign(key, route, id.Tenant, []byte(`{"allowed_root":"/"}`)), 403},
				{"foreign root", `{"allowed_root":"/synthetic/foreign"}`, sign(key, route, id.Tenant, []byte(`{"allowed_root":"/synthetic/foreign"}`)), 403},
			} {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://brain"+route, strings.NewReader(tc.body))
				if err != nil {
					t.Fatal(err)
				}
				if tc.token != "" {
					req.Header.Set("Authorization", "Bearer "+tc.token)
				}
				res, err := c.http.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				_, _ = io.Copy(io.Discard, res.Body)
				_ = res.Body.Close()
				if res.StatusCode != tc.status {
					t.Errorf("%s: HTTP %d, want %d", tc.name, res.StatusCode, tc.status)
				}
			}
		})
	}
	var request ChunkRequest
	var response struct{ Chunks []Chunk }
	fixture := readContract(t).Chunk
	decodeExample(t, fixture.Request, &request)
	decodeExample(t, fixture.Response, &response)
	request.Identity = id
	got, err := c.Chunk(t.Context(), request)
	if err != nil || !reflect.DeepEqual(got, response.Chunks) {
		t.Fatalf("signed Go-to-Python chunk = %+v, err = %v", got, err)
	}

	// A successful embedding here requires the launched process to prove it
	// cannot open an IPv4 or IPv6 TCP socket and to bind a 0600 Unix socket.
	result, err := c.Embed(t.Context(), EmbedRequest{
		Call: Call{Identity: id}, Model: "local/embeddinggemma-2", Texts: []string{"synthetic text"},
	})
	if err != nil || result.Dim != 2 || !reflect.DeepEqual(result.Vectors, [][]float32{{0.6, 0.8}}) {
		t.Fatalf("Unix-only llama-server embedding = %+v, err = %v", result, err)
	}
	sockets, err := filepath.Glob(filepath.Join(dir, "llama-*", "llama.sock"))
	if err != nil || len(sockets) != 1 {
		t.Fatalf("llama sockets = %v, err = %v", sockets, err)
	}
	if err := checkSocket(sockets[0]); err != nil {
		t.Fatal(err)
	}
}

func TestPluggableEmbedder_SwitchesBetweenLocalBrainAndHostedGemini(t *testing.T) {
	id := testIdentity(t)
	gateway := extfake.NewGateway()
	gateway.EmbedFn = func(_ context.Context, req ext.EmbedRequest) (ext.EmbedResponse, error) {
		return ext.EmbedResponse{Model: req.Model, Dim: 2, Vectors: [][]float32{{0, 1}}}, nil
	}
	const hostedModel = "gemini/gemini-embedding-001"
	const localModel = "local/embeddinggemma-2"
	texts := []string{"synthetic text"}
	t.Run("hosted Gemini", func(t *testing.T) {
		e, err := NewEmbedder(EmbeddingConfig{Kind: "hosted", Model: hostedModel, Dim: 2}, nil, gateway)
		if err != nil {
			t.Fatal(err)
		}
		v, err := e.Embed(t.Context(), id, true, texts)
		wantCalls := []ext.EmbedRequest{{Identity: id, Model: hostedModel, Query: true, Texts: texts}}
		if err != nil || e.Model() != hostedModel || e.Dim() != 2 || !reflect.DeepEqual(v, [][]float32{{0, 1}}) ||
			!reflect.DeepEqual(gateway.EmbedCalls(), wantCalls) {
			t.Fatalf("hosted embedding = %v, err = %v, calls = %+v", v, err, gateway.EmbedCalls())
		}
	})
	t.Run("local brain", func(t *testing.T) {
		local, _, _ := startBrain(t)
		initialCalls := len(gateway.EmbedCalls())
		e, err := NewEmbedder(EmbeddingConfig{Kind: "local", Model: localModel, Dim: 2}, local, gateway)
		if err != nil {
			t.Fatal(err)
		}
		v, err := e.Embed(t.Context(), id, false, texts)
		if err != nil || e.Model() != localModel || e.Dim() != 2 || !reflect.DeepEqual(v, [][]float32{{0.6, 0.8}}) {
			t.Fatalf("local embedding = %v, err = %v", v, err)
		}
		if calls := len(gateway.EmbedCalls()); calls != initialCalls {
			t.Fatalf("local embedder called hosted gateway %d times", calls-initialCalls)
		}
	})
}
