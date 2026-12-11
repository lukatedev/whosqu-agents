package config

import (
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestClientSettingKeys_MatchBusinessJSONKeys(t *testing.T) {
	var want []string
	typ := reflect.TypeOf(Business{})
	for i := 0; i < typ.NumField(); i++ {
		want = append(want, strings.Split(typ.Field(i).Tag.Get("json"), ",")[0])
	}
	got := ClientSettingKeys()
	if !slices.Equal(got, want) {
		t.Fatalf("whitelist %v, want Business json keys %v", got, want)
	}
	got[0] = "mutated"
	if ClientSettingKeys()[0] == "mutated" {
		t.Fatal("ClientSettingKeys must return a copy")
	}
	for _, k := range []string{"timezone", "plan", "models", "tools", "approvers", "budget", ""} {
		if IsClientSettingKey(k) {
			t.Errorf("%q must never be client-editable", k)
		}
	}
	for _, k := range want {
		if !IsClientSettingKey(k) {
			t.Errorf("%q must be client-editable", k)
		}
	}
}
