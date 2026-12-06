package cloudapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"path/filepath"
	"strings"

	"github.com/lukatedev/whosqu-agents/internal/channels"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// Fetch implements channels.Channel by resolving the media ID via Graph API and
// streaming the binary from a verified Meta media host within MaxAttachment.
func (c *Channel) Fetch(ctx context.Context, att core.Attachment) (io.ReadCloser, error) {
	if !mediaID.MatchString(att.Ref) {
		return nil, errors.Join(channels.ErrPermanent, errors.New("cloudapi: invalid attachment ref"))
	}
	metaURL := fmt.Sprintf("%s/%s/%s", c.baseURL, c.apiVersion, url.PathEscape(att.Ref))
	metaCtx, metaCancel := context.WithTimeout(ctx, httpTimeout)
	defer metaCancel()
	req, err := http.NewRequestWithContext(metaCtx, http.MethodGet, metaURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.accessToken)

	resp, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	metaBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	if readErr != nil {
		return nil, readErr
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, c.apiError(ctx, resp.StatusCode, metaBytes)
	}

	var mediaInfo struct {
		URL      string `json:"url"`
		FileSize int64  `json:"file_size"`
	}
	if err := json.Unmarshal(metaBytes, &mediaInfo); err != nil {
		return nil, errors.Join(channels.ErrPermanent, fmt.Errorf("cloudapi: decode media metadata: %w", err))
	}
	if mediaInfo.FileSize > channels.MaxAttachment {
		return nil, errors.Join(channels.ErrPermanent, fmt.Errorf("cloudapi: attachment exceeds max size (%d > %d)", mediaInfo.FileSize, channels.MaxAttachment))
	}
	if !c.isAllowedMediaURL(mediaInfo.URL) {
		return nil, errors.Join(channels.ErrPermanent, errors.New("cloudapi: media download URL host is not allowed"))
	}

	// The deadline covers the body, which the caller reads after Fetch returns;
	// it is released when the body is closed.
	dlCtx, dlCancel := context.WithTimeout(ctx, mediaTimeout)
	dlReq, err := http.NewRequestWithContext(dlCtx, http.MethodGet, mediaInfo.URL, nil)
	if err != nil {
		dlCancel()
		return nil, err
	}
	dlReq.Header.Set("Authorization", "Bearer "+c.accessToken)

	dlResp, err := c.client.Do(dlReq)
	if err != nil {
		dlCancel()
		return nil, err
	}
	if dlResp.StatusCode < 200 || dlResp.StatusCode >= 300 {
		dlResp.Body.Close()
		dlCancel()
		err := fmt.Errorf("cloudapi: media download http %d", dlResp.StatusCode)
		if dlResp.StatusCode >= 400 && dlResp.StatusCode < 500 && dlResp.StatusCode != http.StatusTooManyRequests {
			return nil, errors.Join(channels.ErrPermanent, err)
		}
		return nil, err
	}
	if dlResp.ContentLength > channels.MaxAttachment {
		dlResp.Body.Close()
		dlCancel()
		return nil, errors.Join(channels.ErrPermanent, fmt.Errorf("cloudapi: attachment exceeds max size (%d > %d)", dlResp.ContentLength, channels.MaxAttachment))
	}
	return &limitedReadCloser{
		rc:     dlResp.Body,
		limit:  channels.MaxAttachment,
		cancel: dlCancel,
	}, nil
}

func (c *Channel) isAllowedMediaURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	// When baseURL is overridden (e.g. local httptest server), allow that same host/scheme.
	if c.baseURL != defaultBaseURL {
		if base, err := url.Parse(c.baseURL); err == nil && u.Scheme == base.Scheme && strings.EqualFold(u.Host, base.Host) {
			return true
		}
	}
	if u.Scheme != "https" {
		return false
	}
	return host == "lookaside.fbsbx.com" ||
		strings.HasSuffix(host, ".fbsbx.com") ||
		strings.HasSuffix(host, ".fbcdn.net") ||
		strings.HasSuffix(host, ".whatsapp.net") ||
		host == "graph.facebook.com"
}

func (c *Channel) uploadMedia(ctx context.Context, att core.Attachment) (string, error) {
	// OpenOutbound confines the path, refuses links, checks content against the
	// MIME and verifies the signed handle token before any request is made.
	f, err := c.deps.Outbound.OpenOutbound(att)
	if err != nil {
		return "", err
	}
	defer f.Close()

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if err := mw.WriteField("messaging_product", "whatsapp"); err != nil {
		return "", err
	}
	mime := att.MIME
	if err := mw.WriteField("type", mime); err != nil {
		return "", err
	}
	filename := att.Name
	if filename == "" {
		filename = filepath.Base(att.Path)
	}
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename=%q`, filename))
	h.Set("Content-Type", mime)
	part, err := mw.CreatePart(h)
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(part, io.LimitReader(f, channels.MaxOutboundAttachment)); err != nil {
		return "", err
	}
	if err := mw.Close(); err != nil {
		return "", err
	}

	ctx, cancel := context.WithTimeout(ctx, mediaTimeout)
	defer cancel()
	endpoint := fmt.Sprintf("%s/%s/%s/media", c.baseURL, c.apiVersion, url.PathEscape(c.phoneNumberID))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, &buf)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+c.accessToken)
	req.Header.Set("Content-Type", mw.FormDataContentType())

	resp, err := c.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", c.apiError(ctx, resp.StatusCode, respBytes)
	}
	var out struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(respBytes, &out); err != nil {
		return "", fmt.Errorf("cloudapi: decode upload response: %w", err)
	}
	if out.ID == "" {
		return "", errors.New("cloudapi: missing media id in upload response")
	}
	return out.ID, nil
}

type limitedReadCloser struct {
	rc    io.ReadCloser
	limit int64
	read  int64
	// cancel releases the download deadline.
	cancel context.CancelFunc
}

func (l *limitedReadCloser) Read(p []byte) (int, error) {
	if l.read >= l.limit {
		var probe [1]byte
		n, err := l.rc.Read(probe[:])
		if n > 0 {
			return 0, errors.Join(channels.ErrPermanent, fmt.Errorf("cloudapi: attachment exceeds max size (%d)", l.limit))
		}
		return 0, err
	}
	rem := l.limit - l.read
	if int64(len(p)) > rem {
		p = p[:rem]
	}
	n, err := l.rc.Read(p)
	l.read += int64(n)
	if errors.Is(err, context.DeadlineExceeded) {
		err = fmt.Errorf("cloudapi: media download body timed out after %s (%d bytes read): %w", mediaTimeout, l.read, err)
	}
	return n, err
}

func (l *limitedReadCloser) Close() error {
	if l.cancel != nil {
		defer l.cancel()
	}
	return l.rc.Close()
}
