package engine

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/gateway"
	"github.com/lukatedev/whosqu-agents/internal/media"
	"github.com/lukatedev/whosqu-agents/internal/outbound"
	"github.com/lukatedev/whosqu-agents/internal/ownermedia"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// speechGateway is the gateway seam of voice replies; *gateway.Service has it.
type speechGateway interface {
	Speak(context.Context, gateway.SpeechRequest) (gateway.Speech, error)
}

// prepareVoice converts the WAV into an Ogg Opus voice note in a sandboxed
// ffmpeg; tests replace it so they need neither ffmpeg nor bubblewrap.
var prepareVoice = ownermedia.Prepare

// sendReply sends the reply as a voice note when the agent enables voice
// replies and the inbound message carried audio. Any voice failure sends the
// text instead, so the reply is never dropped.
func (rt *runtime) sendReply(ctx context.Context, id core.Identity, in core.InboundMessage, out core.OutboundMessage) error {
	if !rt.tCfg.VoiceReplies.Enabled || !hasAudio(in) {
		return rt.send(ctx, id, out)
	}
	// Speak the redacted text, exactly what the text reply would carry.
	att, err := rt.voiceNote(ctx, id, redactOutbound(out).Text)
	if err == nil {
		voice := out
		voice.Text, voice.Attachments = "", []core.Attachment{att}
		if err = rt.send(ctx, id, voice); err == nil {
			return nil
		}
		_ = os.Remove(att.Path)
	}
	rt.log.Warn("voice reply failed; sending text", "turn", id.Turn, "error", rt.e.redact(err))
	return rt.send(ctx, id, out)
}

// speechModels is the tenant shared model list of the policy hook. The speech
// model is allowed only for voice replies' explicit Speak calls; Generate never
// asks for it because it is in no profile's model list.
func speechModels(tCfg config.TenantConfig) []string {
	if !tCfg.VoiceReplies.Enabled {
		return nil
	}
	return []string{tCfg.VoiceReplies.Model}
}

func hasAudio(msg core.InboundMessage) bool {
	for _, a := range msg.Attachments {
		if strings.HasPrefix(strings.ToLower(a.MIME), "audio/") {
			return true
		}
	}
	return false
}

// voiceNote synthesizes text with the turn identity and returns a sealed
// audio/ogg attachment in the contact's file directory.
func (rt *runtime) voiceNote(ctx context.Context, id core.Identity, text string) (core.Attachment, error) {
	sg, ok := rt.gateway.(speechGateway)
	if !ok {
		return core.Attachment{}, errors.New("gateway does not support speech")
	}
	vr := rt.tCfg.VoiceReplies
	speech, err := sg.Speak(ctx, gateway.SpeechRequest{Identity: id, Model: vr.Model, Voice: vr.Voice, Text: text})
	if err != nil {
		return core.Attachment{}, err
	}
	wav, err := ownermedia.SpeechWAV(speech.Audio, speech.MIME)
	if err != nil {
		return core.Attachment{}, err
	}
	// The contact's file directory, so Ley 1581 erasure and retention remove
	// the voice note with the rest of the contact's files.
	base, err := rt.e.opts.Home.TenantDir(rt.tenant)
	if err != nil {
		return core.Attachment{}, err
	}
	spool := filepath.Join(base, filepath.FromSlash(media.ContactDir(id.Principal)))
	if err := os.MkdirAll(spool, 0o700); err != nil {
		return core.Attachment{}, err
	}
	staged := filepath.Join(spool, "voice-"+rand.Text()+".wav")
	if err := os.WriteFile(staged, wav, 0o600); err != nil {
		return core.Attachment{}, err
	}
	defer os.Remove(staged)
	prep, err := prepareVoice(ctx, staged, spool)
	if err != nil {
		return core.Attachment{}, err
	}
	if !prep.Transcoded || prep.MIME != "audio/ogg" {
		return core.Attachment{}, errors.New("speech was not converted to a voice note")
	}
	_ = os.Chmod(prep.Path, 0o600)
	info, err := os.Stat(prep.Path)
	if err != nil {
		_ = os.Remove(prep.Path)
		return core.Attachment{}, err
	}
	att, err := outbound.Seal(rt.outGuard, core.Attachment{Name: "voice-reply.ogg", MIME: prep.MIME, Size: info.Size(),
		Path: prep.Path, Seconds: prep.Seconds})
	if err != nil {
		_ = os.Remove(prep.Path)
		return core.Attachment{}, err
	}
	return att, nil
}
