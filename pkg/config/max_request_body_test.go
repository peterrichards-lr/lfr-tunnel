package config

import (
	"os"
	"path/filepath"
	"testing"
)

// TestMaxRequestBodyBytes covers #2689's setting: the default is the 500 MiB nginx was hard-coded
// to, a configured value is used as given, and zero or a negative number falls back to the default
// rather than removing the limit.
func TestMaxRequestBodyBytes(t *testing.T) {
	if DefaultMaxRequestBodyBytes != 500<<20 {
		t.Fatalf("default is %d, want 500 MiB -- the value nginx enforced before it was configurable", DefaultMaxRequestBodyBytes)
	}
	if got := DefaultServerConfig().EffectiveMaxRequestBodyBytes(); got != DefaultMaxRequestBodyBytes {
		t.Errorf("DefaultServerConfig: %d, want the default", got)
	}
	var nilCfg *ServerConfig
	if got := nilCfg.EffectiveMaxRequestBodyBytes(); got != DefaultMaxRequestBodyBytes {
		t.Errorf("nil config: %d, want the default", got)
	}

	for _, c := range []struct {
		name, yaml string
		want       int64
	}{
		{"set", "max_request_body_bytes: 104857600\n", 100 << 20},
		{"absent", "", DefaultMaxRequestBodyBytes},
		{"zero", "max_request_body_bytes: 0\n", DefaultMaxRequestBodyBytes},
		{"negative", "max_request_body_bytes: -1\n", DefaultMaxRequestBodyBytes},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "server-config.yaml")
			if err := os.WriteFile(p, []byte("domains: [\"example.com\"]\n"+c.yaml), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadServerConfig(p)
			if err != nil {
				t.Fatalf("LoadServerConfig: %v", err)
			}
			if got := cfg.EffectiveMaxRequestBodyBytes(); got != c.want {
				t.Errorf("got %d, want %d", got, c.want)
			}
		})
	}
}
