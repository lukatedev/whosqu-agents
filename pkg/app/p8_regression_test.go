package app

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

type brokenTemplateSource struct{ err error }

func (s brokenTemplateSource) LoadAll(context.Context) ([]ext.TemplateManifest, error) {
	return nil, s.err
}

func TestP8AppRejectsBrokenTemplateSource(t *testing.T) {
	home := config.Home(t.TempDir())
	cause := errors.New("synthetic template source failure")
	if _, err := New(WithHome(home), WithOffline(true), WithTemplateSource(brokenTemplateSource{cause})).Build(t.Context()); !errors.Is(err, cause) {
		t.Fatalf("startup = %v", err)
	}
}

func TestP8AppClosesStoreAndHomeLockWhenPanelCannotListen(t *testing.T) {
	home := config.Home(t.TempDir())
	i, err := New(WithHome(home), WithOffline(true), WithPanelAddr("malformed")).Build(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := i.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "listen for panel") {
		t.Fatalf("startup = %v", err)
	}
	if err := i.Store().Engine().PingContext(t.Context()); err == nil {
		t.Fatal("engine database survived startup failure")
	}
	next, err := New(WithHome(home), WithOffline(true)).Build(t.Context())
	if err != nil {
		t.Fatalf("home lock survived startup failure: %v", err)
	}
	if err := next.Close(); err != nil {
		t.Fatal(err)
	}
}
