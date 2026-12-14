package client

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"lfr-tunnel/pkg/config"
)

// Where `ldm share` keeps the tunnel token, and how it hands it over (#2671).
//
// LDM resolves its own token before starting the client -- LFT_CLIENT_TOKEN in its environment,
// then a copy saved in the OS credential store, then ~/.lfr-tunnel/token, then ~/.ldmrc -- and
// passes the winner in as LFT_CLIENT_TOKEN. The saved copy outranks the file `lfr-tunnel login`
// writes, so a user who replaces a refused token the documented way goes on sending the old one,
// and the client reports it as read from an environment variable the user never set. That cost an
// SE a long support thread (liferay-docker-manager#2705, #2706). Until LDM changes, the client is
// the only thing that can say so.
const (
	ldmKeyringService = "liferay-docker-manager"
	ldmKeyringAccount = "lfr_tunnel_token"
	// ldmTokenEnvVar is set by LDM's native share path beside LFT_CLIENT_TOKEN, to the same value
	// (LDM #59, June 2026). This client never reads it, so the pair is LDM's fingerprint.
	ldmTokenEnvVar = "LFR_TUNNEL_TOKEN"
)

// TokenPassedByLDM reports whether the token cfg resolved was most likely handed over by
// `ldm share`. A heuristic: someone who exported both variables by hand matches too, and the
// advice it selects still holds for them, because it names the environment first.
func TokenPassedByLDM(cfg *config.ClientConfig) bool {
	if cfg == nil || cfg.TokenSource != config.TokenSourceClientTokenEnv || cfg.AuthToken == "" {
		return false
	}
	return os.Getenv(ldmTokenEnvVar) == cfg.AuthToken
}

// LDMTokenAdvice explains a token that LDM passed in -- refused, or about to expire: where LDM got
// it, and that its saved copy must go before a new token from `lfr-tunnel login` is used. prefix is
// the caller's tag, "[Client]" or "[Warning]".
func LDMTokenAdvice(prefix string) []string {
	return ldmTokenAdviceFor(prefix, runtime.GOOS)
}

func ldmTokenAdviceFor(prefix, goos string) []string {
	return []string{
		prefix + " LDM (`ldm share`) passed this token in as LFT_CLIENT_TOKEN; it was not set in your shell.",
		fmt.Sprintf("%s LDM uses, in order: LFT_CLIENT_TOKEN in its own environment, its saved copy in %s, then ~/.lfr-tunnel/token.",
			prefix, ldmCredentialStoreName(goos)),
		prefix + " To replace it, run `lfr-tunnel login`, then remove LDM's saved copy so LDM uses the new token:",
		"         👉 " + ldmCredentialStoreRemoval(goos),
		prefix + " If LFT_CLIENT_TOKEN is set in your environment, remove that too. Terminals and IDEs started before you change it keep the old value.\n",
	}
}

func ldmCredentialStoreName(goos string) string {
	switch goos {
	case goosWindows:
		return "Windows Credential Manager"
	case goosDarwin:
		return "the macOS Keychain"
	default:
		return "the Secret Service keyring"
	}
}

// ldmCredentialStoreRemoval is the command that deletes LDM's saved token. The names follow
// Python keyring's backends, which LDM uses: the Windows one stores a generic credential whose
// target is the service name; the other two key on service and account.
func ldmCredentialStoreRemoval(goos string) string {
	switch goos {
	case goosWindows:
		return "cmdkey /delete:" + ldmKeyringService
	case goosDarwin:
		return fmt.Sprintf("security delete-generic-password -s %s -a %s", ldmKeyringService, ldmKeyringAccount)
	default:
		return fmt.Sprintf("secret-tool clear service %s username %s", ldmKeyringService, ldmKeyringAccount)
	}
}

// ldmInstalled reports whether LDM has been used on this machine: it writes ~/.ldmrc. `login` is
// never started by LDM, so this is the only signal it has.
func ldmInstalled(home string) bool {
	_, err := os.Stat(filepath.Join(home, ".ldmrc"))
	return err == nil
}

// loadEffectiveClientConfig loads the config a tunnel started from this shell would use. login is
// dispatched before any flag is applied (checkBareArgs), so that is always the default one.
var loadEffectiveClientConfig = func() (*config.ClientConfig, error) { return config.LoadClientConfig("") }

// loginPrecedenceWarnings says what will stop the token login just saved from being used (#2671).
//
// It compares values, not sources: a token the tunnel would use is fine whatever supplied it, so a
// variable that already holds the new token is not reported, and a token_file: pointing at the very
// file login wrote is not either.
func loginPrecedenceWarnings(saved string, cfg *config.ClientConfig, ldm bool, goos string) []string {
	var out []string
	if cfg != nil && cfg.AuthToken != "" && cfg.AuthToken != saved {
		out = append(out, "⚠️  But a tunnel started now will not use it: "+outrankingSource(cfg.TokenSource)+
			" supplies a different token, and takes priority over ~/.lfr-tunnel/token.")
		out = append(out, "   "+outrankingFix(cfg.TokenSource))
	}
	if ldm {
		out = append(out,
			fmt.Sprintf("ℹ️  If you share with `ldm share`: LDM keeps its own copy of your token in %s and uses it before ~/.lfr-tunnel/token.",
				ldmCredentialStoreName(goos)),
			"   If a share still sends an old token, remove that copy: "+ldmCredentialStoreRemoval(goos))
	}
	return out
}

func outrankingSource(source string) string {
	if source == config.TokenSourceConfigFile {
		return "auth_token: in " + config.ResolveDefaultConfigPath()
	}
	return source
}

func outrankingFix(source string) string {
	switch {
	case strings.HasSuffix(source, "environment variable"):
		name := strings.TrimSuffix(source, " environment variable")
		return fmt.Sprintf("Remove %s (or put the new token in it). Terminals and IDEs started before you change it keep the old value, so restart them.", name)
	case source == config.TokenSourceConfigFile:
		return "Delete that line, or replace its value with the new token."
	default:
		return "Put the new token there, or remove that setting so ~/.lfr-tunnel/token is used."
	}
}

// printLoginTokenPrecedence prints loginPrecedenceWarnings for the token just saved. A config that
// cannot be loaded is reported rather than ignored: a tunnel would refuse it too.
func printLoginTokenPrecedence(saved, home string) {
	cfg, err := loadEffectiveClientConfig()
	if err != nil {
		fmt.Printf("⚠️  Could not check which token a tunnel will use: %v\n", err)
		cfg = nil
	}
	for _, line := range loginPrecedenceWarnings(saved, cfg, ldmInstalled(home), runtime.GOOS) {
		fmt.Println(line)
	}
}
