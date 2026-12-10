package config

import (
	"reflect"
	"testing"
)

// #2667: reserved_subdomains is read from the YAML. Absent must stay nil (the gateway then
// uses its built-in list); an explicit empty list must stay non-nil, because it means
// "reserve nothing", not "use the default".
func TestLoadServerConfigReadsReservedSubdomains(t *testing.T) {
	cases := []struct {
		name    string
		yaml    string
		want    []string
		wantNil bool
	}{
		{"absent: built-in list", "domains:\n  - example.com\n", nil, true},
		{"explicit empty: reserve nothing", "reserved_subdomains: []\n", []string{}, false},
		{"a list", "reserved_subdomains:\n  - tunnel\n  - memory\n", []string{"tunnel", "memory"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := LoadServerConfig(writeServerConfig(t, tc.yaml))
			if err != nil {
				t.Fatalf("LoadServerConfig: %v", err)
			}
			if got := cfg.ReservedSubdomains == nil; got != tc.wantNil {
				t.Fatalf("ReservedSubdomains nil = %v, want %v (%#v)", got, tc.wantNil, cfg.ReservedSubdomains)
			}
			if !tc.wantNil && !reflect.DeepEqual(cfg.ReservedSubdomains, tc.want) {
				t.Errorf("ReservedSubdomains = %#v, want %#v", cfg.ReservedSubdomains, tc.want)
			}
		})
	}
}
