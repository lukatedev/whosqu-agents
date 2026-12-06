package assemble

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/brainclient"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

const stubBrain = `#!/usr/bin/python3
import http.client, json, os, signal, socket, sys, time
from http.server import BaseHTTPRequestHandler
from socketserver import UnixStreamServer

assert sys.argv[1:4] == ["-m", "whosqu_brain", "--socket"]
assert sys.argv[5:] == ["--key-fd", "3"]
with os.fdopen(3, "rb") as f:
    assert len(f.read()) == 32
signal.signal(signal.SIGTERM, signal.SIG_IGN)

class Callback(http.client.HTTPConnection):
    def connect(self):
        self.sock = socket.socket(socket.AF_UNIX)
        self.sock.connect(os.getenv("WHOSQU_ENGINE_SOCKET"))

class Handler(BaseHTTPRequestHandler):
    def log_message(self, *_):
        # Unix clients may have no address for the default logger to index.
        pass

    def handle(self):
        try:
            super().handle()
        except (BrokenPipeError, ConnectionResetError):
            pass
    def do_POST(self):
        req = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        if self.path == "/v1/setup":
            c = Callback("engine")
            c.request("POST", "/v1/generate", json.dumps({"call_token": req["callback_token"]}))
            body = {"strategy": json.loads(c.getresponse().read())["text"]}
        else:
            time.sleep(0.35)
            body = {"markdown": str(os.getpid())}
        self.send_response(200)
        self.end_headers()
        self.wfile.write(json.dumps(body).encode())

with UnixStreamServer(sys.argv[4], Handler, bind_and_activate=False) as server:
    server.server_bind()
    os.chmod(sys.argv[4], 0o600)
    server.server_activate()
    server.serve_forever()
`

func stubSupervisor(t *testing.T, script string, idle time.Duration) *BrainSupervisor {
	t.Helper()
	dir, err := os.MkdirTemp("", "whosqu-brain-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	py := filepath.Join(dir, ".venv", "bin", "python")
	if err := os.MkdirAll(filepath.Dir(py), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(py, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	b, err := NewBrainSupervisor(BrainConfig{
		Dir: dir, Socket: filepath.Join(dir, "brain.sock"), IdleTimeout: idle,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := b.Close(); err != nil {
			t.Error(err)
		}
	})
	return b
}

func TestBrainCommandPassesKeyDescriptor(t *testing.T) {
	b := stubSupervisor(t, `#!/usr/bin/python3
import os, sys
assert sys.argv[1:4] == ["-m", "whosqu_brain", "--socket"]
assert sys.argv[5:] == ["--key-fd", "3"]
with os.fdopen(3, "rb") as f:
    assert len(f.read()) == 32
assert os.getenv("WHOSQU_ENGINE_SOCKET").endswith("/callback.sock")
`, time.Minute)
	p := &brainProcess{key: make([]byte, 32), output: new(brainOutput)}
	cmd, err := b.command(b.Python(), filepath.Join(b.cfg.Dir, "callback.sock"), p)
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("brain command failed: %v: %s", err, p.output.String())
	}
}

func TestBrainSupervisorStartupFailureReportsChildOutput(t *testing.T) {
	b := stubSupervisor(t, "#!/bin/sh\necho 'synthetic startup failure' >&2\nexit 42\n", time.Minute)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	c, err := b.Client(ctx, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Parse(ctx, brainclient.ParseRequest{Call: brainclient.Call{Identity: brainTestID()}, Path: "input.txt"})
	if !errors.Is(err, brainclient.ErrUnavailable) || !strings.Contains(err.Error(), "exit status 42") ||
		!strings.Contains(err.Error(), "synthetic startup failure") {
		t.Fatalf("expected early exit and diagnostic output, got %v", err)
	}
}

func TestBrainSupervisorCachedClientRestartsAfterIdle(t *testing.T) {
	b := stubSupervisor(t, stubBrain, 150*time.Millisecond)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	c, err := b.Client(ctx, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	parse := func() string {
		t.Helper()
		out, err := c.Parse(ctx, brainclient.ParseRequest{Call: brainclient.Call{Identity: brainTestID()}, Path: "input.txt"})
		if err != nil {
			t.Fatal(err)
		}
		return out.Markdown
	}
	first := parse()
	for b.Running() && ctx.Err() == nil {
		time.Sleep(20 * time.Millisecond)
	}
	// The stub ignores SIGTERM. The supervisor must reap it before the client
	// can start a replacement on the same sockets.
	if second := parse(); second == "" || second == first {
		t.Fatalf("process did not restart: first %q, second %q", first, second)
	}
}

func TestBrainSupervisorBindsCallbacksPerClient(t *testing.T) {
	b := stubSupervisor(t, stubBrain, time.Minute)
	for _, model := range []string{"fake/first", "fake/second", ""} {
		gw := testBrainGateway{func(req ext.ModelRequest) (ext.ModelResponse, error) {
			if strings.Join(req.Models, ",") != model || req.Identity != brainTestID() {
				t.Errorf("callback models or identity changed: %+v", req)
			}
			return ext.ModelResponse{Message: core.Message{Parts: []core.Part{{Text: "heading"}}}}, nil
		}}
		c, err := b.Client(t.Context(), gw, strings.Fields(model))
		if err != nil {
			t.Fatal(err)
		}
		out, err := c.Setup(t.Context(), brainclient.SetupRequest{Call: brainclient.Call{Identity: brainTestID()}})
		if err != nil || out.Strategy != "heading" {
			t.Fatalf("setup = %+v, %v", out, err)
		}
	}
}

func brainTestID() core.Identity {
	return core.Identity{Tenant: "brain-test", Profile: "owner", Principal: "operator", ProfileKind: core.ProfileOwner, Origin: core.OriginAdmin, Trust: core.TrustOwner}
}

type testBrainGateway struct {
	generate func(ext.ModelRequest) (ext.ModelResponse, error)
}

func (g testBrainGateway) Generate(_ context.Context, req ext.ModelRequest) (ext.ModelResponse, error) {
	return g.generate(req)
}

func (testBrainGateway) Embed(context.Context, ext.EmbedRequest) (ext.EmbedResponse, error) {
	return ext.EmbedResponse{}, errors.New("unexpected embedding call")
}
