package engine

import (
	"strings"
	"testing"
)

const advisorsBase = `staff:
  - platform: whatsapp
    id: "573000000001"
owners:
  - platform: whatsapp
    id: "573000000009"
customers:
  - platform: whatsapp
    id: "573000000005"
`

func TestAdvisors_ConfigIsOffByDefaultAndStaffOnly(t *testing.T) {
	cfg, err := ParseRuntime([]byte(advisorsBase))
	if err != nil || cfg.Advisors.Enabled() {
		t.Fatalf("default: %+v %v", cfg.Advisors, err)
	}
	ok := advisorsBase + `advisors:
  strategy: by_tag
  list:
    - platform: whatsapp
      id: "573000000001"
      name: Ana
      tags: [vip, ventas]
      max_open: 3
`
	cfg, err = ParseRuntime([]byte(ok))
	if err != nil || !cfg.Advisors.Enabled() || cfg.Advisors.List[0].MaxOpen != 3 {
		t.Fatalf("valid advisors: %+v %v", cfg.Advisors, err)
	}
	entry := func(platform, id string) string {
		return advisorsBase + "advisors:\n  list:\n    - platform: " + platform + "\n      id: \"" + id + "\"\n"
	}
	for name, yaml := range map[string]string{
		"owner as advisor":          entry("whatsapp", "573000000009"),
		"customer as advisor":       entry("whatsapp", "573000000005"),
		"unknown contact":           entry("whatsapp", "573000000777"),
		"other platform":            entry("webrelay", "573000000001"),
		"missing id":                entry("whatsapp", ""),
		"bad strategy":              strings.Replace(ok, "by_tag", "random", 1),
		"negative max_open":         strings.Replace(ok, "max_open: 3", "max_open: -1", 1),
		"strategy without advisors": advisorsBase + "advisors:\n  strategy: round_robin\n",
		"duplicate":                 ok + "    - platform: whatsapp\n      id: \"573000000001\"\n",
		"unknown key":               strings.Replace(ok, "name: Ana", "name: Ana\n      role: boss", 1),
	} {
		if _, err := ParseRuntime([]byte(yaml)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestAdvisors_NoticeTemplateIsValidatedAsACloudAPITemplate(t *testing.T) {
	ok := advisorsBase + "advisors:\n  notice_template: aviso_asesor\n  notice_language: es\n  list:\n    - platform: whatsapp\n      id: \"573000000001\"\n"
	cfg, err := ParseRuntime([]byte(ok))
	if err != nil {
		t.Fatal(err)
	}
	if tpl := cfg.Advisors.noticeTemplate("conv-1"); tpl == nil || tpl.Name != "aviso_asesor" || tpl.Language != "es" || len(tpl.Parameters) != 1 || tpl.Parameters[0] != "conv-1" {
		t.Fatalf("notice template = %+v", tpl)
	}
	for name, yaml := range map[string]string{
		"bad name":                strings.Replace(ok, "aviso_asesor", "Aviso Asesor", 1),
		"language without a name": strings.Replace(ok, "  notice_template: aviso_asesor\n", "", 1),
	} {
		if _, err := ParseRuntime([]byte(yaml)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}
