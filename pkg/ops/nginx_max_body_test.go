package ops

import (
	"flag"
	"fmt"
	"strings"
	"testing"

	"lfr-tunnel/pkg/config"
)

// TestNginxMaxBody covers #2689's nginx half: client_max_body_size is rendered from a setting
// rather than hard-coded, and when nothing sets it the value is the gateway's own default, so the
// two layers agree out of the box.
func TestNginxMaxBody(t *testing.T) {
	render := func(maxBody int64) string {
		return buildNginxConfig(nginxRenderConfig{
			Role:         RoleCentral,
			LocalPort:    "8080",
			MaxBodyBytes: maxBody,
			Groups:       []nginxDomainGroup{{Domain: "lfr-demo.se", CertRoot: certRootLetsEncrypt}},
		})
	}
	directive := func(n int64) string { return fmt.Sprintf("client_max_body_size %d;", n) }

	if got := render(0); !strings.Contains(got, directive(config.DefaultMaxRequestBodyBytes)) {
		t.Errorf("unset: want %q (the gateway's default), got:\n%s", directive(config.DefaultMaxRequestBodyBytes), got)
	}
	if got := render(100 << 20); !strings.Contains(got, directive(100<<20)) || strings.Contains(got, "500M") {
		t.Errorf("set to 100 MiB: want %q and no hard-coded 500M, got:\n%s", directive(100<<20), got)
	}

	// The flag's default is the gateway's default, so reconcile-nginx without the flag renders the
	// limit the gateway enforces.
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	nf := registerNginxFlags(fs)
	if err := fs.Parse([]string{"-domains", "lfr-demo.se"}); err != nil {
		t.Fatal(err)
	}
	cfg, err := buildRenderConfigFromFlags(nf, "8080")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.maxBodyBytes() != config.DefaultMaxRequestBodyBytes {
		t.Errorf("flag default renders %d, want the gateway default %d", cfg.maxBodyBytes(), config.DefaultMaxRequestBodyBytes)
	}
	if err := fs.Parse([]string{"-domains", "lfr-demo.se", "-max-request-body-bytes", "1048576"}); err != nil {
		t.Fatal(err)
	}
	if cfg, err = buildRenderConfigFromFlags(nf, "8080"); err != nil || cfg.maxBodyBytes() != 1<<20 {
		t.Errorf("-max-request-body-bytes 1048576 renders %d (err %v), want 1048576", cfg.maxBodyBytes(), err)
	}
}
