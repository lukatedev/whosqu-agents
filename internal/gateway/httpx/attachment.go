package httpx

import (
	"context"
	"encoding/base64"
	"net/http"
	"strings"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// Size caps match internal/catmedia (images, PDFs) and internal/media (audio).
const (
	MaxImageBytes = 5 << 20
	MaxAudioBytes = 15 << 20
	MaxPDFBytes   = 15_000_000
)

// AttachmentReader returns the bytes of a stored attachment. It must confine
// the read to the identity's tenant and refuse anything it cannot verify.
type AttachmentReader func(ctx context.Context, id core.Identity, att core.Attachment, limit int64) ([]byte, error)

type attachmentKey struct{}

// WithAttachmentReader makes stored attachments readable by providers for one call.
func WithAttachmentReader(ctx context.Context, r AttachmentReader) context.Context {
	if r == nil {
		return ctx
	}
	return context.WithValue(ctx, attachmentKey{}, r)
}

// Kind classifies an attachment payload.
type Kind string

const (
	KindImage Kind = "image"
	KindAudio Kind = "audio"
	KindPDF   Kind = "pdf"
)

// Media is an attachment resolved for a provider. When Note is not empty the
// provider must send the note as text and nothing else.
type Media struct {
	Kind Kind
	MIME string
	Name string
	Data []byte
	Note string
}

// Base64 returns the standard base64 encoding of the payload.
func (m Media) Base64() string { return base64.StdEncoding.EncodeToString(m.Data) }

// DataURL returns a data: URL for the payload.
func (m Media) DataURL() string { return "data:" + m.MIME + ";base64," + m.Base64() }

var (
	imageTypes = map[string]bool{"image/jpeg": true, "image/png": true, "image/webp": true, "image/gif": true}
	audioTypes = map[string]bool{"audio/ogg": true, "audio/mpeg": true, "audio/mp4": true, "audio/wav": true, "audio/flac": true}
)

func classify(mime string) (Kind, int64, bool) {
	switch {
	case imageTypes[mime]:
		return KindImage, MaxImageBytes, true
	case audioTypes[mime]:
		return KindAudio, MaxAudioBytes, true
	case mime == "application/pdf":
		return KindPDF, MaxPDFBytes, true
	}
	return "", 0, false
}

// ResolveAttachment reads an attachment through the call's reader. Unknown
// types, oversize files, unreadable files and images whose bytes disagree with
// the declared type fail closed into a text note; raw bytes never become text.
func ResolveAttachment(ctx context.Context, id core.Identity, att *core.Attachment) Media {
	if att == nil {
		return Media{}
	}
	mime := strings.ToLower(strings.TrimSpace(att.MIME))
	kind, limit, ok := classify(mime)
	if !ok {
		return Media{Note: "[attachment omitted: unsupported type]"}
	}
	omitted := Media{Kind: kind, MIME: mime, Name: att.Name, Note: "[" + string(kind) + " omitted]"}
	reader, _ := ctx.Value(attachmentKey{}).(AttachmentReader)
	if reader == nil || att.Size > limit {
		return omitted
	}
	data, err := reader(ctx, id, *att, limit)
	if err != nil || len(data) == 0 || int64(len(data)) > limit {
		return omitted
	}
	if kind == KindImage && http.DetectContentType(data) != mime {
		return omitted
	}
	return Media{Kind: kind, MIME: mime, Name: att.Name, Data: data}
}
