package catmedia_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/catmedia"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/media"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// The poster of a video is stored under a name the media reader already lets
// the tagger read, so the reader is not widened for videos.
func TestCatalogAutotag_PosterNameIsReadableByTaggerOnly(t *testing.T) {
	home := config.Home(t.TempDir())
	p := core.Profile{ID: "owner", TenantID: "catalog-test", Kind: core.ProfileOwner}
	if err := home.InitTenant(p.TenantID, p.ID); err != nil {
		t.Fatal(err)
	}
	base, _ := home.TenantDir(p.TenantID)
	name := catmedia.PosterName("demo-clip-video")
	if err := os.MkdirAll(filepath.Join(base, catmedia.Dir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, catmedia.Dir, name), []byte("\xff\xd8\xffposter"), 0o600); err != nil {
		t.Fatal(err)
	}
	read := media.Reader(home)
	att := core.Attachment{Path: catmedia.Dir + "/" + name}
	for principal, want := range map[core.PrincipalID]bool{catmedia.TaggerPrincipal: true, "job:other": false} {
		id, err := core.NewIdentity(p.TenantID, p, principal, core.TrustOwner, core.OriginJob, "", "turn")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := read(t.Context(), id, att, 1<<20); (err == nil) != want {
			t.Fatalf("%s read the poster: %v, want %v", principal, err == nil, want)
		}
	}
}
