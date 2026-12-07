package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/engine"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

var cliAdminClient = &http.Client{
	Transport:     &http.Transport{},
	Timeout:       5 * time.Minute,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func (c *cliApp) adminRequest(ctx context.Context, method, path string, body any) error {
	raw, err := c.adminCall(ctx, method, path, body)
	if err != nil {
		return err
	}
	_, err = c.out.Write(raw)
	return err
}

// adminCall performs one admin API request and returns the response body of a 200.
func (c *cliApp) adminCall(ctx context.Context, method, path string, body any) ([]byte, error) {
	base, err := url.Parse(c.adminURL)
	if err != nil || base.Scheme != "http" || base.User != nil || base.RawQuery != "" ||
		base.Fragment != "" || (base.Path != "" && base.Path != "/") {
		return nil, errors.New("admin address must be an HTTP loopback URL")
	}
	host := base.Hostname()
	if host != "localhost" {
		ip := net.ParseIP(host)
		if ip == nil || !ip.IsLoopback() {
			return nil, errors.New("admin address must be an HTTP loopback URL")
		}
	} else {
		port := base.Port()
		base.Host = "127.0.0.1"
		if port != "" {
			base.Host = net.JoinHostPort(base.Host, port)
		}
	}
	if c.adminToken == "" {
		return nil, errors.New("WHOSQU_ADMIN_TOKEN is required for this command")
	}
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(base.String(), "/")+path, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.adminToken)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := c.adminClient
	if client == nil {
		client = cliAdminClient
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("admin request: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		var response struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(res.Body, 4096)).Decode(&response)
		if response.Error != "" {
			return nil, fmt.Errorf("admin HTTP %d: %s", res.StatusCode, response.Error)
		}
		return nil, fmt.Errorf("admin HTTP %d", res.StatusCode)
	}
	return io.ReadAll(res.Body)
}

// adminAsk runs one isolated turn through POST /v1/agents/{agent}/ask.
func (c *cliApp) adminAsk(ctx context.Context, tid core.TenantID, profile core.ProfileID, sender, message string) (engine.AskResult, error) {
	path, err := agentAPI(string(tid))
	if err != nil {
		return engine.AskResult{}, err
	}
	raw, err := c.adminCall(ctx, http.MethodPost, path+"/ask", map[string]string{"profile": string(profile), "sender": sender, "message": message})
	if err != nil {
		return engine.AskResult{}, err
	}
	var res engine.AskResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return engine.AskResult{}, fmt.Errorf("admin ask: decode response: %w", err)
	}
	return res, nil
}

func agentAPI(id string) (string, error) {
	if !config.ValidID(id) {
		return "", config.ErrInvalidID
	}
	return "/v1/agents/" + id, nil
}

func (c *cliApp) cmdAdminView(ctx context.Context, view string, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("%w: %s AGENT", errUsage, view)
	}
	path, err := agentAPI(args[0])
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet(view, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	n := fs.Int("n", 50, "")
	days := fs.Int("days", 30, "")
	if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 0 {
		return errUsage
	}
	return c.adminRequest(ctx, http.MethodGet, fmt.Sprintf("%s/%s?n=%d&days=%d", path, view, *n, *days), nil)
}

func (c *cliApp) cmdApprove(ctx context.Context, args []string) error {
	if len(args) < 1 || len(args) > 3 || (len(args) == 3 && args[2] != "--deny") {
		return fmt.Errorf("%w: approve AGENT [CODE [--deny]]", errUsage)
	}
	path, err := agentAPI(args[0])
	if err != nil {
		return err
	}
	path += "/approvals"
	if len(args) == 1 {
		return c.adminRequest(ctx, http.MethodGet, path, nil)
	}
	return c.adminRequest(ctx, http.MethodPost, path+"/"+url.PathEscape(args[1]), map[string]bool{"approve": len(args) == 2})
}

func (c *cliApp) cmdHandoff(ctx context.Context, args []string) error {
	if len(args) < 2 {
		return fmt.Errorf("%w: handoff list AGENT | handoff start|release AGENT CONVERSATION | handoff reply AGENT CONVERSATION MESSAGE", errUsage)
	}
	path, err := agentAPI(args[1])
	if err != nil {
		return err
	}
	path += "/handoffs"
	if args[0] == "list" && len(args) == 2 {
		return c.adminRequest(ctx, http.MethodGet, path, nil)
	}
	if len(args) < 3 {
		return errUsage
	}
	path += "/" + url.PathEscape(args[2])
	switch args[0] {
	case "start":
		return c.adminRequest(ctx, http.MethodPost, path, nil)
	case "reply":
		if len(args) < 4 {
			return errUsage
		}
		body := map[string]string{"text": strings.Join(args[3:], " "), "key": "handoff:" + rand.Text()}
		return c.adminRequest(ctx, http.MethodPost, path+"/messages", body)
	case "release":
		return c.adminRequest(ctx, http.MethodDelete, path, nil)
	default:
		return errUsage
	}
}

func (c *cliApp) cmdKBChange(ctx context.Context, args []string) error {
	path, err := agentAPI(args[1])
	if err != nil {
		return err
	}
	path += "/kb"
	switch args[0] {
	case "add":
		if len(args) != 4 {
			return fmt.Errorf("%w: kb add AGENT COLLECTION FILE", errUsage)
		}
		file, err := os.Open(args[3])
		if err != nil {
			return err
		}
		defer file.Close()
		const limit = 5 << 20
		data, err := io.ReadAll(io.LimitReader(file, limit+1))
		if err != nil {
			return err
		}
		if len(data) == 0 || len(data) > limit {
			return errors.New("file must contain 1 byte to 5 MiB")
		}
		body := map[string]any{"collection": args[2], "file_name": filepath.Base(args[3]), "content": data}
		return c.adminRequest(ctx, http.MethodPost, path+"/upload", body)
	case "ingest":
		if len(args) != 2 {
			return errUsage
		}
		return c.adminRequest(ctx, http.MethodPost, path+"/ingest", nil)
	case "delete":
		if len(args) != 3 {
			return fmt.Errorf("%w: kb delete AGENT DOCUMENT", errUsage)
		}
		return c.adminRequest(ctx, http.MethodDelete, path+"/"+url.PathEscape(args[2]), nil)
	default:
		return c.adminRequest(ctx, http.MethodGet, path, nil)
	}
}

func (c *cliApp) cmdContactAdmin(ctx context.Context, args []string) error {
	path, err := agentAPI(args[1])
	if err != nil {
		return err
	}
	path += "/contacts"
	if args[0] == "list" && len(args) == 2 {
		return c.adminRequest(ctx, http.MethodGet, path, nil)
	}
	if args[0] != "correct" || len(args) < 4 {
		return fmt.Errorf("%w: contact correct AGENT CONTACT --name NAME [--opt-out=true|false]", errUsage)
	}
	fs := flag.NewFlagSet("contact correct", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	name := fs.String("name", "", "")
	optOut := fs.Bool("opt-out", false, "")
	if err := fs.Parse(args[3:]); err != nil || fs.NArg() != 0 {
		return errUsage
	}
	body := map[string]any{"name": *name}
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "opt-out" {
			body["opt_out"] = *optOut
		}
	})
	return c.adminRequest(ctx, http.MethodPatch, path+"/"+url.PathEscape(args[2]), body)
}

func (c *cliApp) cmdTemplateSend(ctx context.Context, args []string) error {
	if len(args) < 7 {
		return fmt.Errorf("%w: template send AGENT ACCOUNT CHAT template:KEY NAME LANGUAGE [PARAMETER...]", errUsage)
	}
	path, err := agentAPI(args[1])
	if err != nil {
		return err
	}
	body := map[string]any{"account": args[2], "chat_id": args[3], "key": args[4],
		"name": args[5], "language": args[6], "parameters": args[7:]}
	return c.adminRequest(ctx, http.MethodPost, path+"/cloudapi/templates", body)
}
