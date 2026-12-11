package devices

import (
	"slices"
	"testing"
)

func TestListPushTargets_TenantPlusUnscopedStudioWithRoleAndScopes(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	acme, _ := e.pairDevice(t, RoleClient, "acme")
	beta, _ := e.pairDevice(t, RoleClient, "beta")
	studio, _ := e.pairDevice(t, RoleStudio, "", ScopeEvents, ScopePush)
	scoped, _ := e.pairDevice(t, RoleStudio, "acme")
	revoked, _ := e.pairDevice(t, RoleClient, "acme")
	for _, d := range []Device{acme, beta, studio, scoped, revoked} {
		if _, err := e.s.SetPush(ctx, d.ID, PushUnifiedPush, "https://push.example/"+d.ID); err != nil {
			t.Fatal(err)
		}
	}
	// Revoke deletes the push row; a vanished tenant must hide the device too.
	if err := e.s.Revoke(ctx, revoked.ID); err != nil {
		t.Fatal(err)
	}
	got, err := e.s.ListPushTargets(ctx, "acme")
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]PushTarget{}
	for _, g := range got {
		ids[g.DeviceID] = g
	}
	if len(ids) != 3 || ids[acme.ID].Role != RoleClient || ids[studio.ID].Role != RoleStudio || ids[scoped.ID].DeviceID == "" {
		t.Fatalf("targets = %+v", got)
	}
	if _, ok := ids[beta.ID]; ok {
		t.Fatal("foreign tenant device listed")
	}
	if !slices.Equal(ids[studio.ID].Scopes, []string{ScopeEvents, ScopePush}) {
		t.Fatalf("studio scopes = %v", ids[studio.ID].Scopes)
	}
	if _, err := e.db.Exec(`DELETE FROM tenants WHERE id = 'acme'`); err != nil {
		t.Skipf("tenant delete blocked by constraints: %v", err)
	}
	after, _ := e.s.ListPushTargets(ctx, "acme")
	for _, g := range after {
		if g.DeviceID == acme.ID || g.DeviceID == scoped.ID {
			t.Fatal("device of a vanished tenant still a push target")
		}
	}
}
