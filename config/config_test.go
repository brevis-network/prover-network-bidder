package config

import (
	"slices"
	"strings"
	"testing"

	"github.com/spf13/viper"
)

func ruleFromToml(t *testing.T, toml string) RuleConfig {
	t.Helper()
	v := viper.New()
	v.SetConfigType("toml")
	if err := v.ReadConfig(strings.NewReader(toml)); err != nil {
		t.Fatal(err)
	}
	var r RuleConfig
	if err := v.UnmarshalKey(KeyRule, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestAcceptedVersions(t *testing.T) {
	for _, c := range []struct {
		toml string
		want []uint32
	}{
		{"[rule]\nprove_min_duration=3600\n", []uint32{1}},
		{"[rule]\nversions=[]\n", []uint32{1}},
		{"[rule]\nversions=[1]\n", []uint32{1}},
		{"[rule]\nversions=[0, 1]\n", []uint32{0, 1}},
	} {
		r := ruleFromToml(t, c.toml)
		if got := r.AcceptedVersions(); !slices.Equal(got, c.want) {
			t.Errorf("%q: AcceptedVersions() = %v, want %v", c.toml, got, c.want)
		}
	}
}
