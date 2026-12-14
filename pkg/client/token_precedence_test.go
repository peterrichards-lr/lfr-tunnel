package client

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"lfr-tunnel/pkg/config"
)

// #2671: login reported success while LFT_CLIENT_TOKEN or config.yaml went on supplying the old
// token, and `ldm share` sent its own saved copy over both.

// isolateLoginTokenEnv clears every token source the environment could contribute, so the
// developer's own shell cannot decide a test.
func isolateLoginTokenEnv(t *testing.T) string {
	t.Helper()
	for _, k := range []string{"LFT_CLIENT_TOKEN", "LFT_TOKEN", "LFT_TOKEN_FILE", ldmTokenEnvVar} {
		t.Setenv(k, "")
	}
	return fakeHome(t)
}

func TestRunLogin_WarnsWhenAnEnvironmentVariableOutranksTheSavedToken(t *testing.T) {
	stubLoginBrowser(t)
	handoffBusy(t)
	stdinWith(t, portalPAT+"\n")
	isolateLoginTokenEnv(t)
	t.Setenv("LFT_CLIENT_TOKEN", claimedPAT) // the old token, still exported

	var err error
	out := captureLoginOutput(t, func() { err = RunLogin("https://tunnel.example.com") })
	if err != nil {
		t.Fatalf("RunLogin: %v", err)
	}
	for _, want := range []string{"will not use it", "LFT_CLIENT_TOKEN", "restart them"} {
		if !strings.Contains(out, want) {
			t.Errorf("login output does not say %q:\n%s", want, out)
		}
	}
}

// CONTROL for the test above: the same login with nothing outranking the file prints no warning.
// Without it, a warning printed unconditionally would pass.
func TestRunLogin_NoPrecedenceWarningWhenTheSavedTokenIsUsed(t *testing.T) {
	stubLoginBrowser(t)
	handoffBusy(t)
	stdinWith(t, portalPAT+"\n")
	isolateLoginTokenEnv(t)

	var err error
	out := captureLoginOutput(t, func() { err = RunLogin("https://tunnel.example.com") })
	if err != nil {
		t.Fatalf("RunLogin: %v", err)
	}
	if strings.Contains(out, "will not use it") || strings.Contains(out, "ldm share") {
		t.Errorf("a login whose token will be used printed a precedence warning:\n%s", out)
	}
}

func TestRunLogin_WarnsWhenConfigAuthTokenOutranksTheSavedToken(t *testing.T) {
	stubLoginBrowser(t)
	handoffBusy(t)
	stdinWith(t, portalPAT+"\n")
	home := isolateLoginTokenEnv(t)
	cfgPath := filepath.Join(home, ".lfr-tunnel", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte("auth_token: "+claimedPAT+"\n"), 0600); err != nil {
		t.Fatal(err)
	}

	var err error
	out := captureLoginOutput(t, func() { err = RunLogin("https://tunnel.example.com") })
	if err != nil {
		t.Fatalf("RunLogin: %v", err)
	}
	if !strings.Contains(out, "auth_token: in "+cfgPath) || !strings.Contains(out, "Delete that line") {
		t.Errorf("login output does not name auth_token: in %s and how to fix it:\n%s", cfgPath, out)
	}
}

func TestRunLogin_MentionsLDMsSavedCopyWhenLDMIsInstalled(t *testing.T) {
	stubLoginBrowser(t)
	handoffBusy(t)
	stdinWith(t, portalPAT+"\n")
	home := isolateLoginTokenEnv(t)
	if err := os.WriteFile(filepath.Join(home, ".ldmrc"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}

	var err error
	out := captureLoginOutput(t, func() { err = RunLogin("https://tunnel.example.com") })
	if err != nil {
		t.Fatalf("RunLogin: %v", err)
	}
	if !strings.Contains(out, "ldm share") || !strings.Contains(out, ldmKeyringService) {
		t.Errorf("login on a machine with LDM does not mention LDM's saved copy:\n%s", out)
	}
	if strings.Contains(out, "will not use it") {
		t.Errorf("nothing outranks the file here, yet login said it will not be used:\n%s", out)
	}
}

func TestLoginPrecedenceWarnings(t *testing.T) {
	const saved = portalPAT
	cases := []struct {
		name     string
		cfg      *config.ClientConfig
		want     []string
		wantNone bool
	}{
		{name: "the saved token is the one used", wantNone: true,
			cfg: &config.ClientConfig{AuthToken: saved, TokenSource: config.TokenSourceDefaultFile + " (/h/.lfr-tunnel/token)"}},
		// Values, not sources: a variable already holding the new token is not a problem.
		{name: "a variable holding the new token", wantNone: true,
			cfg: &config.ClientConfig{AuthToken: saved, TokenSource: config.TokenSourceClientTokenEnv}},
		{name: "LFT_TOKEN", want: []string{"LFT_TOKEN environment variable", "Remove LFT_TOKEN"},
			cfg: &config.ClientConfig{AuthToken: claimedPAT, TokenSource: "LFT_TOKEN environment variable"}},
		{name: "token_file", want: []string{"token_file (/secrets/tok)", "Put the new token there"},
			cfg: &config.ClientConfig{AuthToken: claimedPAT, TokenSource: "token_file (/secrets/tok)"}},
		{name: "config unreadable", wantNone: true, cfg: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := strings.Join(loginPrecedenceWarnings(saved, tc.cfg, false, "linux"), "\n")
			if tc.wantNone {
				if got != "" {
					t.Errorf("want no warning, got:\n%s", got)
				}
				return
			}
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Errorf("warning does not contain %q:\n%s", w, got)
				}
			}
		})
	}
}

func TestLDMCredentialStoreRemovalPerPlatform(t *testing.T) {
	for goos, want := range map[string]string{
		"windows": "cmdkey /delete:liferay-docker-manager",
		"darwin":  "security delete-generic-password -s liferay-docker-manager -a lfr_tunnel_token",
		"linux":   "secret-tool clear service liferay-docker-manager username lfr_tunnel_token",
	} {
		if got := ldmCredentialStoreRemoval(goos); got != want {
			t.Errorf("%s: %q, want %q", goos, got, want)
		}
		advice := strings.Join(ldmTokenAdviceFor("[Client]", goos), "\n")
		if !strings.Contains(advice, want) {
			t.Errorf("%s: the advice does not carry the removal command:\n%s", goos, advice)
		}
	}
}

func TestTokenPassedByLDM(t *testing.T) {
	t.Setenv(ldmTokenEnvVar, "tok")
	env := config.TokenSourceClientTokenEnv
	for _, tc := range []struct {
		name string
		cfg  *config.ClientConfig
		want bool
	}{
		{"matching pair", &config.ClientConfig{AuthToken: "tok", TokenSource: env}, true},
		{"different value", &config.ClientConfig{AuthToken: "other", TokenSource: env}, false},
		{"not from LFT_CLIENT_TOKEN", &config.ClientConfig{AuthToken: "tok", TokenSource: config.TokenSourceConfigFile}, false},
		{"nil", nil, false},
	} {
		if got := TokenPassedByLDM(tc.cfg); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A config a tunnel could not load is reported, not ignored.
func TestPrintLoginTokenPrecedenceReportsAnUnloadableConfig(t *testing.T) {
	home := isolateLoginTokenEnv(t)
	old := loadEffectiveClientConfig
	loadEffectiveClientConfig = func() (*config.ClientConfig, error) { return nil, errors.New("yaml: line 3: bad") }
	t.Cleanup(func() { loadEffectiveClientConfig = old })

	out := captureLoginOutput(t, func() { printLoginTokenPrecedence(portalPAT, home) })
	if !strings.Contains(out, "Could not check which token a tunnel will use: yaml: line 3: bad") {
		t.Errorf("an unloadable config was not reported:\n%s", out)
	}
}
