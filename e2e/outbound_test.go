//go:build e2e

package e2e

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/channels/fake"
	"github.com/lukatedev/whosqu-agents/pkg/app"
	"github.com/lukatedev/whosqu-agents/pkg/ext/extfake"
)

func TestOutbound_StagesOwnerAttachmentAndRejectsEscapes(t *testing.T) {
	home := newHome(t)
	dir := tenant(t, home, "sample", `name: Synthetic shop
plan: starter
profiles:
  owner:
    kind: owner
    channels: [fake]
    models: [fake/scripted]
`, `channels:
  - type: fake
    account: probe
alerts:
  destinations:
    - channel: fake
      account: probe
      chat: synthetic-owner
`)
	source := t.TempDir()
	pdf := []byte("%PDF-1.5\nSynthetic receipt\n%%EOF\n")
	writeFile(t, filepath.Join(source, "receipt.pdf"), pdf)
	other := filepath.Join(t.TempDir(), "other.pdf")
	writeFile(t, other, pdf)
	if err := os.Symlink(other, filepath.Join(source, "link.pdf")); err != nil {
		t.Fatal(err)
	}

	channel := fake.New("probe")
	instance := build(t, home, extfake.NewGateway(), app.WithChannelFactory(fakeChannelFactory{channel}))
	ctx := testContext(t)
	run(t, instance, ctx)
	for _, rel := range []string{"../other.pdf", "link.pdf"} {
		if _, err := instance.Engine().SendOwnerFile(ctx, "sample", source, rel, "blocked"); err == nil {
			t.Fatalf("accepted escaped file %q", rel)
		}
	}
	key, err := instance.Engine().SendOwnerFile(ctx, "sample", source, "receipt.pdf", "Receipt")
	if err != nil {
		t.Fatal(err)
	}
	sent, err := channel.WaitSent(ctx, 1)
	if err != nil || len(sent) != 1 || sent[0].ChatID != "synthetic-owner" ||
		sent[0].IdempotencyKey != key || len(sent[0].Attachments) != 1 {
		t.Fatalf("outbound attachment: %+v, error=%v", sent, err)
	}
	att := sent[0].Attachments[0]
	if att.MIME != "application/pdf" || att.Size != int64(len(pdf)) ||
		filepath.Dir(att.Path) != filepath.Join(dir, "owner-send") || att.HandleToken == "" {
		t.Fatalf("unexpected attachment metadata: %+v", att)
	}
	info, err := os.Stat(att.Path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("staged attachment mode: %v, %v", info, err)
	}
}
