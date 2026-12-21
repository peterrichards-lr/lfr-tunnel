package main

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"lfr-tunnel/pkg/config"
)

// #2671: `ldm share` hands its token over as LFT_CLIENT_TOKEN, with LFR_TUNNEL_TOKEN set to the
// same value. Its saved copy in the OS credential store outranks the file login writes, so the
// generic "put it there in place of this one" sent an SE hunting for a variable they never set.

const ldmTestToken = "lft_pat_ldm_saved_copy"

func TestUnauthorizedAdviceForATokenLDMPassedIn(t *testing.T) {
	srv := registrationServer(t, http.StatusUnauthorized, `{"status":"error","error":"unauthorized"}`, nil)
	// ldmVar is LFR_TUNNEL_TOKEN's value, set after the environment is isolated (which clears it).
	refuse := func(t *testing.T, ldmVar string) string {
		t.Helper()
		home := isolateClientTokenEnvironment(t)
		t.Setenv("LFT_CLIENT_TOKEN", ldmTestToken)
		t.Setenv("LFR_TUNNEL_TOKEN", ldmVar)
		cfg, err := config.LoadClientConfig(tokenlessConfigFile(t, home))
		if err != nil {
			t.Fatal(err)
		}
		cfg.ServerURL = srv.URL
		_, failure := attemptRegistration(context.Background(), cfg, nil, "sub", nil)
		if failure == nil {
			t.Fatal("expected a failure for HTTP 401")
		}
		return adviceText(failure)
	}

	t.Run("LDM's fingerprint: names LDM and its saved copy", func(t *testing.T) {
		got := refuse(t, ldmTestToken)
		for _, want := range []string{"ldm share", "liferay-docker-manager", "lfr-tunnel login"} {
			if !strings.Contains(got, want) {
				t.Errorf("advice for an LDM-passed token does not mention %q:\n%s", want, got)
			}
		}
		if strings.Contains(got, "put it there in place of this one") {
			t.Errorf("advice still sends the user to a variable LDM set, not them:\n%s", got)
		}
	})

	// CONTROL: the same LFT_CLIENT_TOKEN without LDM's second variable is the user's own, and keeps
	// the advice it always had. Without this, a check that fired on every env token would pass.
	t.Run("no fingerprint: the user's own variable", func(t *testing.T) {
		got := refuse(t, "")
		if strings.Contains(got, "liferay-docker-manager") {
			t.Errorf("a user-set LFT_CLIENT_TOKEN was blamed on LDM:\n%s", got)
		}
		if !strings.Contains(got, "put it there in place of this one") {
			t.Errorf("the advice for a user-set variable changed:\n%s", got)
		}
	})

	// A stale LFR_TUNNEL_TOKEN from an old setup that does not match is not LDM's hand-over.
	t.Run("mismatched LFR_TUNNEL_TOKEN is not LDM", func(t *testing.T) {
		if got := refuse(t, "lft_pat_something_else"); strings.Contains(got, "liferay-docker-manager") {
			t.Errorf("a mismatched LFR_TUNNEL_TOKEN was read as LDM's:\n%s", got)
		}
	})
}

func TestTokenExpiryWarningForATokenLDMPassedIn(t *testing.T) {
	isolateClientTokenEnvironment(t)
	t.Setenv("LFR_TUNNEL_TOKEN", ldmTestToken)
	cfg := &config.ClientConfig{AuthToken: ldmTestToken, TokenSource: config.TokenSourceClientTokenEnv}

	text := strings.Join(tokenExpiryWarning(cfg, expiringIn(3, 7), expiryNow), "\n")
	if !strings.Contains(text, "liferay-docker-manager") || !strings.Contains(text, "[Warning]") {
		t.Errorf("the expiry warning for an LDM-passed token does not say how to replace LDM's copy:\n%s", text)
	}
	if strings.Contains(text, "put it there in place of this one") {
		t.Errorf("the expiry warning still sends the user to a variable LDM set:\n%s", text)
	}
}
