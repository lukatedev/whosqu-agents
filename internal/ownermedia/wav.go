package ownermedia

import (
	"bytes"
	"encoding/binary"
	"errors"
	"mime"
	"strconv"
	"strings"
)

// maxSpeech bounds synthesized speech: about five minutes of 24 kHz mono PCM.
const maxSpeech = 15 << 20

// SpeechWAV returns synthesized speech as a WAV file. WAV passes through;
// raw signed 16-bit little-endian PCM (audio/L16 or audio/pcm, mono unless
// the type says otherwise, 24 kHz unless it names a rate) gets a RIFF header.
func SpeechWAV(audio []byte, mimeType string) ([]byte, error) {
	if len(audio) == 0 || len(audio) > maxSpeech {
		return nil, errors.New("ownermedia: speech audio is empty or too large")
	}
	kind, params, err := mime.ParseMediaType(mimeType)
	if err != nil {
		return nil, ErrUnsupported
	}
	switch kind {
	case "audio/wav", "audio/x-wav", "audio/wave":
		if len(audio) < 44 || !bytes.HasPrefix(audio, []byte("RIFF")) || string(audio[8:12]) != "WAVE" {
			return nil, ErrUnsupported
		}
		return audio, nil
	case "audio/l16", "audio/pcm":
	default:
		return nil, ErrUnsupported
	}
	rate, channels := 24000, 1
	if v, ok := params["rate"]; ok {
		if rate, err = strconv.Atoi(strings.TrimSpace(v)); err != nil || rate < 8000 || rate > 48000 {
			return nil, ErrUnsupported
		}
	}
	if v, ok := params["channels"]; ok {
		if channels, err = strconv.Atoi(strings.TrimSpace(v)); err != nil || channels < 1 || channels > 2 {
			return nil, ErrUnsupported
		}
	}
	if len(audio)%(2*channels) != 0 {
		return nil, errors.New("ownermedia: speech PCM is not whole 16-bit frames")
	}
	out := make([]byte, 44, 44+len(audio))
	copy(out, "RIFF")
	binary.LittleEndian.PutUint32(out[4:], uint32(36+len(audio)))
	copy(out[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(out[16:], 16)
	binary.LittleEndian.PutUint16(out[20:], 1) // PCM
	binary.LittleEndian.PutUint16(out[22:], uint16(channels))
	binary.LittleEndian.PutUint32(out[24:], uint32(rate))
	binary.LittleEndian.PutUint32(out[28:], uint32(rate*channels*2))
	binary.LittleEndian.PutUint16(out[32:], uint16(channels*2))
	binary.LittleEndian.PutUint16(out[34:], 16)
	copy(out[36:], "data")
	binary.LittleEndian.PutUint32(out[40:], uint32(len(audio)))
	return append(out, audio...), nil
}
