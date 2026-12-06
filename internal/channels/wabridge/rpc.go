package wabridge

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/channels"
)

// maxLine bounds one protocol line: a 50 MiB attachment in base64 plus framing.
const maxLine = 80 << 20

const controlTimeout = 10 * time.Second

type request struct {
	ID     int64           `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

type message struct {
	ID     int64           `json:"id,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *rpcError       `json:"error,omitempty"`
	Event  string          `json:"event,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Message   string `json:"message"`
	Permanent bool   `json:"permanent,omitempty"`
}

func (e *rpcError) Error() string { return e.Message }

// errBridgeDown means the bridge could not be reached; the send is retried.
var errBridgeDown = errors.New("wabridge: bridge unreachable")

// verifySocket refuses a socket that is not private: it must be a socket owned
// by this user with no group or other permission, in a directory others cannot
// write to. The bridge creates it that way; anything else may be a squatter.
func verifySocket(path string) error {
	if !filepath.IsAbs(path) {
		return errors.New("wabridge: the socket path must be absolute")
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode().Type() != os.ModeSocket {
		return errors.New("wabridge: the socket path is not a socket")
	}
	if info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("wabridge: the socket must have mode 0600, has %v", info.Mode().Perm())
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Getuid() {
		return errors.New("wabridge: the socket is owned by another user")
	}
	dir, err := os.Stat(filepath.Dir(path))
	if err != nil || dir.Mode().Perm()&0o022 != 0 {
		return errors.New("wabridge: the socket directory must not be writable by group or others")
	}
	return nil
}

// session is one connection to the bridge.
type session struct {
	nc      net.Conn
	wmu     sync.Mutex
	enc     *json.Encoder
	next    atomic.Int64
	mu      sync.Mutex
	calls   map[int64]chan message
	done    chan struct{}
	err     error
	onEvent func(message)
	warn    func(msg string, args ...any)
}

// cause returns why the read loop ended (EOF, an oversized line, a reset).
func (s *session) cause() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

func dial(ctx context.Context, path string, onEvent func(message), warn func(msg string, args ...any)) (*session, error) {
	if warn == nil {
		warn = func(string, ...any) {}
	}
	if err := verifySocket(path); err != nil {
		return nil, errors.Join(errBridgeDown, err)
	}
	var d net.Dialer
	nc, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return nil, errors.Join(errBridgeDown, err)
	}
	s := &session{nc: nc, enc: json.NewEncoder(nc), calls: map[int64]chan message{}, done: make(chan struct{}), onEvent: onEvent, warn: warn}
	go s.read()
	return s, nil
}

func (s *session) read() {
	sc := bufio.NewScanner(s.nc)
	sc.Buffer(make([]byte, 64<<10), maxLine)
	for sc.Scan() {
		var m message
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			s.warn("wabridge: malformed line from the bridge skipped", "bytes", len(sc.Bytes()), "error", err)
			continue
		}
		if m.Event != "" {
			if s.onEvent != nil {
				s.onEvent(m)
			}
			continue
		}
		s.mu.Lock()
		ch := s.calls[m.ID]
		s.mu.Unlock()
		if ch != nil {
			// One reply per call: a duplicate id must not block the reader.
			select {
			case ch <- m:
			default:
				s.warn("wabridge: duplicate reply from the bridge dropped", "id", m.ID)
			}
		}
	}
	err := sc.Err()
	if err == nil {
		err = io.EOF
	}
	s.mu.Lock()
	s.err = err
	s.mu.Unlock()
	close(s.done)
	s.nc.Close()
}

func (s *session) close() { s.nc.Close() }

func (s *session) control(ctx context.Context, method string, params, result any) error {
	ctx, cancel := context.WithTimeout(ctx, controlTimeout)
	defer cancel()
	return s.call(ctx, method, params, result)
}

// call sends a request and decodes the result. A permanent bridge error is
// wrapped with channels.ErrPermanent.
func (s *session) call(ctx context.Context, method string, params, result any) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	id := s.next.Add(1)
	ch := make(chan message, 1)
	s.mu.Lock()
	s.calls[id] = ch
	s.mu.Unlock()
	defer func() { s.mu.Lock(); delete(s.calls, id); s.mu.Unlock() }()
	s.wmu.Lock()
	if ctx.Err() != nil {
		s.wmu.Unlock()
		return ctx.Err()
	}
	deadline := time.Now().Add(controlTimeout)
	if limit, ok := ctx.Deadline(); ok && limit.Before(deadline) {
		deadline = limit
	}
	err = s.nc.SetWriteDeadline(deadline)
	if err == nil {
		err = s.enc.Encode(request{ID: id, Method: method, Params: raw})
	}
	if err != nil {
		// A failed encode can leave a partial frame on the connection.
		s.close()
	}
	s.wmu.Unlock()
	if err != nil {
		return errors.Join(errBridgeDown, err)
	}
	select {
	case m := <-ch:
		if m.Error != nil {
			if m.Error.Permanent {
				return errors.Join(channels.ErrPermanent, m.Error)
			}
			return m.Error
		}
		if result != nil && len(m.Result) > 0 {
			return json.Unmarshal(m.Result, result)
		}
		return nil
	case <-s.done:
		return errors.Join(errBridgeDown, errors.New("connection closed"))
	case <-ctx.Done():
		return ctx.Err()
	}
}
