package ownermedia

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// MaxPoster bounds the JPEG a poster frame may produce.
const MaxPoster = 5 << 20

// PosterFrame extracts one representative JPEG frame of a video with ffmpeg in
// the network-isolated sandbox. The video is copied into a private staging
// directory under workDir, which is removed afterwards, so the sandbox sees
// only that copy and one empty output directory.
func PosterFrame(ctx context.Context, video io.Reader, workDir string) ([]byte, error) {
	return posterFrame(ctx, video, workDir, runParser)
}

func posterFrame(ctx context.Context, video io.Reader, workDir string, run parserRunner) ([]byte, error) {
	workDir, err := filepath.Abs(workDir)
	if err != nil {
		return nil, err
	}
	staging, err := os.MkdirTemp(workDir, ".poster-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(staging)
	inDir, outDir := filepath.Join(staging, "in"), filepath.Join(staging, "out")
	if err := errors.Join(os.Mkdir(inDir, 0o700), os.Mkdir(outDir, 0o700)); err != nil {
		return nil, err
	}
	in := filepath.Join(inDir, "video")
	f, err := os.OpenFile(in, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	n, err := io.Copy(f, io.LimitReader(video, maxOutboundAttachment+1))
	if err := errors.Join(err, f.Close()); err != nil {
		return nil, err
	}
	if n == 0 || n > maxOutboundAttachment {
		return nil, ErrUnsupported
	}
	out := filepath.Join(outDir, "poster.jpg")
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if _, err := run(ctx, "ffmpeg", []string{
		"-hide_banner", "-loglevel", "error", "-nostdin", "-y", "-protocol_whitelist", "file", "-format_whitelist", formatWhitelist,
		"-t", "20", "-i", in, "-map", "0:v:0", "-an",
		"-vf", "thumbnail,scale=w=720:h=720:force_original_aspect_ratio=decrease,format=yuvj420p",
		"-frames:v", "1", "-c:v", "mjpeg", "-q:v", "4", "-f", "mjpeg", "--", out,
	}, in, outDir); err != nil {
		return nil, fmt.Errorf("ownermedia: ffmpeg poster failed: %w", err)
	}
	pf, err := os.OpenFile(out, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer pf.Close()
	if st, err := pf.Stat(); err != nil || !st.Mode().IsRegular() {
		return nil, errors.New("ownermedia: the poster is not a regular file")
	}
	data, err := io.ReadAll(io.LimitReader(pf, MaxPoster+1))
	if err != nil {
		return nil, err
	}
	if len(data) > MaxPoster || http.DetectContentType(data) != "image/jpeg" {
		return nil, errors.New("ownermedia: the poster is not a JPEG within the size limit")
	}
	return data, nil
}
