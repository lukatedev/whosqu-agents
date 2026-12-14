package media

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/catmedia"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func TestMediaReader_CatalogImageReadableOnlyByTaggerJob(t *testing.T) {
	home := config.Home(t.TempDir())
	p := core.Profile{ID: "owner", TenantID: "media-test", Kind: core.ProfileOwner}
	if err := home.InitTenant(p.TenantID, p.ID); err != nil {
		t.Fatal(err)
	}
	base, _ := home.TenantDir(p.TenantID)
	if err := os.Mkdir(filepath.Join(base, "media"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"bag.png", "index.yaml"} {
		if err := os.WriteFile(filepath.Join(base, "media", name), []byte("synthetic"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var mkAs func(core.PrincipalID, core.TurnOrigin) core.Identity
	mk := func(origin core.TurnOrigin) core.Identity {
		return mkAs(catmedia.TaggerPrincipal, origin)
	}
	mkAs = func(principal core.PrincipalID, origin core.TurnOrigin) core.Identity {
		id, err := core.NewIdentity(p.TenantID, p, principal, core.TrustOwner, origin, "", "turn")
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	read := Reader(home)
	if b, err := read(t.Context(), mk(core.OriginJob), core.Attachment{Path: "media/bag.png"}, 100); err != nil || string(b) != "synthetic" {
		t.Fatalf("job read: %q %v", b, err)
	}
	if _, err := read(t.Context(), mk(core.OriginDirect), core.Attachment{Path: "media/bag.png"}, 100); err == nil {
		t.Fatal("a direct identity read the catalog")
	}
	for _, other := range []core.PrincipalID{"job:x", "job:system:agent_prompt:catalog-tagger", "c_contact"} {
		if _, err := read(t.Context(), mkAs(other, core.OriginJob), core.Attachment{Path: "media/bag.png"}, 100); err == nil {
			t.Fatalf("job principal %s read the catalog", other)
		}
	}
	for _, path := range []string{"media/index.yaml", "media/../agent.yaml", "media/sub/bag.png"} {
		if _, err := read(t.Context(), mk(core.OriginJob), core.Attachment{Path: path}, 100); err == nil {
			t.Fatalf("job read %s", path)
		}
	}
}
