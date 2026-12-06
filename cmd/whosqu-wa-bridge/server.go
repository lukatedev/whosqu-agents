package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// maxLine bounds one request line: a 50 MiB attachment in base64 plus framing.
const maxLine = 80 << 20

// ackTimeout is how long the bridge waits for the core to store an inbound message.
const ackTimeout = 60 * time.Second

// server owns the accounts. Accounts keep running when the core disconnects, so
// a core restart does not drop the WhatsApp session.
type server struct {
	ctx  context.Context
	dir  string
	open func(account string) *acct

	mu    sync.Mutex
	accts map[string]*acct
	wg    sync.WaitGroup
}

func newServer(ctx context.Context, dir string) *server {
	s := &server{ctx: ctx, dir: dir, accts: map[string]*acct{}}
	s.open = func(account string) *acct { return newAcct(dir, account) }
	return s
}

func (s *server) get(account string) (*acct, error) {
	if !accountName.MatchString(account) {
		return nil, permanent(errors.New("bridge: invalid account name"))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.accts[account]
	if a == nil {
		a = s.open(account)
		s.accts[account] = a
	}
	return a, nil
}

// serve accepts connections until ln closes.
func (s *server) serve(ln net.Listener) error {
	for {
		nc, err := ln.Accept()
		if err != nil {
			if s.ctx.Err() != nil {
				return nil
			}
			return err
		}
		if err := checkPeer(nc); err != nil {
			slog.Warn("bridge: connection refused", "error", err)
			nc.Close()
			continue
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.handle(nc)
		}()
	}
}

// checkPeer accepts only a process of the same user.
func checkPeer(nc net.Conn) error {
	uc, ok := nc.(*net.UnixConn)
	if !ok {
		return fmt.Errorf("peer credentials cannot be checked on a %T connection", nc)
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return err
	}
	var cred *syscall.Ucred
	var cerr error
	if err := raw.Control(func(fd uintptr) {
		cred, cerr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil {
		return err
	}
	if cerr != nil {
		return cerr
	}
	if int(cred.Uid) != os.Getuid() {
		return errors.New("peer is another user")
	}
	return nil
}

// conn is one connection of the core.
type conn struct {
	nc      net.Conn
	wmu     sync.Mutex
	enc     *json.Encoder
	closed  chan struct{}
	seq     atomic.Int64
	amu     sync.Mutex
	pending map[int64]chan bool
}

func (c *conn) write(m Message) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if err := c.nc.SetWriteDeadline(time.Now().Add(10 * time.Second)); err != nil {
		return err
	}
	if err := c.enc.Encode(m); err != nil {
		// The peer may have received part of the JSON frame.
		c.nc.Close()
		return err
	}
	return nil
}

func (c *conn) event(name string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.write(Message{Event: name, Params: b})
}

// deliver implements sink: it pushes the message and waits for the core to
// confirm that it was stored.
func (c *conn) deliver(ctx context.Context, account string, msg Inbound) bool {
	seq := c.seq.Add(1)
	ch := make(chan bool, 1)
	c.amu.Lock()
	c.pending[seq] = ch
	c.amu.Unlock()
	defer func() { c.amu.Lock(); delete(c.pending, seq); c.amu.Unlock() }()
	if err := c.event("inbound", InboundEvent{Account: account, Seq: seq, Message: msg}); err != nil {
		slog.Warn("bridge: could not push an inbound message to the core; WhatsApp will redeliver", "account", account, "seq", seq, "error", err)
		return false
	}
	timer := time.NewTimer(ackTimeout)
	defer timer.Stop()
	select {
	case ok := <-ch:
		if !ok {
			slog.Warn("bridge: the core did not store an inbound message; WhatsApp will redeliver", "account", account, "seq", seq)
		}
		return ok
	case <-c.closed:
		slog.Warn("bridge: core connection closed before acknowledging an inbound message", "account", account, "seq", seq)
		return false
	case <-ctx.Done():
		slog.Warn("bridge: inbound delivery cancelled before the core acknowledged", "account", account, "seq", seq)
		return false
	case <-timer.C:
		slog.Warn("bridge: the core did not acknowledge an inbound message in time", "account", account, "seq", seq, "timeout", ackTimeout)
		return false
	}
}

func (c *conn) ack(seq int64, ok bool) {
	c.amu.Lock()
	ch := c.pending[seq]
	c.amu.Unlock()
	if ch != nil {
		select {
		case ch <- ok:
		default:
		}
	}
}

func (s *server) handle(nc net.Conn) {
	c := &conn{nc: nc, enc: json.NewEncoder(nc), closed: make(chan struct{}), pending: map[int64]chan bool{}}
	ctx, cancel := context.WithCancel(s.ctx)
	var inflight sync.WaitGroup
	defer func() {
		cancel()
		close(c.closed)
		nc.Close()
		inflight.Wait()
	}()
	go func() {
		select {
		case <-s.ctx.Done():
			nc.Close()
		case <-ctx.Done():
		}
	}()
	sc := bufio.NewScanner(nc)
	sc.Buffer(make([]byte, 64<<10), maxLine)
	for sc.Scan() {
		var req Request
		if err := json.Unmarshal(sc.Bytes(), &req); err != nil || req.Method == "" {
			_ = c.write(Message{Error: &RPCError{Message: "bad request", Permanent: true}})
			continue
		}
		if req.Method == "ack" { // answered inline so that a waiting delivery is released
			var p AckParams
			if json.Unmarshal(req.Params, &p) == nil {
				c.ack(p.Seq, p.OK)
			}
			_ = c.write(Message{ID: req.ID, Result: json.RawMessage("{}")})
			continue
		}
		inflight.Add(1)
		go func() {
			defer inflight.Done()
			res, err := s.dispatch(ctx, c, req)
			msg := Message{ID: req.ID}
			if err != nil {
				msg.Error = &RPCError{Message: err.Error(), Permanent: isPermanent(err)}
			} else if b, merr := json.Marshal(res); merr != nil {
				msg.Error = &RPCError{Message: merr.Error()}
			} else {
				msg.Result = b
			}
			_ = c.write(msg)
		}()
	}
	if err := sc.Err(); err != nil && !errors.Is(err, io.EOF) && ctx.Err() == nil {
		slog.Warn("bridge: connection ended", "error", err)
	}
}

func decode[T any](raw json.RawMessage) (T, error) {
	var v T
	if err := json.Unmarshal(raw, &v); err != nil {
		return v, permanent(fmt.Errorf("bridge: bad parameters: %w", err))
	}
	return v, nil
}

func (s *server) dispatch(ctx context.Context, c *conn, req Request) (any, error) {
	switch req.Method {
	case "hello":
		s.mu.Lock()
		names := make([]string, 0, len(s.accts))
		for n, a := range s.accts {
			if a.running {
				names = append(names, n)
			}
		}
		s.mu.Unlock()
		return map[string]any{"version": Version, "accounts": names}, nil
	case "attach":
		p, err := decode[AttachParams](req.Params)
		if err != nil {
			return nil, err
		}
		return s.attach(c, p)
	case "pair":
		p, err := decode[AccountParams](req.Params)
		if err != nil {
			return nil, err
		}
		return s.pair(ctx, c, p.Account)
	case "send":
		p, err := decode[SendParams](req.Params)
		if err != nil {
			return nil, err
		}
		a, err := s.get(p.Account)
		if err != nil {
			return nil, err
		}
		sctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
		defer cancel()
		id, err := a.sendPiece(sctx, p)
		return SendResult{PlatformID: id}, err
	case "fetch":
		p, err := decode[FetchParams](req.Params)
		if err != nil {
			return nil, err
		}
		a, err := s.get(p.Account)
		if err != nil {
			return nil, err
		}
		fctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		rc, err := a.fetch(fctx, Attachment{Ref: p.Ref})
		if err != nil {
			return nil, err
		}
		defer rc.Close()
		data, err := io.ReadAll(io.LimitReader(rc, maxAttachment+1))
		if err != nil {
			return nil, err
		}
		if len(data) > maxAttachment {
			return nil, permanent(errTooLarge)
		}
		return FetchResult{Data: data}, nil
	case "typing":
		p, err := decode[TypingParams](req.Params)
		if err != nil {
			return nil, err
		}
		a, err := s.get(p.Account)
		if err != nil {
			return nil, err
		}
		tctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if err := a.typing(tctx, p.ChatID, p.Active); err != nil {
			slog.Warn("bridge: sending typing indicator failed", "account", p.Account, "error", err)
			return nil, err
		}
		return map[string]bool{"ok": true}, nil
	case "status":
		p, err := decode[AccountParams](req.Params)
		if err != nil {
			return nil, err
		}
		a, err := s.get(p.Account)
		if err != nil {
			return nil, err
		}
		cli, _ := a.session()
		st := a.getState()
		return StatusResult{State: st, Connected: cli != nil && cli.Connected(), Paired: st != "unpaired" && st != "stopped"}, nil
	case "forget":
		p, err := decode[ForgetParams](req.Params)
		if err != nil {
			return nil, err
		}
		fctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		return map[string]bool{"ok": true}, forget(fctx, s.dir, p.Account, p.JIDs)
	}
	return nil, permanent(fmt.Errorf("bridge: unknown method %q", req.Method))
}

func (s *server) attach(c *conn, p AttachParams) (any, error) {
	if p.RiskAcceptance != Acceptance {
		return nil, permanent(fmt.Errorf("bridge: this connection is unofficial; to opt in set risk_acceptance to %q", Acceptance))
	}
	a, err := s.get(p.Account)
	if err != nil {
		return nil, err
	}
	if err := a.configure(p); err != nil {
		return nil, err
	}
	a.setSink(c)
	s.mu.Lock()
	start := !a.running && !a.pairing
	if start {
		a.running = true
	}
	pairing := a.pairing
	s.mu.Unlock()
	if pairing {
		return nil, errors.New("bridge: pairing in progress")
	}
	if start {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			a.loop(s.ctx)
			s.mu.Lock()
			a.running = false
			s.mu.Unlock()
		}()
	}
	return map[string]string{"state": a.getState()}, nil
}

func (s *server) pair(ctx context.Context, c *conn, account string) (any, error) {
	a, err := s.get(account)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	if a.running || a.pairing {
		s.mu.Unlock()
		return nil, permanent(errors.New("bridge: the account is attached or already pairing"))
	}
	a.pairing = true
	s.mu.Unlock()
	defer func() { s.mu.Lock(); a.pairing = false; s.mu.Unlock() }()
	err = a.pair(ctx, func(code string) { _ = c.event("qr", QREvent{Account: account, Code: code}) })
	return map[string]bool{"ok": err == nil}, err
}
