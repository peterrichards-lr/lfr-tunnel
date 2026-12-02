package main

import (
	"testing"

	"lfr-tunnel/pkg/client"
	"lfr-tunnel/pkg/config"
)

// TestApplyClientIdentityMarksACustomDomain is #2637: the Inspector's is_custom_domain read false
// on every tunnel because nothing set it. Both cases are asserted, so neither a hardcoded true nor
// the original never-set false passes.
func TestApplyClientIdentityMarksACustomDomain(t *testing.T) {
	for _, tc := range []struct {
		name   string
		domain string
		want   bool
	}{
		{"custom domain via -domain", "dev.solaramoto.com", true},
		{"plain subdomain", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine := client.NewInterceptorEngine("127.0.0.1", nil)
			applyClientIdentity(engine, "e2e-boot", &config.ClientConfig{CustomDomain: tc.domain})
			if engine.IsCustomDomain != tc.want {
				t.Errorf("IsCustomDomain = %v with -domain %q, want %v -- the Inspector serves it as "+
					"access_control.is_custom_domain", engine.IsCustomDomain, tc.domain, tc.want)
			}
			if engine.ClientSubdomain != "e2e-boot" {
				t.Errorf("ClientSubdomain = %q, want %q", engine.ClientSubdomain, "e2e-boot")
			}
		})
	}
}
