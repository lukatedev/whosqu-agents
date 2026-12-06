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

// MaxOutboundAttachment is the hard size limit of a file an adapter sends. The
// agent configuration may set a lower one.
const MaxOutboundAttachment = 50 << 20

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

// open opens the file confined to Root with O_NOFOLLOW and rejects links in any
// component of the path.
func (g OutboundGuard) open(rel string) (*os.File, error) {
	root, err := os.OpenRoot(g.Root)
	if err != nil {
		return nil, errors.New("outbound directory unavailable")
	}
	defer root.Close()
	parts := strings.Split(rel, "/")
	for i := range parts {
		info, err := root.Lstat(strings.Join(parts[:i+1], "/"))
		if err != nil || info.Mode()&fs.ModeSymlink != 0 {
			return nil, errors.New("not a regular file")
		}
	}
	f, err := root.OpenFile(rel, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, errors.New("cannot be opened")
	}
	return f, nil
}

// inspect applies the file checks and returns the content hash.
func (g OutboundGuard) inspect(att core.Attachment) (*os.File, string, int64, []byte, error) {
	if !g.configured() {
		return nil, "", 0, nil, errors.New("outbound guard is not configured")
	}
	if !sendable(att.MIME) {
		return nil, "", 0, nil, errors.New("a path and an allowed type are required")
	}
	rel, err := g.rel(att.Path)
	if err != nil {
		return nil, "", 0, nil, err
	}
	f, err := g.open(rel)
	if err != nil {
		return nil, "", 0, nil, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > MaxOutboundAttachment {
		f.Close()
		return nil, "", 0, nil, errors.New("not a regular file, empty or too large")
	}
	h := sha256.New()
	head := make([]byte, 512)
	n, _ := io.ReadFull(f, head)
	head = head[:n]
	if !contentMatches(att.MIME, sniff(head)) {
		f.Close()
		return nil, "", 0, nil, fmt.Errorf("content does not match %s", att.MIME)
	}
	h.Write(head)
	if _, err := io.Copy(h, io.LimitReader(f, MaxOutboundAttachment)); err != nil {
		f.Close()
		return nil, "", 0, nil, errors.New("cannot be read")
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		f.Close()
		return nil, "", 0, nil, errors.New("cannot be read")
	}
	return f, rel, info.Size(), h.Sum(nil), nil
}

// Sign returns the handle token for an attachment file. The tool that chooses
// the file calls it; the outbox carries the token in Attachment.HandleToken.
func (g OutboundGuard) Sign(att core.Attachment) (string, error) {
	f, rel, size, sum, err := g.inspect(att)
	if err != nil {
		return "", errors.Join(ErrPermanent, errors.New("channels: attachment: "+err.Error()))
	}
	f.Close()
	return g.token(rel, att.MIME, size, sum), nil
}

// OpenOutbound opens the file of an outbound attachment. It refuses anything
// outside Root, anything that is not a regular file (a link included), an
// empty or oversized file, content that is not the type it is sent as, and a
// missing or stale handle token. Every refusal is permanent.
func (g OutboundGuard) OpenOutbound(att core.Attachment) (*os.File, error) {
	f, rel, size, sum, err := g.inspect(att)
	if err != nil {
		return nil, errors.Join(ErrPermanent, errors.New("channels: attachment: "+err.Error()))
	}
	want := g.token(rel, att.MIME, size, sum)
	if !hmac.Equal([]byte(want), []byte(att.HandleToken)) {
		f.Close()
		return nil, errors.Join(ErrPermanent, errors.New("channels: attachment: handle token does not match the file"))
	}
	return f, nil
}
