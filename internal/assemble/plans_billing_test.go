package assemble

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

func TestDefaultPlans_AllBYOKWithFullWhitelist(t *testing.T) {
	for name, spec := range DefaultPlans() {
		if spec.BillingMode != ext.BillingBYOK || !spec.ClientManagesKeys() {
			t.Errorf("%s: billing mode %q, want byok", name, spec.BillingMode)
		}
		if !slices.Equal(spec.ClientAllowedSettings, config.ClientSettingKeys()) {
			t.Errorf("%s: allowed settings %v, want full whitelist", name, spec.ClientAllowedSettings)
		}
	}
}

func loadPlansYAML(t *testing.T, doc string) (*PlanCatalog, error) {
	t.Helper()
	home := config.Home(t.TempDir())
	if err := os.WriteFile(home.PlansFile(), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	return LoadPlanCatalog(home)
}

func TestLoadPlanCatalog_BillingModeAndSettingsValidated(t *testing.T) {
	c, err := loadPlansYAML(t, `plans:
  hosted:
    daily_ai_requests: 100
    billing_mode: studio_hosted
    client_allowed_settings: [name, tone]
  legacy:
    daily_ai_requests: 100
`)
	if err != nil {
		t.Fatal(err)
	}
	h, _ := c.Get("hosted")
	if h.BillingMode != ext.BillingStudioHosted || h.ClientManagesKeys() || !h.ClientMayEdit("tone") || h.ClientMayEdit("phone") {
		t.Fatalf("hosted plan parsed wrong: %+v", h)
	}
	l, _ := c.Get("legacy")
	if l.BillingMode != "" || l.ClientManagesKeys() || l.ClientMayEdit("name") {
		t.Fatalf("omitted mode must fail closed with no editable settings: %+v", l)
	}
	for name, doc := range map[string]string{
		"unknown mode":    "plans:\n  x:\n    billing_mode: free\n",
		"unknown setting": "plans:\n  x:\n    client_allowed_settings: [name, timezone]\n",
		"plan setting":    "plans:\n  x:\n    client_allowed_settings: [plan]\n",
	} {
		if _, err := loadPlansYAML(t, doc); err == nil || !strings.Contains(err.Error(), "plans.yaml") {
			t.Errorf("%s: want plans.yaml error, got %v", name, err)
		}
	}
}
