// Package ownermedia prepares the video and audio files the operator sends over
// WhatsApp. It decides what WhatsApp takes as it is, converts what it does not
// and never changes the original. It runs in the owner CLI, which reads the
// files the operator names; the daemon only sends the copies in its spool.
// Probing and conversion need ffmpeg and ffprobe.
package ownermedia

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/mcp/sandbox"
)

// MaxVideo is the size up to which a video is sent as it is. A larger video is
// transcoded to fit under it.
const MaxVideo = 15_000_000

const (
	targetVideo           = 14_000_000 // bytes a transcoded video aims for, under MaxVideo
	videoW, videoH        = 720, 1280
	videoAudioKbps        = 96
	opusKbps              = 32
	aacKbps               = 128
	minVideoKbps          = 150
	maxVideoKbps          = 6000
	transcodeTimeout      = 10 * time.Minute
	maxOutboundAttachment = 50 << 20
)

// Info is what ffprobe reports about a media file.
type Info struct {
	Format     string  // container names, for example "mov,mp4,m4a,3gp,3g2,mj2"
	Duration   float64 // seconds
	VideoCodec string  // of the first video stream, "" when there is none
	AudioCodec string  // of the first audio stream, "" when there is none
	Width      int
	Height     int
}

func (i Info) has(format string) bool { return slices.Contains(strings.Split(i.Format, ","), format) }

const formatWhitelist = "mov,mp3,ogg,wav"

type parserRunner func(ctx context.Context, executable string, args []string, input, workspace string) ([]byte, error)

func runParser(ctx context.Context, executable string, args []string, input, workspace string) ([]byte, error) {
	binary, err := exec.LookPath(executable)
	if err != nil {
		return nil, err
	}
	binary, err = filepath.EvalSymlinks(binary)
	if err != nil {
		return nil, err
	}
	status, statusWriter, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer status.Close()
	defer statusWriter.Close()
	options := sandbox.Options{ReadOnlyFiles: []string{input}, JSONStatus: statusWriter}
	if workspace != "" {
		options.WritableDirs = []string{workspace}
	}
	cmd, err := sandbox.Command(ctx, binary, args, options)
	if err != nil {
		return nil, err
	}
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.Output()
	_ = statusWriter.Close()
	return out, parserError(ctx, err, status)
}

func parserError(ctx context.Context, err error, status io.Reader) error {
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return err
	}
	if len(exit.Stderr) > 0 {
		tail := bytes.TrimSpace(exit.Stderr)
		if len(tail) > 500 {
			tail = tail[:500]
		}
		err = fmt.Errorf("%w: %s", err, tail)
	}
	if ctx.Err() != nil {
		return errors.Join(ctx.Err(), err)
	}
	// Bubblewrap emits the child exit status separately from its own setup
	// failures. The first document may only report the sandbox PID.
	dec := json.NewDecoder(io.LimitReader(status, 4096))
	for {
		var report struct {
			ExitCode *int `json:"exit-code"`
		}
		if dec.Decode(&report) != nil {
			break
		}
		if report.ExitCode != nil && *report.ExitCode == exit.ExitCode() && *report.ExitCode > 0 && *report.ExitCode < 128 {
			return err
		}
	}
	return errors.Join(sandbox.ErrUnavailable, err)
}

// Inspect probes a local operator file in a network-isolated sandbox.
func Inspect(ctx context.Context, path string) (Info, error) {
	input, head, _, err := inspectInput(path)
	if err != nil {
		return Info{}, err
	}
	if rejectPlaylist(head) {
		return Info{}, ErrUnsupported
	}
	return inspect(ctx, input, runParser)
}

func inspect(ctx context.Context, path string, run parserRunner) (Info, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	out, err := run(ctx, "ffprobe", []string{
		"-v", "error", "-print_format", "json", "-show_format", "-show_streams",
		"-protocol_whitelist", "file", "-format_whitelist", formatWhitelist, "--", path,
	}, path, "")
	if err != nil {
		return Info{}, fmt.Errorf("ownermedia: ffprobe cannot read the file: %w", err)
	}
	var doc struct {
		Format struct {
			Name     string `json:"format_name"`
			Duration string `json:"duration"`
		} `json:"format"`
		Streams []struct {
			Type        string `json:"codec_type"`
			Codec       string `json:"codec_name"`
			Width       int    `json:"width"`
			Height      int    `json:"height"`
			Disposition struct {
				Attached int `json:"attached_pic"`
			} `json:"disposition"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		return Info{}, fmt.Errorf("ownermedia: ffprobe output: %w", err)
	}
	info := Info{Format: doc.Format.Name}
	info.Duration, _ = strconv.ParseFloat(doc.Format.Duration, 64)
	for _, s := range doc.Streams {
		if s.Disposition.Attached == 1 {
			continue
		}
		switch {
		case s.Type == "video" && info.VideoCodec == "":
			info.VideoCodec, info.Width, info.Height = s.Codec, s.Width, s.Height
		case s.Type == "audio" && info.AudioCodec == "":
			info.AudioCodec = s.Codec
		}
	}
	return info, nil
}

// Plan is what is sent: the type WhatsApp gets and whether the file is first
// transcoded into that type.
type Plan struct {
	MIME      string
	Transcode bool
}

// ErrUnsupported means the file is neither a type the channels send nor a
// video or audio file WhatsApp takes.
var ErrUnsupported = errors.New("ownermedia: unsupported file")

// Decide chooses the plan of a media file of the given size. MP4 video goes as
// it is when it is H.264 with AAC or no audio and fits in MaxVideo. Audio in
// Ogg is sent as a voice note, so it must be Opus; WAV is always converted to
// Ogg Opus. MP3 goes as it is.
func Decide(in Info, size int64) (Plan, error) {
	switch {
	case in.has("mp4") && in.VideoCodec != "":
		transcode := size > MaxVideo || in.VideoCodec != "h264" || (in.AudioCodec != "" && in.AudioCodec != "aac")
		return Plan{MIME: "video/mp4", Transcode: transcode}, nil
	case in.has("mp4") && in.AudioCodec != "":
		return Plan{MIME: "audio/mp4", Transcode: in.AudioCodec != "aac"}, nil
	case in.has("ogg") && in.VideoCodec == "" && in.AudioCodec != "":
		return Plan{MIME: "audio/ogg", Transcode: in.AudioCodec != "opus"}, nil
	case in.has("wav") && in.VideoCodec == "" && in.AudioCodec != "":
		return Plan{MIME: "audio/ogg", Transcode: true}, nil
	case in.has("mp3") && in.VideoCodec == "" && in.AudioCodec == "mp3":
		return Plan{MIME: "audio/mpeg"}, nil
	}
	return Plan{}, ErrUnsupported
}

// VideoKbps is the video bitrate that fits a transcoded video of the given
// duration into targetVideo bytes, after the audio track.
func VideoKbps(duration float64) (int, error) {
	if duration <= 0 || math.IsNaN(duration) || math.IsInf(duration, 0) {
		return 0, errors.New("ownermedia: the video has no duration")
	}
	bits := float64(targetVideo*8) - float64(videoAudioKbps*1000)*duration
	kbps := int(bits / duration / 1000)
	if kbps < minVideoKbps {
		return 0, errors.New("ownermedia: the video is too long to fit under 15 MB at 720x1280; send a shorter cut")
	}
	return min(kbps, maxVideoKbps), nil
}

// args builds the ffmpeg arguments that turn in into out as plan says.
func args(plan Plan, in, out string, kbps int) []string {
	base := []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-y", "-protocol_whitelist", "file", "-format_whitelist", formatWhitelist, "-i", in}
	switch plan.MIME {
	case "video/mp4":
		vf := fmt.Sprintf("scale=%d:%d:force_original_aspect_ratio=decrease,pad=%d:%d:(ow-iw)/2:(oh-ih)/2,setsar=1,format=yuv420p",
			videoW, videoH, videoW, videoH)
		return append(base, "-map", "0:v:0", "-map", "0:a:0?", "-vf", vf,
			"-c:v", "libx264", "-profile:v", "baseline", "-level", "3.1", "-preset", "medium",
			"-b:v", fmt.Sprintf("%dk", kbps), "-maxrate", fmt.Sprintf("%dk", kbps*3/2), "-bufsize", fmt.Sprintf("%dk", kbps*2),
			"-c:a", "aac", "-b:a", fmt.Sprintf("%dk", videoAudioKbps), "-ac", "2",
			"-movflags", "+faststart", "-f", "mp4", "--", out)
	case "audio/ogg":
		return append(base, "-vn", "-c:a", "libopus", "-b:a", fmt.Sprintf("%dk", opusKbps), "-ac", "1",
			"-application", "voip", "-f", "ogg", "--", out)
	default:
		return append(base, "-vn", "-c:a", "aac", "-b:a", fmt.Sprintf("%dk", aacKbps), "-f", "ipod", "--", out)
	}
}

func transcode(ctx context.Context, plan Plan, in, out string, kbps int, run parserRunner) error {
	ctx, cancel := context.WithTimeout(ctx, transcodeTimeout)
	defer cancel()
	_, err := run(ctx, "ffmpeg", args(plan, in, out, kbps), in, filepath.Dir(out))
	if err != nil {
		return fmt.Errorf("ownermedia: ffmpeg failed: %w", err)
	}
	return nil
}

// Prepared is a file ready to queue. Path is the original file unless
// Transcoded is set; then it is a new file in the work directory.
type Prepared struct {
	Path       string
	MIME       string
	Transcoded bool
	Seconds    uint32
	Width      uint32
	Height     uint32
}

// Prepare checks a file the operator named and makes it sendable. PDFs and
// images that channels accept pass unchanged, without ffmpeg. Other media is
// probed, decided by Decide and transcoded into workDir when needed.
func Prepare(ctx context.Context, path, workDir string) (Prepared, error) {
	return prepare(ctx, path, workDir, runParser)
}

func prepare(ctx context.Context, path, workDir string, run parserRunner) (Prepared, error) {
	input, head, size, err := inspectInput(path)
	if err != nil {
		return Prepared{}, err
	}
	if rejectPlaylist(head) {
		return Prepared{}, ErrUnsupported
	}
	switch sniffed := http.DetectContentType(head); sniffed {
	case "application/pdf", "image/png", "image/jpeg", "image/webp":
		if size > maxOutboundAttachment {
			return Prepared{}, errors.New("ownermedia: file exceeds outbound size limit")
		}
		return Prepared{Path: path, MIME: sniffed}, nil
	}
	info, err := inspect(ctx, input, run)
	if err != nil {
		// Only a file ffprobe refused is "unsupported"; a missing sandbox, a missing
		// binary or a cancelled context is an environment fault the caller must see.
		var exit *exec.ExitError
		if errors.As(err, &exit) && !errors.Is(err, sandbox.ErrUnavailable) &&
			!errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			return Prepared{}, errors.Join(ErrUnsupported, err)
		}
		return Prepared{}, err
	}
	plan, err := Decide(info, size)
	if err != nil {
		return Prepared{}, err
	}
	if !(info.Duration > 0) || math.IsInf(info.Duration, 0) {
		return Prepared{}, errors.New("ownermedia: the file has no readable duration")
	}
	prep := Prepared{Path: path, MIME: plan.MIME,
		Seconds: clampUint32(math.Round(info.Duration)),
		Width:   clampUint32(float64(info.Width)), Height: clampUint32(float64(info.Height)),
	}
	if !plan.Transcode {
		if size > maxOutboundAttachment {
			return Prepared{}, errors.New("ownermedia: file exceeds outbound size limit")
		}
		return prep, nil
	}
	kbps := 0
	if plan.MIME == "video/mp4" {
		if kbps, err = VideoKbps(info.Duration); err != nil {
			return Prepared{}, err
		}
		prep.Width, prep.Height = videoW, videoH
	}
	workDir, err = filepath.Abs(workDir)
	if err != nil {
		return Prepared{}, err
	}
	staging, err := os.MkdirTemp(workDir, ".convert-")
	if err != nil {
		return Prepared{}, err
	}
	defer os.RemoveAll(staging)
	output, err := os.CreateTemp(staging, "converted-")
	if err != nil {
		return Prepared{}, err
	}
	defer output.Close()
	if err := transcode(ctx, plan, input, output.Name(), kbps, run); err != nil {
		return Prepared{}, err
	}
	st, err := os.Lstat(output.Name())
	if err != nil {
		return Prepared{}, err
	}
	original, err := output.Stat()
	if err != nil {
		return Prepared{}, err
	}
	if !st.Mode().IsRegular() || !os.SameFile(st, original) {
		return Prepared{}, errors.New("ownermedia: converter replaced the output file")
	}
	if st.Size() == 0 || st.Size() > maxOutboundAttachment || (plan.MIME == "video/mp4" && st.Size() > MaxVideo) {
		return Prepared{}, errors.New("ownermedia: the converted file is empty or exceeds the outbound size limit")
	}
	if err := output.Chmod(0o600); err != nil {
		return Prepared{}, err
	}
	if err := output.Sync(); err != nil {
		return Prepared{}, err
	}
	path = filepath.Join(workDir, filepath.Base(output.Name()))
	if err := os.Link(output.Name(), path); err != nil {
		return Prepared{}, err
	}
	prep.Path, prep.Transcoded = path, true
	return prep, nil
}

func clampUint32(value float64) uint32 {
	if math.IsNaN(value) || value <= 0 {
		return 0
	}
	return uint32(min(value, math.MaxUint32))
}

func inspectInput(path string) (string, []byte, int64, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", nil, 0, err
	}
	f, err := os.OpenFile(abs, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", nil, 0, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", nil, 0, err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return "", nil, 0, ErrUnsupported
	}
	head := make([]byte, 512)
	n, err := io.ReadFull(f, head)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		return "", nil, 0, err
	}
	return abs, head[:n], info.Size(), nil
}

func rejectPlaylist(head []byte) bool {
	text := bytes.TrimSpace(bytes.TrimPrefix(head, []byte("\ufeff")))
	return bytes.HasPrefix(text, []byte("#EXTM3U")) ||
		bytes.HasPrefix(text, []byte("ffconcat version")) ||
		bytes.HasPrefix(text, []byte("[playlist]"))
}
