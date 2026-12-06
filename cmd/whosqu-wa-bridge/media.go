package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"

	wm "go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"
)

// The reference of an attachment carries what is needed to download and decrypt
// it, so that it survives a restart.
func encodeRef(m *waE2E.Message) (string, error) {
	b, err := proto.Marshal(m)
	return base64.RawURLEncoding.EncodeToString(b), err
}

type media interface {
	wm.DownloadableMessage
	GetFileLength() uint64
}

func decodeRef(ref string) (media, error) {
	b, err := base64.RawURLEncoding.DecodeString(ref)
	var m waE2E.Message
	if err == nil {
		err = proto.Unmarshal(b, &m)
	}
	switch {
	case err != nil:
	case m.ImageMessage != nil:
		return m.ImageMessage, nil
	case m.AudioMessage != nil:
		return m.AudioMessage, nil
	case m.VideoMessage != nil:
		return m.VideoMessage, nil
	case m.DocumentMessage != nil:
		return m.DocumentMessage, nil
	}
	return nil, errors.New("bridge: invalid attachment reference")
}

// maxAttachment is the size limit of an inbound attachment.
const maxAttachment = 15 << 20

// errTooLarge stops a download whose content exceeds the declared limit.
var errTooLarge = errors.New("bridge: file is too large")

// capped is a file that cannot grow beyond max bytes. It does not embed
// os.File, whose other write methods would pass the limit by.
type capped struct {
	f      *os.File
	max    int64
	offset int64
}

func (c *capped) Read(p []byte) (int, error) {
	n, err := c.f.Read(p)
	c.offset += int64(n)
	return n, err
}

func (c *capped) Write(p []byte) (int, error) {
	if c.offset+int64(len(p)) > c.max {
		return 0, errTooLarge
	}
	n, err := c.f.Write(p)
	c.offset += int64(n)
	return n, err
}

func (c *capped) Seek(offset int64, whence int) (int64, error) {
	n, err := c.f.Seek(offset, whence)
	if err == nil {
		c.offset = n
	}
	return n, err
}

func (c *capped) ReadAt(p []byte, off int64) (int, error) { return c.f.ReadAt(p, off) }

func (c *capped) WriteAt(p []byte, off int64) (int, error) {
	if off < 0 || off+int64(len(p)) > c.max {
		return 0, errTooLarge
	}
	return c.f.WriteAt(p, off)
}

func (c *capped) Truncate(size int64) error {
	if size > c.max {
		return errTooLarge
	}
	return c.f.Truncate(size)
}

func (c *capped) Stat() (os.FileInfo, error) { return c.f.Stat() }

// fetch downloads an inbound attachment. The content passes through a temporary
// file of the state directory that has no name, so nothing is left behind.
func (c *acct) fetch(ctx context.Context, att Attachment) (io.ReadCloser, error) {
	m, err := decodeRef(att.Ref)
	if err != nil {
		return nil, permanent(err)
	}
	if m.GetFileLength() > maxAttachment {
		return nil, permanent(errTooLarge)
	}
	cli, _ := c.session()
	if cli == nil || !cli.Connected() {
		return nil, errors.New("bridge: not connected")
	}
	f, err := os.CreateTemp(c.dir, ".wa-download-*")
	if err != nil {
		return nil, fmt.Errorf("bridge: download: %w", err)
	}
	if err := os.Remove(f.Name()); err != nil {
		f.Close()
		return nil, fmt.Errorf("bridge: download: %w", err)
	}
	// The encrypted form is a little longer than the content.
	err = cli.Download(ctx, m, &capped{f: f, max: maxAttachment + 1024})
	if err == nil {
		_, err = f.Seek(0, io.SeekStart)
	}
	if err != nil {
		f.Close()
		err = fmt.Errorf("bridge: download: %w", err)
		for _, final := range []error{errTooLarge, wm.ErrMediaDownloadFailedWith403, wm.ErrMediaDownloadFailedWith404,
			wm.ErrMediaDownloadFailedWith410, wm.ErrInvalidMediaHMAC, wm.ErrInvalidMediaSHA256, wm.ErrFileLengthMismatch} {
			if errors.Is(err, final) {
				return nil, permanent(err)
			}
		}
		return nil, err
	}
	return f, nil
}
