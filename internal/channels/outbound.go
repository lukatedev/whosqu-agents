package channels

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// MaxOutboundAttachment is the 50 MiB ceiling for outbound files. It keeps
// document uploads below WhatsApp's 100 MB limit to bound upload resource use.
// Images are capped at 5 MiB and audio and video at 16 MiB for WhatsApp.
// MaxAttachment is the separate 15 MiB cap for inbound processing.
const MaxOutboundAttachment = 50 << 20

// outboundSizeLimit returns the upload cap for an allowlisted MIME type.
func outboundSizeLimit(mime string) int64 {
	switch {
	case strings.HasPrefix(mime, "image/"):
		return 5 << 20
	case strings.HasPrefix(mime, "audio/"), strings.HasPrefix(mime, "video/"):
		return 16 << 20
	default:
		return MaxOutboundAttachment
	}
}

// OutboundMIME lists the types an agent may send: documents and images.
var OutboundMIME = []string{"application/pdf", "image/png", "image/jpeg", "image/webp"}

// OwnerMIME lists the media the operator sends with the owner CLI. Agents cannot
// choose these types. The adapter sends a video as a video message and audio as
// an audio message; audio/ogg is a voice note.
var OwnerMIME = []string{"video/mp4", "audio/ogg", "audio/mpeg", "audio/mp4"}

// sniffAlias lists what sniff reports for a type of OwnerMIME that it does not
// name itself. audio/mp4 is an ISO base media file (ftyp box), never an opaque
// octet-stream: an unrecognised binary must not pass as audio.
var sniffAlias = map[string][]string{
	"audio/ogg": {"application/ogg"},
	"audio/mp4": {"video/mp4"},
}

// sendable reports whether an adapter sends a file of this type.
func sendable(mime string) bool {
	return slices.Contains(OutboundMIME, mime) || slices.Contains(OwnerMIME, mime)
}

// contentMatches reports whether the sniffed type of a file fits the type it is sent as.
func contentMatches(mime, sniffed string) bool {
	return sniffed == mime || slices.Contains(sniffAlias[mime], sniffed)
}

// sniff detects the content type of the first bytes of a file. It adds what
// http.DetectContentType misses: any ISO base media file (an ftyp box, so
// MP4 and QuickTime) is video/mp4, and an MPEG audio stream with or without an
// ID3 tag is audio/mpeg.
func sniff(head []byte) string {
	if len(head) >= 12 && string(head[4:8]) == "ftyp" {
		return "video/mp4"
	}
	if len(head) >= 3 && string(head[:3]) == "ID3" {
		return "audio/mpeg"
	}
	if len(head) >= 4 && head[0] == 0xFF && head[1]&0xE0 == 0xE0 &&
		(head[1]>>3)&3 != 1 && (head[1]>>1)&3 != 0 && head[2]>>4 != 0xF && (head[2]>>2)&3 != 3 {
		return "audio/mpeg"
	}
	return http.DetectContentType(head)
}

// OutboundGuard verifies and opens the files an adapter uploads. The checks
// repeat the ones of the tool that chose the file, because the outbox queue
// sits in between: the path is confined to Root, the file must be a regular file
// that is not a link, MIME and content must agree, and the handle token signed
// by the tool (Sign) must still match the content. The zero value refuses every
// file.
type OutboundGuard struct {
	// Root is the directory that holds outbound media (never the tenant home
	// with its databases).
	Root string
	// Key signs and verifies handle tokens.
	Key    []byte
	Tenant core.TenantID
}

func (g OutboundGuard) token(rel, mime string, size int64, sum []byte) string {
	m := hmac.New(sha256.New, g.Key)
	for _, f := range []string{"whosqu-handle-v1", string(g.Tenant), rel, mime, strconv.FormatInt(size, 10), hex.EncodeToString(sum)} {
		fmt.Fprintf(m, "%d:%s", len(f), f)
	}
	return hex.EncodeToString(m.Sum(nil))
}

func (g OutboundGuard) configured() bool { return g.Root != "" && len(g.Key) >= 16 && g.Tenant != "" }

// rel confines p to Root and returns its slash path relative to Root.
func (g OutboundGuard) rel(p string) (string, error) {
	if p == "" {
		return "", errors.New("a path is required")
	}
	if filepath.IsAbs(p) {
		r, err := filepath.Rel(g.Root, p)
		if err != nil {
			return "", errors.New("path outside the outbound directory")
		}
		p = r
	}
	p = path.Clean(filepath.ToSlash(p))
	if p == "." || p == ".." || strings.HasPrefix(p, "../") || path.IsAbs(p) {
		return "", errors.New("path outside the outbound directory")
	}
	return p, nil
}

// ioFailure marks an attachment error that may pass (descriptor exhaustion, a
// busy disk, a file being rotated): the send is retried, not dead-lettered.
type ioFailure struct{ err error }

func (e ioFailure) Error() string { return e.err.Error() }
func (e ioFailure) Unwrap() error { return e.err }

// failure keeps the cause. A file that is gone or is not a plain file is a
// refusal (permanent); any other I/O error is retryable.
func failure(what string, err error) error {
	err = fmt.Errorf("%s: %w", what, err)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.EISDIR) {
		return err
	}
	return ioFailure{err}
}

// refusal wraps an inspect error for the caller: permanent unless it is an I/O failure.
func refusal(err error) error {
	if errors.As(err, &ioFailure{}) {
		return fmt.Errorf("channels: attachment: %w", err)
	}
	return errors.Join(ErrPermanent, fmt.Errorf("channels: attachment: %w", err))
}

// open opens the file confined to Root with O_NOFOLLOW and rejects links in any
// component of the path.
func (g OutboundGuard) open(rel string) (*os.File, error) {
	root, err := os.OpenRoot(g.Root)
	if err != nil {
		return nil, ioFailure{fmt.Errorf("outbound directory unavailable: %w", err)}
	}
	defer root.Close()
	parts := strings.Split(rel, "/")
	for i := range parts {
		info, err := root.Lstat(strings.Join(parts[:i+1], "/"))
		if err != nil {
			return nil, failure("not a regular file", err)
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return nil, errors.New("not a regular file: link in path")
		}
	}
	f, err := root.OpenFile(rel, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, failure("cannot be opened", err)
	}
	return f, nil
}

// inspect applies the file checks and returns the content hash and the size of
// the bytes it read. With keep it also returns an unlinked private copy of
// exactly those bytes, positioned at 0: the sender reads the copy, so the token
// covers what is sent even when the original changes after the check.
func (g OutboundGuard) inspect(att core.Attachment, keep bool) (*os.File, string, int64, []byte, error) {
	if !g.configured() {
		return nil, "", 0, nil, errors.New("outbound guard is not configured")
	}
	if !sendable(att.MIME) {
		return nil, "", 0, nil, errors.New("a path and an allowed type are required")
	}
	limit := outboundSizeLimit(att.MIME)
	tooLarge := func() error {
		return fmt.Errorf("%s exceeds the outbound limit of %d MiB", att.MIME, limit>>20)
	}
	rel, err := g.rel(att.Path)
	if err != nil {
		return nil, "", 0, nil, err
	}
	src, err := g.open(rel)
	if err != nil {
		return nil, "", 0, nil, err
	}
	defer src.Close()
	info, err := src.Stat()
	if err != nil {
		return nil, "", 0, nil, failure("cannot be read", err)
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return nil, "", 0, nil, errors.New("not a regular file or empty")
	}
	if info.Size() > limit {
		return nil, "", 0, nil, tooLarge()
	}
	head := make([]byte, 512)
	n, err := io.ReadFull(src, head)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, "", 0, nil, failure("cannot be read", err)
	}
	head = head[:n]
	if !contentMatches(att.MIME, sniff(head)) {
		return nil, "", 0, nil, fmt.Errorf("content does not match %s", att.MIME)
	}
	h := sha256.New()
	var w io.Writer = h
	var dst *os.File
	if keep {
		if dst, err = os.CreateTemp("", "whosqu-outbound-*"); err != nil {
			return nil, "", 0, nil, failure("cannot be copied", err)
		}
		_ = os.Remove(dst.Name()) // anonymous from now on
		w = io.MultiWriter(h, dst)
	}
	fail := func(err error) (*os.File, string, int64, []byte, error) {
		if dst != nil {
			dst.Close()
		}
		return nil, "", 0, nil, err
	}
	if _, err := w.Write(head); err != nil {
		return fail(failure("cannot be copied", err))
	}
	rest, err := io.Copy(w, io.LimitReader(src, limit+1-int64(n)))
	if err != nil {
		return fail(failure("cannot be read", err))
	}
	size := int64(n) + rest
	if size > limit {
		return fail(tooLarge())
	}
	if dst != nil {
		if _, err := dst.Seek(0, io.SeekStart); err != nil {
			return fail(failure("cannot be read", err))
		}
	}
	return dst, rel, size, h.Sum(nil), nil
}

// Sign returns the handle token for an attachment file. The tool that chooses
// the file calls it; the outbox carries the token in Attachment.HandleToken.
func (g OutboundGuard) Sign(att core.Attachment) (string, error) {
	_, rel, size, sum, err := g.inspect(att, false)
	if err != nil {
		return "", refusal(err)
	}
	return g.token(rel, att.MIME, size, sum), nil
}

// OpenOutbound opens the file of an outbound attachment. It refuses anything
// outside Root, anything that is not a regular file (a link included), an
// empty or oversized file, content that is not the type it is sent as, and a
// missing or stale handle token. Refusals are permanent; a transient I/O error
// keeps its cause and is retryable. The returned file is a private copy of the
// bytes the token was computed over.
func (g OutboundGuard) OpenOutbound(att core.Attachment) (*os.File, error) {
	f, rel, size, sum, err := g.inspect(att, true)
	if err != nil {
		return nil, refusal(err)
	}
	want := g.token(rel, att.MIME, size, sum)
	if !hmac.Equal([]byte(want), []byte(att.HandleToken)) {
		f.Close()
		return nil, errors.Join(ErrPermanent, errors.New("channels: attachment: handle token does not match the file"))
	}
	return f, nil
}
