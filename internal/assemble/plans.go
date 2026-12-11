package assemble

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"sort"

	"go.yaml.in/yaml/v3"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

// PlanCatalog is the default open-core ext.PlanCatalog. It loads plans from
// $WHOSQU_HOME/plans.yaml when present and falls back to generic safe starter
// tiers. Unknown plan names always return (zero, false) so tenants cannot
// silently bypass quotas.
type PlanCatalog struct {
	plans map[string]ext.PlanSpec
}

var _ ext.PlanCatalog = (*PlanCatalog)(nil)

type plansFile struct {
	Plans map[string]ext.PlanSpec `yaml:"plans"`
}

// DefaultPlans returns neutral generic plan tiers with bounded defaults.
func DefaultPlans() map[string]ext.PlanSpec {
	plans := map[string]ext.PlanSpec{
		"development": {
			Name:                "development",
			DailyAIRequests:     500,
			DailyToolCalls:      1000,
			DailyCostMicroUSD:   5_000_000, // $5/day
			GuestSharePercent:   25,
			OwnerReservePercent: 25,
			DBMaxMB:             128,
			MediaMaxMB:          256,
			MaxProfiles:         8,
		},
		"starter": {
			Name:                "starter",
			DailyAIRequests:     200,
			DailyToolCalls:      400,
			DailyCostMicroUSD:   2_000_000, // $2/day
			GuestSharePercent:   25,
			OwnerReservePercent: 25,
			DBMaxMB:             64,
			MediaMaxMB:          128,
			MaxProfiles:         4,
		},
		"business": {
			Name:                "business",
			DailyAIRequests:     1000,
			DailyToolCalls:      2000,
			DailyCostMicroUSD:   10_000_000, // $10/day
			GuestSharePercent:   20,
			OwnerReservePercent: 25,
			DBMaxMB:             256,
			MediaMaxMB:          512,
			MaxProfiles:         8,
		},
		"pro": {
			Name:                "pro",
			DailyAIRequests:     5000,
			DailyToolCalls:      10000,
			DailyCostMicroUSD:   50_000_000, // $50/day
			GuestSharePercent:   15,
			OwnerReservePercent: 25,
			DBMaxMB:             1024,
			MediaMaxMB:          2048,
			MaxProfiles:         16,
		},
	}
	// The open-core tiers let the client bring their own keys and edit every
	// whitelisted business setting; hosted editions override this in plans.yaml.
	for name, spec := range plans {
		spec.BillingMode = ext.BillingBYOK
		spec.ClientAllowedSettings = config.ClientSettingKeys()
		plans[name] = spec
	}
	return plans
}

// validatePlanSpec rejects an unknown non-empty billing mode and setting names
// outside the client whitelist. An empty mode is allowed and fails closed to
// studio_hosted for clients.
func validatePlanSpec(name string, spec ext.PlanSpec) error {
	if spec.BillingMode != "" && !spec.BillingMode.Valid() {
		return fmt.Errorf("assemble: plans.yaml plan %q: unknown billing_mode %q", name, spec.BillingMode)
	}
	for _, key := range spec.ClientAllowedSettings {
		if !config.IsClientSettingKey(key) {
			return fmt.Errorf("assemble: plans.yaml plan %q: unknown client_allowed_settings entry %q", name, key)
		}
	}
	return nil
}

// LoadPlanCatalog loads optional $WHOSQU_HOME/plans.yaml merged over DefaultPlans.
func LoadPlanCatalog(home config.Home) (*PlanCatalog, error) {
	plans := DefaultPlans()
	if home != "" {
		b, err := os.ReadFile(home.PlansFile())
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("assemble: read plans.yaml: %w", err)
		}
		if err == nil {
			var pf plansFile
			dec := yaml.NewDecoder(bytes.NewReader(b))
			dec.KnownFields(true)
			if err := dec.Decode(&pf); err != nil && !errors.Is(err, io.EOF) {
				return nil, fmt.Errorf("assemble: parse plans.yaml: %w", err)
			}
			for name, spec := range pf.Plans {
				if name == "" {
					return nil, errors.New("assemble: plans.yaml contains empty plan name")
				}
				if spec.Name == "" {
					spec.Name = name
				}
				if spec.OwnerReservePercent == 0 {
					spec.OwnerReservePercent = 25
				}
				if err := validatePlanSpec(name, spec); err != nil {
					return nil, err
				}
				plans[name] = spec
			}
		}
	}
	return &PlanCatalog{plans: plans}, nil
}

// NewPlanCatalog creates a catalog from explicit plan specs.
func NewPlanCatalog(specs ...ext.PlanSpec) *PlanCatalog {
	m := make(map[string]ext.PlanSpec, len(specs))
	for _, s := range specs {
		if s.Name != "" {
			m[s.Name] = s
		}
	}
	return &PlanCatalog{plans: m}
}

func (c *PlanCatalog) Get(name string) (ext.PlanSpec, bool) {
	if c == nil || name == "" {
		return ext.PlanSpec{}, false
	}
	s, ok := c.plans[name]
	return s, ok
}

func (c *PlanCatalog) All() []ext.PlanSpec {
	if c == nil {
		return nil
	}
	names := make([]string, 0, len(c.plans))
	for k := range c.plans {
		names = append(names, k)
	}
	sort.Strings(names)
	out := make([]ext.PlanSpec, 0, len(names))
	for _, n := range names {
		out = append(out, c.plans[n])
	}
	return slices.Clone(out)
}
