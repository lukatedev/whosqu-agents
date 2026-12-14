package ownermedia

import (
	"bytes"
	"encoding/binary"
	"errors"
	"net/http"
	"testing"
)

func TestVoiceReplies_SpeechWAVHeader(t *testing.T) {
	pcm := []byte{1, 0, 2, 0, 3, 0, 4, 0}
	wav, err := SpeechWAV(pcm, "audio/L16;codec=pcm;rate=16000")
	if err != nil {
		t.Fatal(err)
	}
	le := binary.LittleEndian
	if len(wav) != 44+len(pcm) || string(wav[0:4]) != "RIFF" || le.Uint32(wav[4:]) != uint32(36+len(pcm)) ||
		string(wav[8:16]) != "WAVEfmt " || le.Uint32(wav[16:]) != 16 || le.Uint16(wav[20:]) != 1 ||
		le.Uint16(wav[22:]) != 1 || le.Uint32(wav[24:]) != 16000 || le.Uint32(wav[28:]) != 32000 ||
		le.Uint16(wav[32:]) != 2 || le.Uint16(wav[34:]) != 16 || string(wav[36:40]) != "data" ||
		le.Uint32(wav[40:]) != uint32(len(pcm)) || !bytes.Equal(wav[44:], pcm) {
		t.Fatalf("bad WAV header % x", wav[:44])
	}
	if got := http.DetectContentType(wav); got != "audio/wave" {
		t.Fatalf("sniffed as %q", got)
	}
	if def, _ := SpeechWAV(pcm, "audio/pcm"); le.Uint32(def[24:]) != 24000 {
		t.Fatal("default rate is not 24 kHz")
	}
	if same, err := SpeechWAV(wav, "audio/wav"); err != nil || !bytes.Equal(same, wav) {
		t.Fatalf("WAV did not pass through: %v", err)
	}
	for name, c := range map[string]struct {
		audio []byte
		mime  string
	}{
		"empty":       {nil, "audio/L16"},
		"odd frame":   {[]byte{1, 2, 3}, "audio/L16;rate=24000"},
		"bad rate":    {pcm, "audio/L16;rate=999999"},
		"other type":  {pcm, "audio/mpeg"},
		"fake wav":    {pcm, "audio/wav"},
		"bad mime":    {pcm, ";;"},
		"too large":   {make([]byte, maxSpeech+2), "audio/L16"},
		"bad channel": {pcm, "audio/L16;channels=9"},
	} {
		if _, err := SpeechWAV(c.audio, c.mime); err == nil {
			t.Errorf("%s accepted", name)
		} else if name == "other type" && !errors.Is(err, ErrUnsupported) {
			t.Errorf("other type: %v", err)
		}
	}
}
