package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"lfr-tunnel/pkg/client"
	"lfr-tunnel/pkg/config"
	"lfr-tunnel/pkg/gui"
	"lfr-tunnel/pkg/mcp"
	"lfr-tunnel/pkg/osutil"
	"lfr-tunnel/pkg/regionvocab"

	"github.com/mattn/go-isatty"
)

type arrayFlags []string

func (i *arrayFlags) String() string {
	return strings.Join(*i, ", ")
}

func (i *arrayFlags) Set(value string) error {
	*i = append(*i, value)
	return nil
}

// Package-level command-line flags
var (
	configPath         = flag.String("config", "", "Path to client-config.yaml")
	guiFlag            = flag.Bool("gui", false, "Start client in system tray GUI mode")
	noAutoConnect      = flag.Bool("no-autoconnect", false, "GUI mode only: start the tray WITHOUT connecting. The tray connects on startup by default (#2076); use this when you want it purely as a control surface -- notably with Launch on Login, where the default brings a tunnel up as soon as you log in.")
	serverURL          = flag.String("pin", "", "PIN this client to one gateway (e.g. https://tunnel.liferay.com) -- no region selection, no failover.")
	serverURLLegacy    = flag.String("server", "", "DEPRECATED: use -pin. Same behaviour; the name did not say that it disables failover (#2061).")
	token              = flag.String("token", "", "Gateway auth token")
	subdomain          = flag.String("subdomain", "", "Requested subdomain prefix (e.g. alpha-se)")
	portsStr           = flag.String("ports", "", "Comma-separated ports to expose (e.g. 8080,3000)")
	basicAuth          = flag.String("basic-auth", "", "Require HTTP Basic Auth (format: 'username:password')")
	inspectorPort      = flag.Int("inspector-port", 4040, "Local port for the Inspector Web UI")
	addHeaders         arrayFlags
	rateLimit          = flag.Int("rate-limit", 0, "Max requests per second for your subdomains (0 = unlimited)")
	targetHost         = flag.String("target-host", "", "Target hostname or IP to route traffic to (e.g. my-project.local)")
	preserveHost       = flag.Bool("preserve-host", false, "Preserve incoming Host header instead of rewriting to target host, on every port. Unset, it is on for a detected Liferay port only; -preserve-host=false turns that off too")
	insecureSkipVerify = flag.Bool("insecure-skip-verify", false, "Allow insecure local SSL (Skip TLS Verification)")
	themePref          = flag.String("theme", "", "Local UI theme preference (light, dark, system, time)")
	background         = flag.Bool("background", false, "Run client in background")
	status             = flag.Bool("status", false, "Check status of the background tunnel")
	statusJSON         = flag.Bool("status-json", false, "Print JSON status of the background tunnel")
	stop               = flag.Bool("stop", false, "Stop the background tunnel")
	versionFlag        = flag.Bool("version", false, "Print client version")
	checkVersionFlag   = flag.Bool("check-version", false, "Check server API for version requirements and print as JSON")
	upgradeFlag        = flag.Bool("upgrade", false, "Self-upgrade client to the latest release")
	noTUI              = flag.Bool("no-tui", false, "Disable interactive terminal dashboard UI")
	logBodies          = flag.Bool("log-bodies", false, "Also record request/response bodies in the traffic log (may contain tokens and customer data)")
	logDirFlag         = flag.String("log-dir", "", "Directory for the persistent traffic and error logs (default ~/.lfr-tunnel/logs)")
	passcode           = flag.String("passcode", "", "Passcode to protect the public tunnel URLs")
	whitelistIP        = flag.String("whitelist-ip", "", "Comma-separated IP addresses allowed to access the tunnel")
	gatewayURL         = flag.String("bootstrap", "", "Gateway to fetch the region list from, WITHOUT pinning to it -- the client still picks the closest region and fails over (#1694).")
	gatewayURLLegacy   = flag.String("gateway", "", "DEPRECATED: use -bootstrap. Same behaviour; 'gateway' and 'server' read as synonyms while doing opposite things (#2061).")
	region             = flag.String("prefer-region", "", "Prefer this region (e.g. eu, us, apac). Falls back to the closest reachable one if it is unavailable, and returns to it when it comes back.")
	regionLegacy       = flag.String("region", "", "DEPRECATED: use -prefer-region. Same behaviour; the old name did not say it falls back, or that it returns (#2061).")
	refreshRegion      = flag.Bool("refresh-region", false, "Force re-probing region latencies and refresh the 24h region cache")
	domain             = flag.String("domain", "", "Custom domain name (e.g. custom-client-site.com)")
	latency            = flag.Duration("latency", 0, "Simulated network roundtrip latency (e.g. 200ms, 1s)")
	bandwidth          = flag.String("bandwidth", "", "Simulated bandwidth throttling limit (e.g. 512kbps, 2mbps)")
)

func init() {
	flag.Var(&addHeaders, "add-header", "Inject HTTP header (e.g. 'X-Bypass-CORS: true')")

	oldUsage := flag.Usage
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: lfr-tunnel [options] [command]\n\n")
		fmt.Fprintf(os.Stderr, "Subcommands:\n")
		fmt.Fprintf(os.Stderr, "  install-service        Install background CLI autostart service (LaunchAgent/systemd/Windows startup)\n")
		fmt.Fprintf(os.Stderr, "  uninstall-service      Uninstall background CLI autostart service\n")
		fmt.Fprintf(os.Stderr, "  install-gui-service    Install background GUI tray autostart service\n")
		fmt.Fprintf(os.Stderr, "  uninstall-gui-service  Uninstall background GUI tray autostart service\n")
		fmt.Fprintf(os.Stderr, "  login                  Authenticate via browser handoff / OIDC\n")
		fmt.Fprintf(os.Stderr, "  mcp                    Run the Model Context Protocol server on stdio\n")
		fmt.Fprintf(os.Stderr, "  check-subdomain        Check whether a subdomain is free on each of the gateway's domains\n")
		fmt.Fprintf(os.Stderr, "  doctor                 Check the token, install path and Liferay setup (read-only)\n\n")
		fmt.Fprintf(os.Stderr, "Flags:\n")
		oldUsage()
	}
}

// knownSubcommands is every bare word the client accepts as its first argument, and the
// allowlist checkBareArgs refuses against. It must stay equal to the set executeSubcommands
// dispatches on and to the set the usage text advertises -- TestBareArgs_AllowlistMatchesDispatchAndUsage
// asserts all three, because the drift is not theoretical: `uninstall-service` was advertised in
// the usage text with no dispatch branch behind it, so typing the documented command opened a
// tunnel (#1945).
var knownSubcommands = []string{
	"install-service",
	"uninstall-service",
	"install-gui-service",
	"uninstall-gui-service",
	"login",
	"mcp",
	"check-subdomain",
	"doctor",
}

// checkBareArgs refuses an argument that is neither a flag nor a dispatched subcommand.
//
// Go's flag package stops parsing at the first non-flag argument and leaves the rest in
// flag.Args(); nothing here read that, so a bare word was silently discarded. A user meaning
// `-upgrade` typed `upgrade`, got a normal tunnel with an auto-assigned subdomain, and then a
// 403 about subdomain reservation -- a confident, wrong, unrelated error for a missing hyphen
// (#1945).
//
// osArgs is the raw command line and rest is flag.Args(). Both are needed: executeSubcommands
// dispatches on osArgs[1] specifically, so a known subcommand anywhere else is NOT run today
// and must not be waved through -- `lfr-tunnel -config foo.yaml login` starts a tunnel instead
// of logging in, which is the same defect wearing a valid word.
func checkBareArgs(osArgs []string, rest []string) error {
	if len(rest) == 0 {
		return nil
	}
	word := rest[0]

	if isKnownSubcommand(word) {
		// The dispatched form: the subcommand is the very first argument.
		if len(osArgs) > 1 && osArgs[1] == word {
			return nil
		}
		return fmt.Errorf("the %q subcommand must be the first argument -- run `lfr-tunnel %s`; "+
			"flags given before a subcommand are not applied to it", word, word)
	}

	// Exact match against a registered flag only. Nothing fuzzy, so this cannot invent a
	// suggestion for a word that merely looks like a flag -- `flag.Lookup` either knows the
	// name or it does not.
	if flag.Lookup(word) != nil {
		return fmt.Errorf("unknown argument %q. Did you mean -%s?", word, word)
	}

	return fmt.Errorf("unknown argument %q -- run `lfr-tunnel -h` for the available flags and subcommands", word)
}

func isKnownSubcommand(word string) bool {
	for _, s := range knownSubcommands {
		if s == word {
			return true
		}
	}
	return false
}

// minVersionPreflight decides what a client below the gateway's advertised minimum version
// does about it, BEFORE it tries to register (#1988). It returns at most one of a warning to
// print or a message to die with; both empty means there is nothing to say.
//
// Two gateways, two behaviours, and the difference is deliberate.
//
// A gateway that enforces the floor itself also runs a per-user grace window, and that window
// is only reachable if the client does not kill itself first. So defer to it: register, and
// let the gateway say whether this client is inside its window or out of it. The refusal, when
// it comes, arrives with a deadline and a remedy attached.
//
// A gateway that does NOT enforce it still depends entirely on this check, so the hard stop
// stays -- with the message it always should have had. "Your client is too old" named neither
// the version the user is on nor the command that fixes it, which turned every hit into a
// support request for the one person #1948 exists to protect.
//
// A pure function rather than an if-block inside main() so both branches can be tested: the
// decision is the whole point, and main() is not reachable from a test.
func minVersionPreflight(currentVersion string, info *client.ServerVersionInfo) (warning, fatal string) {
	if info == nil || info.MinVersion == "" {
		return "", ""
	}
	if client.CompareVersions(currentVersion, info.MinVersion) >= 0 {
		return "", ""
	}
	if info.MinVersionServerEnforced {
		return fmt.Sprintf(
			"This client (%s) is older than the minimum this gateway accepts (%s). Run 'lfr-tunnel -upgrade' to update -- the gateway allows a limited period before it stops accepting new tunnels.",
			currentVersion, info.MinVersion), ""
	}
	return "", fmt.Sprintf(
		"Your Liferay Tunnel client (%s) is older than the minimum version this gateway accepts (%s).\n\n  Run 'lfr-tunnel -upgrade' to update, then try again.",
		currentVersion, info.MinVersion)
}

// resolveDeprecatedFlag folds an old flag spelling into its replacement.
//
// The routing flags were named after what they TAKE rather than what they DO, and it cost real
// time: -server and -gateway are synonyms in ordinary use while differing on whether failover
// exists at all, and -region under-promised so badly that the owner asked for a "preferred node"
// flag that already existed (#2061). Each old name is kept working -- breaking someone's script
// to fix our vocabulary would be a poor trade -- but says once that it has moved.
//
// Refuses rather than guesses when both are given with different values: picking one silently is
// how -server came to pin a US user to a European gateway for the life of a tunnel (#1691).
// Returns an error rather than exiting, so the both-given case is testable. Exiting inside a
// helper is how a rule ends up asserted only by reading it.
func resolveDeprecatedFlag(newName string, newVal *string, oldName string, oldVal *string) error {
	if *oldVal == "" {
		return nil
	}
	if *newVal != "" && *newVal != *oldVal {
		return fmt.Errorf("-%s and -%s are the same setting and you gave both, with different "+
			"values (%q and %q). -%s is the deprecated spelling; drop it",
			newName, oldName, *newVal, *oldVal, oldName)
	}
	*newVal = *oldVal
	slog.Warn(fmt.Sprintf("-%s is deprecated and will be removed; use -%s instead. "+
		"Same behaviour, a name that says what it does.", oldName, newName))
	return nil
}

func main() {
	flag.Parse()

	// Old spellings still work, and say so once (#2061). Merged here rather than at each use
	// site so the rest of main sees one variable per concept.
	for _, err := range []error{
		resolveDeprecatedFlag("pin", serverURL, "server", serverURLLegacy),
		resolveDeprecatedFlag("bootstrap", gatewayURL, "gateway", gatewayURLLegacy),
		resolveDeprecatedFlag("prefer-region", region, "region", regionLegacy),
	} {
		if err != nil {
			log.Fatalf("[Error] %v", err)
		}
	}

	// Before anything else: a typo must not open a tunnel the user never asked for (#1945).
	if err := checkBareArgs(os.Args, flag.Args()); err != nil {
		log.Fatalf("[Error] %v", err)
	}

	// The previous binary an upgrade left beside this one, which Windows would not let it delete
	// while it was still running (#2505).
	client.RemoveUpgradeBackup()

	// 1. Load config from file and environment variables
	cfg, err := config.LoadClientConfig(*configPath)
	if err != nil {
		log.Fatalf("[Client] Failed to load configuration: %v", err)
	}

	// 2. Override with CLI flags
	overrideConfigWithFlags(cfg)

	// Latency reporting is opt-out (#1151). Read here rather than at the probe, because the
	// probe runs from several call sites and none of them should have to remember it.
	latencyReportDisabledByConfig = cfg.DisableLatencyReport

	// Determine if subdomain flag was explicitly passed
	subdomainFlagPassed := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == keySubdomain {
			subdomainFlagPassed = true
		}
	})

	// Resolve subdomain prefix early (so background, stop, status checks know the subdomain name)
	sub := cfg.Subdomain
	if sub == "" {
		// The machine's name, as the first choice; see implicit_subdomain.go for what happens
		// when the gateway refuses it as unreserved (#2616).
		sub = hostnameSubdomain(os.Hostname())
	}
	sub = strings.ToLower(strings.TrimSpace(sub))
	if cfg.Subdomain == "" {
		implicitSubdomain = sub
	}

	// Execute utility subcommands early (e.g., -version, install-gui-service) before network region resolution
	if executeSubcommands(cfg, sub, subdomainFlagPassed) {
		return
	}

	// -gateway bootstraps without pinning (#1694). -server does both jobs at once, and anyone
	// who needed the first got the second whether they wanted it or not: a client with no
	// compiled-in default (#1692) had to name a gateway to start at all, and silently lost
	// region election and failover by doing so.
	//
	// Contradictory intents rather than a precedence rule: quietly honouring one of the two is
	// how the original confusion started, so passing both is refused.
	//
	// LFT_CLIENT_BOOTSTRAP is the same choice for a container, which is configured through its
	// environment (#2586); see resolveBootstrap.
	bootURL, _, bootErr := resolveBootstrap(*gatewayURL, *serverURL, os.Getenv)
	if bootErr != nil {
		log.Fatalf("[Error] %v.", bootErr)
	}
	if bootURL != "" {
		cfg.ServerURL = bootURL
	}

	isExplicitServer := *serverURL != "" || os.Getenv("LFT_CLIENT_SERVER") != "" || os.Getenv("LFT_SERVER_URL") != "" || os.Getenv("LFT_SERVER") != ""
	facts.pinnedBy = pinnedBy(*serverURL)

	// Recorded BEFORE resolveServerURL so the pinned case is reported at all (#1922): a pinned
	// client returns early from the election and reaches none of the sites that set a source,
	// which is precisely why it was invisible. Any election that does run overwrites this.
	if isExplicitServer {
		client.RecordRegionSource(regionvocab.SourceExplicitServer)
	} else {
		// No election and not pinned means the client learned no region list -- a
		// gateway-side problem rather than anything the user chose.
		client.RecordRegionSource(regionvocab.SourceGiven)
	}
	// Captured before resolution, which overwrites cfg.Region whenever the named region is
	// unavailable and a probe has to stand in for it (#1690). Without it there is no later way
	// to tell "the user asked for us-east" from "a probe chose us-east", which is the difference
	// between honouring a request and overriding one when the roster changes (#1937).
	requestedRegion := strings.ToLower(strings.TrimSpace(cfg.Region))

	// Background, not a session context: this runs before the signal handler is installed, as
	// the startup registration does (#2714).
	resolveServerURL(context.Background(), cfg, isExplicitServer)

	// A build that bakes in no DefaultServerURL (#1188) reaches here with nothing to
	// connect to. Say so now, in terms the user can act on -- otherwise the first symptom
	// is a request to the empty string failing somewhere inside registration.
	if cfg.ServerURL == "" {
		// The three ways are NOT equivalent and used to be listed as though they were
		// (#1691): -server and the environment variables pin the client, disabling region
		// selection and failover, while the config file does not. Someone reading this
		// message is choosing between them for the first time, so it has to say which is
		// which -- a US user followed the old wording, named the control plane, and stayed
		// on it from the US for the life of the tunnel.
		log.Fatalf("[Error] No tunnel server configured.\n\n" +
			"  Recommended: -bootstrap https://your-gateway.example.com\n" +
			"  The client fetches the gateway list from there, picks the closest, and fails over.\n\n" +
			"  In a container, the same thing as an environment variable: LFT_CLIENT_BOOTSTRAP=<url>\n\n" +
			"  To persist it, add the same thing to your client config file --\n" +
			"      server_url: \"https://your-gateway.example.com\"\n\n" +
			"  Alternatively: -pin <url> (or LFT_SERVER_URL) FIXES this client to that one\n" +
			"  gateway -- no region selection, no failover.")
	}

	if *guiFlag {
		if relaunchTrayDetached(os.Args[1:], os.Getenv) {
			return
		}
		gui.StartGUI(cfg, !*noAutoConnect)
		return
	}

	// One process per tunnel name on a machine (#2650). A second copy would take over the first
	// one's lease and, on Windows, run without logs. Checked after the tray has branched off (it
	// runs no tunnel of its own) and before anything is opened or registered, so the refusal costs
	// the running tunnel nothing.
	if running := client.RunningTunnel(sub); running != nil {
		log.Fatalf("[Client] lfr-tunnel is already running the tunnel '%s' on this machine (PID %d, Inspector %s). "+
			"Starting a second copy would take its registration over. Stop the running one first: press Ctrl+C in its window, "+
			"or, if it runs in the background, run: lfr-tunnel -stop -subdomain %s\n",
			sub, running.PID, running.InspectorURL, sub)
	}

	// 3. Synchronous Server Compatibility and Maintenance Check
	var latestVersion string
	info, err := client.CheckServerCompatibility(cfg.ServerURL)
	if err == nil && info != nil {
		if info.MaintenanceMode == "true" {
			slog.Info("[Client] The Gateway server is currently undergoing maintenance.")
			for _, line := range statusPageAdvice() {
				slog.Info(line)
			}
			os.Exit(1)
		}
		if config.Version != "dev" {
			if warning, fatal := minVersionPreflight(config.Version, info); fatal != "" {
				log.Fatalf("[Error] %s", fatal)
			} else if warning != "" {
				slog.Warn(fmt.Sprintf("[Client] %s", warning))
			}
			if client.CompareVersions(config.Version, info.LatestVersion) < 0 {
				slog.Info(fmt.Sprintf("[Warning] A new version of Liferay Tunnel (%s) is available. You are running %s. Run 'lfr-tunnel -upgrade' to update.", info.LatestVersion, config.Version))
			}
			latestVersion = info.LatestVersion
		}
	}

	// Opt-in automatic upgrade (#2000). Here and nowhere later: this is before any tunnel
	// exists, which is the only point at which replacing this binary harms nobody. Default
	// off -- a binary on somebody's machine should not change without them asking -- and a
	// failure is reported rather than fatal, because an upgrade that could not be verified
	// must not happen but also must not stop the client that already works.
	//
	// Below the gateway's minimum version the client also offers the upgrade at a terminal, and
	// restarts after either kind so this session is the new version (#2523; floor_upgrade.go).
	interactive := !*background && isatty.IsTerminal(os.Stdin.Fd()) && isatty.IsTerminal(os.Stdout.Fd())
	floorAction := floorUpgradeDecision(config.Version, info, cfg.AutoUpgrade, interactive)
	if floorAction == floorAsk && askToUpgrade(os.Stdout, os.Stdin, config.Version, info.MinVersion, floorPromptTimeout) {
		upgradeAndRestart(config.Version, cfg.ServerURL)
	}
	if upgraded, err := client.AutoUpgradeAtStart(cfg.AutoUpgrade, config.Version, cfg.ServerURL, info); err != nil {
		slog.Warn(fmt.Sprintf("[Client] Automatic upgrade failed, continuing on the current version: %v", err))
	} else if upgraded {
		slog.Info("[Client] Automatic upgrade completed.")
		if floorAction == floorRestartAfterAuto {
			restartIntoUpgrade()
		}
	}

	// 3. Resolve port mappings
	portMappings, err := resolvePortsAndMappings(cfg)
	if err != nil {
		log.Fatalf("[Error] %v", err)
	}

	logStartupConfiguration(cfg, portMappings)

	// Copy original ports for status monitoring before we modify portMappings to point to Interceptor ports
	var originalPorts []int
	for _, pm := range portMappings {
		originalPorts = append(originalPorts, pm.LocalPort)
	}

	// Start Interceptor Engine
	engine := newClientEngine(cfg, portMappings)
	// Computed here, while flag.Visit can still tell a flag that was GIVEN from one sitting at
	// its default, and handed to the engine so the Settings panel can render the fields that
	// are spoken for as read-only rather than as editable boxes that never take (#2088).
	engine.LaunchOverrides = launchOverrides()

	// Recorded once, reported on every registration including a failover (#2148). Names only:
	// launchFlagNames walks flag.Visit and takes f.Name, never f.Value -- -passcode and -token
	// are flags, and their values must not leave the machine.
	client.RecordLaunchContext(launchFlagNames(), engine.LaunchOverrides)
	if described := describeLaunchOverrides(engine.LaunchOverrides); described != "" {
		slog.Info("[Client] Settings fixed at launch and not editable from the Settings panel: " + described)
	}
	engine.MaintenancePath = cfg.MaintenancePath
	engine.Token = cfg.AuthToken
	engine.ServerURL = cfg.ServerURL
	engine.SelectedRegion = cfg.Region
	engine.SetCentralURL(centralControlPlaneURL(cfg))
	engine.SetLatestVersion(latestVersion)
	// How long this gateway wants clients to keep trying to reattach to it before falling back
	// to region failover (#1946). Advertised so a wrong number is fixable from the server side;
	// zero, or an unreachable gateway here, leaves the client on its own default.
	// Everything this gateway advertises about how clients should behave, bounded before it
	// is applied (#1948). One resolution point, so a new advertised setting is a field and a
	// bounds-table row rather than another place that has to remember to clamp.
	if info != nil {
		settings := client.ResolveSettings(info.ClientSettings, info.ClientReconnectSeconds)
		engine.SetReconnectWindow(settings.ReconnectWindow)
		engine.SetHeartbeatInterval(settings.HeartbeatInterval)
		// Said out loud rather than corrected in silence: a gateway config with a typo in it
		// is something somebody needs to find out about, and the client is the only place
		// the effect is visible.
		for _, adjustment := range settings.Adjustments {
			slog.Warn(fmt.Sprintf("[Client] Ignoring an out-of-range gateway setting -- %s", adjustment))
		}
	}
	// User-configured lifecycle hooks. Handed to the engine because both ends of the
	// contract live there: the shutdown-warning path fires warning_received, and the
	// session loop below fires the other four (#1708).
	engine.SetHooks(cfg.Hooks)

	// Where those logs live, resolved with the same precedence as every other client
	// setting: flag, then environment, then the config file (#1223). Set before anything
	// opens a log, and process-wide because the Inspector's log viewer reads through the
	// same resolution -- otherwise it would keep looking in the default directory.
	client.SetLogDir(firstNonEmpty(*logDirFlag, os.Getenv("LFT_LOG_DIR"), cfg.LogDir))

	// Persistent traffic and diagnostic logs, for both foreground and background runs.
	// A failure to open them must not stop the tunnel starting, so it is reported and
	// the engine simply carries a nil logger, which discards.
	if logDir, lerr := client.LogDir(); lerr != nil {
		slog.Info(fmt.Sprintf("[Warning] Could not resolve the log directory, continuing without persistent logs: %v", lerr))
	} else if sessionLog, lerr := client.NewSessionLogger(logDir, sub, *logBodies); lerr != nil {
		slog.Info(fmt.Sprintf("[Warning] Could not open the client logs, continuing without them: %v", lerr))
	} else {
		engine.SetSessionLogger(sessionLog)
		defer sessionLog.Close() //nolint:errcheck
		sessionLog.Event("info", "session_start", map[string]any{
			"version":      config.Version,
			"subdomain":    sub,
			logFieldRegion: cfg.Region,
			"server_url":   cfg.ServerURL,
			"log_bodies":   *logBodies,
		})
	}
	engine.Passcode = cfg.Passcode
	engine.WhitelistIPs = cfg.WhitelistIPs
	applyPreserveHost(engine, cfg)
	startLiferayWatch(context.Background(), engine, cfg)
	applyClientIdentity(engine, sub, cfg)
	engine.InsecureSkipVerify = cfg.InsecureSkipVerify
	// Deliberately NOT a default here any more. It used to be the literal "or", which the
	// Inspector then displayed as the tunnel's access mode and posted back on save -- silently
	// rewriting a reservation set to "and" and widening access for anyone who only meant to
	// change the passcode (#2130). What it actually is arrives on the registration response;
	// until then the panel has nothing to claim.
	engine.Latency = cfg.Latency
	if cfg.Bandwidth != "" {
		bwLimit, err := client.ParseBandwidth(cfg.Bandwidth)
		if err != nil {
			log.Fatalf("[Error] Invalid bandwidth value '%s': %v", cfg.Bandwidth, err)
		}
		engine.BandwidthLimit = bwLimit
	}
	actualInspectorPort, err := client.StartInspector(*inspectorPort, engine)
	if err != nil {
		log.Fatalf("[Error] Failed to start Inspector dashboard: %v", err)
	}
	*inspectorPort = actualInspectorPort
	// The bound port is not necessarily the requested one -- StartInspector walks
	// upwards when the port is taken -- so record what it actually got, for the TUI
	// to display.
	engine.SetInspectorPort(actualInspectorPort)

	if cfg.CustomDomain != "" {
		slog.Info("[Client] Custom domain: " + cfg.CustomDomain)
	} else {
		slog.Info("[Client] Subdomain prefix: " + sub)
	}
	slog.Info("[Client] Exposing ports:")
	for _, pm := range portMappings {
		suffixStr := " (Primary)"
		if pm.NameSuffix != "" {
			suffixStr = fmt.Sprintf(" (Suffix: -%s)", pm.NameSuffix)
		}
		slog.Info(fmt.Sprintf("  - Local port %d%s", pm.LocalPort, suffixStr))
	}

	// 5. Registration Handshake
	if cfg.CustomDomain != "" {
		fmt.Printf("[Client] Registering tunnel (%s) at %s...\n", cfg.CustomDomain, cfg.ServerURL)
	} else {
		fmt.Printf("[Client] Registering tunnel (%s) at %s...\n", sub, cfg.ServerURL)
	}
	if cfg.RateLimit > 0 {
		fmt.Printf("[Client] Requested Subdomain Rate Limit: %d req/s\n", cfg.RateLimit)
	}
	// What was ASKED for, not what is enforced: the reservation's stored mode decides which of
	// these the gateway applies, and is reported after registration below (#2698).
	if cfg.Passcode != "" {
		fmt.Printf("[Client] Requested passcode protection\n")
	}
	if cfg.WhitelistIPs != "" {
		fmt.Printf("[Client] Requested IP whitelist (%s)\n", cfg.WhitelistIPs)
	}

	// Two lifetimes, deliberately separate (#2721). ctx ends the moment a stop is requested, so no
	// election, registration, failback or move starts -- or is applied -- after it. tunnelCtx is
	// the live tunnel's, and ends only once the gateway has been told the session is over:
	// "notify the gateway before closing the tunnel", as the shutdown below has always done.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tunnelCtx, cancelTunnel := context.WithCancel(context.Background())
	defer cancelTunnel()

	regResp, registeredSub := performRegistrationHandshake(cfg, portMappings, sub, engine.AddedHeaders)
	// The name actually registered: the user's reserved one when the machine's name was refused
	// (#2616). Everything after this -- the state file, failover, failback -- uses it.
	sub = registeredSub

	// The FIRST registration, not only the reconnects applySession covers. Without this the
	// Inspector would show the real access control from the second gateway onwards and a
	// hardcoded default on the one someone actually opens it on (#2130).
	applyGatewayAccessControl(engine, regResp)
	if line, ok := gatewayAccessControlLine(regResp); ok {
		fmt.Printf("[Client] Access control: %s\n", line)
	}

	// A gateway named with -server is used and nothing else -- the failover path is gated on
	// !isExplicitServer. That is the right contract, but it was never disclosed: a pinned
	// client simply dropped when its gateway hit a scheduled stop and stayed down for the
	// whole window. Say so now, while the user can still choose differently (#1275).
	if notice := client.PinnedShutdownNotice(regResp, isExplicitServer); notice != "" {
		slog.Warn(fmt.Sprintf("[Client] %s", notice))
	}

	// The cost that applies even when nothing is scheduled to stop (#1691): a pinned client
	// never elects a region, so someone who names the control plane stays on it however close
	// an edge is. Said once at registration, while the tunnel is being set up and the user can
	// still choose differently.
	if notice := client.PinnedRoutingNotice(isExplicitServer, len(cfg.Regions)); notice != "" {
		slog.Warn(fmt.Sprintf("[Client] %s", notice))
	}

	// The policy this account has to re-accept, and how long is left (#1707). Printed here
	// rather than left to the portal because a CLI-only user never opens the portal, and
	// the enforcement it warns about -- new tunnels refused at the deadline -- is what
	// stops the client working. Silent unless the warning window has started.
	if notice := client.PolicyConsentNotice(regResp); notice != "" {
		slog.Warn(fmt.Sprintf("[Client] %s", notice))
	}

	// How long this client has before the gateway's minimum version stops accepting it
	// (#1988). Printed here for the same reason the consent notice is, and separately from it
	// because the remedy is different: consent is accepted in the portal, a version is fixed
	// with `lfr-tunnel -upgrade`. Silent unless the warning window has started.
	// One line at info level during grace, a warning once the window has opened (#2523).
	if notice := client.MinVersionNotice(regResp); notice != "" {
		if regResp.MinVersion.Phase == client.ConsentPhaseGrace {
			slog.Info(fmt.Sprintf("[Client] %s", notice))
		} else {
			slog.Warn(fmt.Sprintf("[Client] %s", notice))
		}
	}
	engine.NoteMinVersion(regResp.MinVersion)

	if regResp.LanguagePreference != "" {
		engine.LanguagePreference = regResp.LanguagePreference
	}
	if cfg.Theme != "" {
		engine.ThemePreference = cfg.Theme
	} else if regResp.ThemePreference != "" {
		engine.ThemePreference = regResp.ThemePreference
	}

	// Keep an un-mutated copy of portMappings for server registration
	regPortMappings := make([]client.PortMapping, len(portMappings))
	copy(regPortMappings, portMappings)

	// Modify portMappings to point to dynamic Interceptor ports
	portMap := make(map[int]int)
	for i, pm := range portMappings {
		targetPort := pm.LocalPort
		interceptPort, err := engine.InterceptPort(targetPort)
		if err != nil {
			log.Fatalf("[Error] Failed to start interceptor for port %d: %v", targetPort, err)
		}
		portMappings[i].LocalPort = interceptPort
		portMap[targetPort] = interceptPort
	}

	rewriteRemotes(regResp, portMap)

	subHost := sub
	if cfg.CustomDomain != "" {
		subHost = ""
	} else if regResp.SubdomainPrefix != "" {
		subHost = regResp.SubdomainPrefix
	}

	publicURLs := printAndCollectPublicURLs(cfg, regResp, portMappings, subHost)
	engine.PublicURLs = publicURLs

	// subHost is "" for a custom domain because it builds URLs, where the domain stands alone.
	// The state file needs a name `-status-json -subdomain` can find, so it has its own (#2595).
	stateName := tunnelStateName(sub, cfg.CustomDomain, regResp.SubdomainPrefix)

	// Write dynamic client state to file
	state := &client.ClientState{
		PID:           os.Getpid(),
		InspectorPort: *inspectorPort,
		InspectorURL:  fmt.Sprintf("http://127.0.0.1:%d", *inspectorPort),
		Subdomain:     stateName,
		PublicURLs:    publicURLs,
		Ports:         originalPorts,
		StartTime:     time.Now().Format(time.RFC3339),
		Region:        cfg.Region,
		ServerURL:     cfg.ServerURL,
	}
	if err := client.WriteState(stateName, state); err != nil {
		slog.Info(fmt.Sprintf("[Warning] Failed to write state file: %v\n", err))
	}

	// 6. Run Client and wait for signals
	//
	// The one record of which session to sign off, shared with the session loop (#2721).
	session := newCurrentSession(cfg.ServerURL, regResp.SessionToken, cancel)
	// Closed once the shutdown has finished signing off. The session loop now stops at the
	// signal rather than after the deregister, so main must wait for this before it exits.
	shutdownDone := make(chan struct{})
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	// Windows cannot deliver a Ctrl+C to a detached process, so -stop asks through a file (#2609).
	if lifecycleGOOS == goosWindowsName {
		if path, err := client.TunnelStopRequestPath(stateName); err == nil {
			// tunnelCtx, so a second stop request can still force the quit during the sign-off.
			startStopRequestWatcher(tunnelCtx, path, sigs)
		}
	}
	go func() {
		<-sigs
		slog.Info("[Client] Shutdown signal received, notifying gateway before closing tunnel... (press Ctrl+C again to force quit immediately)")

		// Stop the session loop FIRST, then take the session to sign off, both under the lock
		// applySession commits through. A failover that finishes now is refused and signs its
		// own session off, rather than being committed behind the deregister's back (#2721).
		serverURL, token, _ := session.beginStop()
		// Then end any hook still running, and whatever it started (#2727). A session-loop hook
		// is ended by the stop above, but warning_received has no stop context, and on Unix a
		// hook is in a process group of its own that Ctrl+C at the terminal does not reach.
		if n := client.EndRunningHooks(); n > 0 {
			slog.Info(fmt.Sprintf("[Client Hook] Ended %d running hook(s): the client is stopping.", n))
		}

		// Proactively tell the gateway we're disconnecting so it cleans up our lease (and
		// runs any vanity domain hook removal) right away, instead of waiting for its
		// periodic orphan-lease sweep (up to 10s, see StartCleanupRoutine server-side).
		// Without this, immediately restarting with the same custom domain can hit a
		// spurious "already taken" 409 for our own not-yet-cleaned-up previous session.
		// Best-effort with a short timeout -- if the gateway is unreachable, fall through
		// to closing the tunnel anyway rather than hang indefinitely.
		done := make(chan struct{})
		go func() {
			defer close(done)
			deregisterSessionFn(serverURL, token)
		}()

		select {
		case <-done:
		case <-sigs:
			slog.Info("[Client] Second shutdown signal received, force quitting...")
		}
		cancelTunnel()
		close(shutdownDone)
	}()

	// Set lease status and subdomains info on engine
	engine.SetSubdomainDetails(sub, regResp.SubdomainPrefix, true, false)

	// Save primary region and server URL for automated failback (#1103)
	primaryRegion := cfg.Region
	primaryServerURL := cfg.ServerURL
	primaryRegionsMap := make(map[string]string)
	for k, v := range cfg.Regions {
		primaryRegionsMap[k] = v
	}
	engine.PrimaryRegion = primaryRegion
	engine.PrimaryServerURL = primaryServerURL

	// When the last failback completed, so an eviction shortly afterwards can be
	// recognised as the primary refusing the session rather than a fresh fault.
	var lastFailbackAt time.Time

	// Check if TUI is enabled and if stdout/stderr are terminals (not redirected, not backgrounded)
	tuiEnabled := !*noTUI && !*background && isatty.IsTerminal(os.Stdout.Fd()) && isatty.IsTerminal(os.Stderr.Fd())
	var cleanupTUI func()
	if tuiEnabled {
		// tunnelCtx: the dashboard shows the shutdown's own messages while it signs off (#2721).
		cleanupTUI = client.StartTUIDashboard(tunnelCtx, engine, publicURLs)
	}

	// Bound to the outer ctx rather than a per-session one: this outlives failovers, and
	// a client left running for days is exactly the case a startup-only check misses.
	engine.StartVersionWatcher(ctx, cfg.ServerURL, 6*time.Hour)

	// The prober knows the primary is answering; only this side knows whether we left it
	// deliberately. Wired here so the cooldown policy stays in one place, and consulted by the
	// prober BEFORE it ends the session -- checking afterwards is too late, because ending the
	// session is itself the interruption a drain exists to avoid (#1310).
	engine.SetFailbackGate(func(regionURL string) bool {
		cooling, _ := cooldowns.coolingDown(regionURL)
		return !cooling
	})

	// applySession commits a successful re-registration to every place the
	// current endpoint is recorded.
	//
	// It returns false when a stop has begun: the session was not applied, it has already been
	// signed off, and the caller must leave the loop (#2721).
	applySession := func(newResp *client.RegisterResponse, what string) bool {
		left, ok := session.commit(cfg.ServerURL, newResp.SessionToken)
		if !ok {
			return false
		}
		// The gateway this move left still holds the old lease until its sweep (#2726).
		go releaseLeftSession(left, cfg.ServerURL)
		regResp = newResp
		rewriteRemotes(regResp, portMap)
		publicURLs = printAndCollectPublicURLs(cfg, regResp, portMappings, subHost)
		engine.SetRegionEndpoint(cfg.Region, cfg.ServerURL, publicURLs)
		// The region list can change across a failover, so re-derive rather
		// than keeping whatever central was advertised at startup.
		engine.SetCentralURL(centralControlPlaneURL(cfg))
		engine.SetSubdomainDetails(sub, regResp.SubdomainPrefix, true, false)
		// A failover lands on a different gateway but the same reservation, so the access
		// control comes back with it and must be re-applied -- otherwise the Inspector would
		// show the truth until the first reconnect and a stale copy afterwards (#2130).
		applyGatewayAccessControl(engine, newResp)
		// The gateway may have a different floor, or this client a new window, after a move.
		engine.NoteMinVersion(newResp.MinVersion)
		state.Region = cfg.Region
		state.ServerURL = cfg.ServerURL
		state.PublicURLs = publicURLs
		if werr := client.WriteState(stateName, state); werr != nil {
			slog.Info(fmt.Sprintf("[Warning] Failed to update state file on %s: %v\n", what, werr))
		}
		cooldowns.clear(cfg.ServerURL)
		// The one place both a failback and a failover land, so `started` fires
		// once per re-established session however it was reached, and only after
		// the new endpoint is recorded everywhere (#1708).
		engine.RunHookContext(ctx, client.HookStarted, map[string]string{
			"LFT_FAILOVER_REGION": cfg.Region,
		})
		return true
	}

	for ctx.Err() == nil {
		// Which of the two reconnect windows this session gets (#1946). Re-evaluated every
		// iteration rather than once, because the region list is refreshed from the gateway
		// and a client can acquire or lose alternatives while it runs. This must agree with
		// the two guards below that decide whether failover is attempted at all -- if it ever
		// drifts, the cost is a session that waits the wrong length of time before recovering
		// by the other route, not a session that fails to recover.
		engine.SetFailoverAvailable(!isExplicitServer && len(cfg.Regions) > 0)

		// From tunnelCtx, not ctx: a stop must not close the live tunnel before the gateway has
		// been told (#2721).
		clientCtx, cancelClient := context.WithCancel(tunnelCtx)
		// The TARGET's ports, from the un-mutated copy -- not portMappings, whose LocalPort
		// was rewritten to the interceptor's dynamic port a few hundred lines above (#2270).
		//
		// localTargetStatus dials TargetHost:port. Pairing the target host with the
		// interceptor's port addresses a socket that exists on neither: it is open on
		// 127.0.0.1 and closed on the target. Invisible while TargetHost is its 127.0.0.1
		// default, because the dial then lands on the interceptor itself and passes for the
		// wrong reason -- and permanently "down" for anyone who sets -target-host, which the
		// flag's own help text and the container docs both tell people to do.
		healthCheckPorts := healthCheckPortsFor(regPortMappings)
		engine.StartHealthChecks(clientCtx, cancelClient, cfg.ServerURL, cfg.Region, regResp.SessionToken, healthCheckPorts)
		if primaryRegion != "" && primaryServerURL != "" {
			engine.StartFailbackProber(clientCtx, cancelClient, primaryServerURL, primaryRegion)
		}
		// Only for a client that can actually move. One pinned with -server does not fail
		// over (#1275), so ending its session on a shutdown warning would drop the tunnel
		// with nowhere to go -- strictly worse than letting it run until the gateway stops.
		if !isExplicitServer {
			engine.StartShutdownMigrator(clientCtx, cancelClient)
			// Same gate, same reason: a pinned client must not be moved, and
			// regionvocab.IsPinned draws that line at -server alone (#1937). Started after
			// StartHealthChecks, which resets the fingerprint baseline for this session.
			if len(cfg.Regions) > 0 {
				startNodeSetWatcher(clientCtx, cancelClient, engine, cfg.ServerURL, requestedRegion)
			}
		}

		err = client.RunClient(clientCtx, cfg.ServerURL, regResp.SessionToken, regResp.Remotes, publicURLs, engine)

		// Whether this session is ending because the client is about to move, rather than
		// because the user stopped it or because it is pinned with -server and has nowhere
		// to go. Same condition the failover branch below runs under -- cancelClient makes
		// clientCtx.Err() non-nil unconditionally, so that test reduces to this one -- but
		// evaluated here so `stopping` fires while the session is still standing, which is
		// what "right before tearing down the old tunnel" means (#1708).
		movingOn := ctx.Err() == nil && !isExplicitServer
		if movingOn {
			engine.RunHookContext(ctx, client.HookStopping, nil)
		}

		cancelClient()

		if ctx.Err() != nil {
			break
		}

		if (err != nil || clientCtx.Err() != nil) && !isExplicitServer {
			// The old tunnel is down and its session context is cancelled; the move has
			// not started yet. Fired in this order and synchronously, so a hook can rely
			// on stopped having completed before starting begins (#1708).
			engine.RunHookContext(ctx, client.HookStopped, nil)
			engine.RunHookContext(ctx, client.HookStarting, nil)

			// Set when a failback attempt failed and put us back on the region we were
			// already serving from. That region did not fail -- the session was
			// cancelled deliberately to try the primary -- so the failover bookkeeping
			// below must not treat it as the casualty (issue #1137).
			failbackReturned := false

			// The gateway stopped holding our lease while the tunnel itself was fine.
			// Nothing is wrong with the region, so re-register rather than failing away
			// from it (issue #1146).
			leaseLost := engine.ConsumeLeaseLost()

			// The session ended because the gateway announced it was stopping and the
			// migrator moved us off ahead of it, rather than because anything failed
			// (#1246). The gateway is not broken and will be back, so this is logged as a
			// planned move -- and held off for far longer than a fault would be, since it
			// is about to be unreachable for its whole stop window.
			plannedAt, plannedReason, plannedMove := engine.ConsumeShutdownMigration()

			// A failback that is evicted almost immediately means the primary answers
			// /api/healthz but cannot carry the session. Hold the prober off, or it
			// retries every 15s and the client flaps between regions until something
			// reaps its lease (issue #1145).
			if !lastFailbackAt.IsZero() && time.Since(lastFailbackAt) < failbackEvictionWindow {
				slog.Info(fmt.Sprintf("[Client] Region '%s' dropped the session %s after failback; holding off further failback attempts.",
					cfg.Region, time.Since(lastFailbackAt).Round(time.Second)))
				engine.LogEvent("warn", "failback_unstable", map[string]any{
					logFieldRegion: cfg.Region,
					"held_for":     time.Since(lastFailbackAt).Round(time.Second).String(),
					"suppressed":   failbackSuppression.String(),
				})
				engine.SuppressFailback(failbackSuppression)
				cooldowns.exclude(cfg.ServerURL, failbackSuppression)
				lastFailbackAt = time.Time{}
			}

			// A failback the client asked for is not automatically a failback it should take.
			// The prober only knows the primary is answering; the cooldown knows whether we
			// deliberately left it, and why. Without this a client moved off ahead of an
			// announced stop was pulled straight back the moment that gateway returned --
			// and the return trip costs a re-registration and a chisel reconnect, which is
			// the interruption the announcement existed to avoid (#1310).
			//
			// Said out loud rather than silently skipped. A signal published and never
			// consumed is how #1145 happened; a signal consumed and never mentioned is how
			// the next one will.
			// The gate above stops the prober ever getting this far while the primary is
			// cooling down. This is the second line of the same defence, for a cooldown that
			// began between the gate check and here.
			failbackReady := engine.ConsumeFailback()
			if failbackReady {
				if cooling, remaining := cooldowns.coolingDown(primaryServerURL); cooling {
					slog.Info(fmt.Sprintf("[Client] Primary region '%s' (%s) is reachable again, but we left it deliberately -- staying put for another %s.",
						primaryRegion, primaryServerURL, remaining.Round(time.Second)))
					engine.LogEvent("info", "failback_deferred", map[string]any{
						logFieldRegion:       primaryRegion,
						"cooldown_remaining": remaining.Round(time.Second).String(),
					})
					failbackReady = false
				}
			}

			if failbackReady {
				slog.Info(fmt.Sprintf("[Client] Primary region '%s' (%s) recovered. Performing automated failback...", primaryRegion, primaryServerURL))

				// Remember where we are, so a failed failback can put us back rather
				// than leaving the tunnel down.
				fallbackRegion, fallbackServerURL := cfg.Region, cfg.ServerURL

				cfg.Region = primaryRegion
				cfg.ServerURL = primaryServerURL
				cfg.Regions = make(map[string]string)
				for k, v := range primaryRegionsMap {
					cfg.Regions[k] = v
				}

				client.RecordRegionSource(regionvocab.SourceFailback)

				newResp, failure := attemptRegistration(ctx, cfg, regPortMappings, sub, engine.AddedHeaders)
				if failure == nil {
					if !applySession(newResp, "failback") {
						break
					}
					lastFailbackAt = time.Now()
					slog.Info(fmt.Sprintf("[Client] Successfully failed back to primary region '%s' (%s)", cfg.Region, cfg.ServerURL))
					engine.LogEvent("info", "failback", map[string]any{
						logFieldFrom: fallbackRegion,
						"to":         cfg.Region,
					})
					continue
				}

				// A failback that fails must never be worse than not attempting one.
				// Hold the primary off for a cooldown so the prober does not retry it
				// immediately, restore the region we were working on, and let the
				// failover path below re-establish the tunnel.
				if !failure.stopped {
					slog.Info(fmt.Sprintf("[Warning] Failback to primary region '%s' failed: %v", primaryRegion, failure.err))
					engine.LogEvent("warn", "failback_failed", map[string]any{
						"primary_region": primaryRegion,
						"staying_on":     fallbackRegion,
						"error":          failure.err.Error(),
					})
					for _, line := range failure.advice {
						slog.Info(line)
					}
					slog.Info(fmt.Sprintf("[Client] Staying on region '%s'; will retry the primary later.", fallbackRegion))
					cooldowns.exclude(primaryServerURL, regionFailoverCooldown)
				}
				cfg.Region, cfg.ServerURL = fallbackRegion, fallbackServerURL
				failbackReturned = true
			}

			// A move decided by the node-set watcher (#1937). Placed before the failover
			// branch and shaped like the failback one above, because it is the same kind of
			// event: a deliberate move to a gateway already known to be reachable, not a
			// recovery from a fault. The destination was chosen while the old session was
			// still up, so nothing here re-elects.
			if target := reelection.consume(); target != nil {
				fallbackRegion, fallbackServerURL := cfg.Region, cfg.ServerURL

				cfg.Region, cfg.ServerURL = target.Region, target.URL
				if len(target.Regions) > 0 {
					// The roster the decision was made against, which is the point: the
					// startup list is the one missing the node we are moving to.
					cfg.Regions = target.Regions
				}

				// This branch carries two different events. When the destination is the region
				// the user named, the node-set watcher has just done what the failback prober
				// would have done -- apac came back, and we are going home -- so it is reported
				// as a failback. A latency-driven move to some OTHER region is neither a
				// failover nor a failback, and inventing a token for it is not this issue's
				// business, so its source is left as the election that chose it (#2086).
				if requestedRegion != "" && target.Region == requestedRegion {
					client.RecordRegionSource(regionvocab.SourceFailback)
				}

				newResp, failure := attemptRegistration(ctx, cfg, regPortMappings, sub, engine.AddedHeaders)
				if failure == nil {
					// The gateway we just left must not pull us straight back. Two separate
					// mechanisms would: the failback prober, which polls the region elected
					// at startup, and a subsequent failover, which would find that gateway
					// electable again. So the newly elected gateway becomes the primary --
					// it IS the best one now -- and the old one takes a cooldown, which is
					// #1374's rule that a client must not fail back immediately after a
					// planned move.
					cooldowns.exclude(fallbackServerURL, regionFailoverCooldown)
					primaryRegion, primaryServerURL = cfg.Region, cfg.ServerURL
					engine.PrimaryRegion, engine.PrimaryServerURL = cfg.Region, cfg.ServerURL
					primaryRegionsMap = make(map[string]string, len(cfg.Regions))
					for k, v := range cfg.Regions {
						primaryRegionsMap[k] = v
					}
					// The cached election was made against the old roster and would undo
					// this on the next start; dropped so the next start re-probes. The
					// failure is reported rather than suppressed: a cache that could not be
					// cleared is the one way this move silently does not survive a restart.
					if cerr := client.ClearRegionCacheFile(); cerr != nil {
						slog.Info(fmt.Sprintf("[Warning] Could not clear the cached region election after moving: %v", cerr))
					}
					if !applySession(newResp, "node set change") {
						break
					}
					slog.Info(fmt.Sprintf("[Client] Moved to region '%s' (%s) after the available gateways changed.", cfg.Region, cfg.ServerURL))
					engine.LogEvent("info", "node_set_move", map[string]any{
						logFieldFrom:   fallbackRegion,
						"to":           cfg.Region,
						logFieldURL:    cfg.ServerURL,
						fieldMoveCause: target.Reason,
					})
					continue
				}

				// The move failed, so it must not be worse than not having attempted it:
				// put the client back where it was and let the branch below re-establish
				// the session there. keepRegion is what stops that branch treating the
				// gateway we never left as the casualty (the #1137 reasoning).
				if !failure.stopped {
					slog.Info(fmt.Sprintf("[Warning] Moving to region '%s' failed: %v", target.Region, failure.err))
					engine.LogEvent("warn", "node_set_move_failed", map[string]any{
						"to":         target.Region,
						logFieldURL:  target.URL,
						"staying_on": fallbackRegion,
						"error":      failure.err.Error(),
					})
					for _, line := range failure.advice {
						slog.Info(line)
					}
					cooldowns.exclude(target.URL, regionFailoverCooldown)
				}
				cfg.Region, cfg.ServerURL = fallbackRegion, fallbackServerURL
				failbackReturned = true
			}

			if ctx.Err() != nil {
				// Stopping: nothing failed, so none of the failover branch's reporting applies.
				break
			}
			if len(cfg.Regions) > 0 {
				failedRegion := cfg.Region
				// Captured before rediscovery reassigns cfg.ServerURL.
				failedURL := cfg.ServerURL
				keepRegion := failbackReturned || leaseLost
				if keepRegion {
					// Nothing here failed, so no cooldown, no cache clear and no
					// rediscovery away from this region: leaving it a candidate is what
					// makes the "staying on '%s'" message above true.
					slog.Info(fmt.Sprintf("[Client] Re-establishing the session on region '%s' (%s)...", failedRegion, cfg.ServerURL))
				} else if plannedMove {
					// Nothing failed. The gateway told us it was stopping and we left
					// ahead of it, so this reads as a planned move rather than an
					// incident -- which matters when someone is reading these logs to
					// find out what went wrong (#1246).
					slog.Info(fmt.Sprintf("[Client] Moving off region '%s' (%s) before its scheduled stop: %s", failedRegion, cfg.ServerURL, plannedReason))
					engine.LogEvent("info", "planned_move_started", map[string]any{
						"leaving_region": failedRegion,
						"leaving_url":    cfg.ServerURL,
						"shutdown_at":    plannedAt,
						"reason":         plannedReason,
					})
					_ = client.ClearRegionCacheFile() //nolint:errcheck
				} else {
					slog.Info(fmt.Sprintf("[Client] Connection to region '%s' (%s) lost. Performing dynamic region failover...", failedRegion, cfg.ServerURL))
					failoverCause := "connection closed"
					if err != nil {
						failoverCause = err.Error()
					}
					engine.LogEvent("warn", "failover_started", map[string]any{
						logFieldFailedRegion: failedRegion,
						"failed_url":         cfg.ServerURL,
						"cause":              failoverCause,
					})
					_ = client.ClearRegionCacheFile() //nolint:errcheck
				}
				// Keyed on the URL, not the region name: the same gateway is advertised
				// under several names, so excluding by name leaves it electable as its
				// alias (issue #1166).
				excludeFailedRegion(cfg, primaryRegionsMap, failedURL, keepRegion, plannedMove)

				newResp, ok, refused := reregisterAcrossRegions(ctx, cfg, regPortMappings, sub, engine.AddedHeaders)
				if ok {
					if !applySession(newResp, "failover") {
						break
					}
					if keepRegion {
						slog.Info(fmt.Sprintf("[Client] Session re-established on region '%s' (%s)", cfg.Region, cfg.ServerURL))
					} else {
						if cfg.Region != "" {
							slog.Info(fmt.Sprintf("[Client] Successfully failed over to region '%s' (%s)", cfg.Region, cfg.ServerURL))
						} else {
							// Not '' (#2677): name the gateway when it is not an advertised region.
							slog.Info(fmt.Sprintf("[Client] Successfully failed over to %s, which is not an advertised region", cfg.ServerURL))
						}
					}
					engine.LogEvent("info", "failover", map[string]any{
						logFieldFrom:     failedRegion,
						"to":             cfg.Region,
						logFieldURL:      cfg.ServerURL,
						"after_failback": failbackReturned,
						"lease_lost":     leaseLost,
					})
					continue
				}

				if refused {
					// Not an outage, so not reported as one: the advice printed with the refusal
					// is the whole story, and "exhausted every region" would send the user
					// looking at the status page for a problem only they can fix (#2342).
					slog.Info("[Error] The tunnel has stopped: the gateway refused it for a reason no other region can fix (see above).")
					engine.LogEvent("error", "failover_refused", map[string]any{
						logFieldFailedRegion: failedRegion,
					})
					break
				}

				if ctx.Err() != nil {
					// The client is being stopped; the shutdown path reports that itself.
					break
				}
				// Reached only with no gateway at all to try: failures are retried until the
				// client is stopped (#2710).
				slog.Info("[Error] Failover found no gateway to register with.")
				engine.LogEvent("error", "failover_exhausted", map[string]any{
					logFieldFailedRegion: failedRegion,
				})
				break
			}
		}

		// A non-nil error here is a local fault -- the chisel client could not be built, or
		// the log redirection failed -- not a connection that dropped, and re-registering
		// fixes none of them. Those still end the loop and are reported below. A gateway that
		// goes away returns nil instead. chisel 1.11 returned nil when it gave up, which is
		// exactly why the give-up was so invisible (#1946); 1.12 returns an error, and
		// RunClient maps it back to nil (chiselWaitResult) so this branch still holds (#2356).
		if err != nil {
			break
		}

		// Reached only when nothing above could re-establish the session, which means this
		// client has no failover path at all: it is pinned with -server (#1275), or its
		// gateway advertised no region list. Until #1946 the loop simply went round again and
		// restarted chisel with the SAME session token -- which a restarted gateway has
		// forgotten, since leases and chisel users are in memory (pkg/server/auth.go). The
		// reconnect could never succeed, and nothing else in the session ran long enough to
		// notice: the 5s heartbeat is bound to clientCtx, which was cancelled about a second
		// in, so it never reached its first tick. The client spun silently, sending the
		// gateway nothing at all, until a human restarted it -- 2h12m and 54m, measured
		// (#1940).
		//
		// So re-register here, with the gateway we already have. Not a failover: cfg.Region
		// and cfg.ServerURL are untouched, which is what keeps PinnedRoutingNotice's promise
		// that a pinned client "will not fail over" true.
		// The session lifecycle hooks, for the pinned case only: a client with regions but
		// nothing to elect has already had both fired at the top of the branch above, and
		// firing them twice would be worse than not firing them at all. `stopping` is absent
		// on purpose -- it means "right before we tear the tunnel down", and nothing
		// announced this stop in advance (#1708).
		if isExplicitServer {
			engine.RunHookContext(ctx, client.HookStopped, nil)
			engine.RunHookContext(ctx, client.HookStarting, nil)
		}

		leaseLost := engine.ConsumeLeaseLost()
		slog.Info(fmt.Sprintf("[Client] Session on '%s' (%s) ended and this client has no other gateway to move to. Re-registering here...",
			cfg.Region, cfg.ServerURL))
		engine.LogEvent("warn", "reconnect_started", map[string]any{
			logFieldRegion: cfg.Region,
			logFieldURL:    cfg.ServerURL,
			"lease_lost":   leaseLost,
			"pinned":       isExplicitServer,
		})
		newResp, ok := reregisterSameGateway(ctx, cfg, regPortMappings, sub, engine.AddedHeaders)
		if !ok {
			break
		}
		if !applySession(newResp, "reconnect") {
			break
		}
		slog.Info(fmt.Sprintf("[Client] Session re-established on '%s' (%s).", cfg.Region, cfg.ServerURL))
		engine.LogEvent("info", "reconnected", map[string]any{
			logFieldRegion: cfg.Region,
			logFieldURL:    cfg.ServerURL,
		})
	}

	// Read once: a stop landing after this point must not turn an error exit into a clean one
	// that also skips the wait below.
	stopped := ctx.Err() != nil
	if stopped {
		// Stopped: the loop ended at the signal, and the shutdown may still be signing off.
		// Exiting now would cut that request off mid-flight (#2721).
		<-shutdownDone
	}

	if cleanupTUI != nil {
		cleanupTUI()
	}
	client.DeleteState(stateName)
	if err != nil && !stopped {
		log.Fatalf("[Client] Tunnel disconnected with error: %v", err)
	}
	slog.Info("[Client] Tunnel shutdown completed.")
}

func overrideConfigWithFlags(cfg *config.ClientConfig) {
	if *serverURL != "" {
		cfg.ServerURL = *serverURL
	}
	if *token != "" {
		cfg.AuthToken = *token
		cfg.TokenSource = "-token flag"
	}
	if *subdomain != "" {
		cfg.Subdomain = *subdomain
	}
	if *rateLimit > 0 {
		cfg.RateLimit = *rateLimit
	}
	if *basicAuth != "" {
		cfg.BasicAuth = *basicAuth
	}
	if *targetHost != "" {
		cfg.TargetHost = *targetHost
	}
	// Explicit in both directions (#2560): -preserve-host=false must beat Liferay detection.
	if preserveHostFlagGiven() {
		applyPreserveHostFlag(cfg, *preserveHost)
	}
	if *insecureSkipVerify {
		cfg.InsecureSkipVerify = true
	}
	if *passcode != "" {
		cfg.Passcode = *passcode
	}
	if *whitelistIP != "" {
		cfg.WhitelistIPs = *whitelistIP
	}
	if *themePref != "" {
		cfg.Theme = *themePref
	}
	if *region != "" {
		cfg.Region = *region
	}
	if *domain != "" {
		cfg.CustomDomain = *domain
	}
	if *latency > 0 {
		cfg.Latency = *latency
	}
	if *bandwidth != "" {
		cfg.Bandwidth = *bandwidth
	}
}

func executeSubcommands(cfg *config.ClientConfig, sub string, subdomainFlagPassed bool) bool {
	if len(os.Args) > 1 && os.Args[1] == "install-service" {
		if err := client.InstallService(cfg.ServerURL); err != nil {
			log.Fatalf("[Error] Failed to install service: %v", err)
		}
		return true
	}

	// Advertised in the usage text since it was written, with no branch behind it until
	// #1945 -- so `lfr-tunnel uninstall-service` opened a tunnel instead.
	if len(os.Args) > 1 && os.Args[1] == "uninstall-service" {
		if err := client.UninstallService(); err != nil {
			log.Fatalf("[Error] Failed to uninstall service: %v", err)
		}
		return true
	}

	if len(os.Args) > 1 && os.Args[1] == "install-gui-service" {
		if err := client.InstallGUIService(cfg.ServerURL); err != nil {
			log.Fatalf("[Error] Failed to install GUI service: %v", err)
		}
		return true
	}

	if len(os.Args) > 1 && os.Args[1] == "uninstall-gui-service" {
		if err := client.UninstallGUIService(); err != nil {
			log.Fatalf("[Error] Failed to uninstall GUI service: %v", err)
		}
		return true
	}

	if *versionFlag {
		fmt.Printf("lfr-tunnel version %s\n", config.Version)
		return true
	}

	if *upgradeFlag {
		if err := client.SelfUpgrade(config.Version, cfg.ServerURL); err != nil {
			log.Fatalf("[Error] Upgrade failed: %v", err)
		}
		return true
	}

	if len(os.Args) > 1 && os.Args[1] == "login" {
		if err := client.RunLogin(cfg.ServerURL); err != nil {
			log.Fatalf("[Error] Login failed: %v", err)
		}
		return true
	}

	if len(os.Args) > 1 && os.Args[1] == "mcp" {
		mcp.StartMCPServer()
		return true
	}

	if len(os.Args) > 1 && os.Args[1] == "check-subdomain" {
		os.Exit(runCheckSubdomain(os.Args[2:], cfg, os.Stdout, os.Stderr))
	}

	if len(os.Args) > 1 && os.Args[1] == "doctor" {
		os.Exit(runDoctor(cfg, sub, os.Args[2:], os.Stdout)) // #2561; exit 1 = a FAIL, 2 = an UNKNOWN
	}

	if *checkVersionFlag {
		info, err := client.CheckServerCompatibility(cfg.ServerURL)
		if err != nil {
			log.Fatalf("[Error] Failed to check server compatibility: %v", err)
		}
		b, _ := json.Marshal(info)
		fmt.Println(string(b))
		return true
	}

	if *stop {
		handleStop(sub, subdomainFlagPassed)
		return true
	}

	if *status {
		handleStatus(sub, subdomainFlagPassed)
		return true
	}

	if *statusJSON {
		handleStatusJSON(sub, subdomainFlagPassed)
		return true
	}

	if *background {
		if err := validateRequestedPorts(cfg); err != nil {
			log.Fatalf("[Error] %v", err)
		}
		// A tunnel, not the tray: resolved before the hand-off, so a discovery refusal (#2462)
		// reaches this terminal. The tray and the Windows startup script launch -background with
		// no terminal at all, so the refusal is written to the client log as well -- otherwise
		// Connect silently did nothing and the log still showed the previous run.
		if !*guiFlag {
			if _, err := resolvePortsAndMappings(cfg); err != nil {
				recordBackgroundRefusal(sub, err)
				log.Fatalf("[Error] %v", err)
			}
		}
		handleBackground(sub)
		return true
	}

	return false
}

// defaultLocalPort is the port published when nobody asked for anything and discovery
// turned up nothing either. It is decided here, at the point of use, rather than being
// seeded into DefaultClientConfig -- seeding it there made "the user asked for 8080"
// indistinguishable from "the user said nothing", which left every discovery branch below
// unreachable (#1710).
const defaultLocalPort = 8080

// Indirection so the tests can drive each branch of resolvePortsAndMappings without a
// Liferay workspace on disk, a Docker daemon, or a live listener on 8080. Production code
// never reassigns these.
var (
	isLiferayWorkspace   = client.IsLiferayWorkspace
	detectWorkspacePorts = client.DetectWorkspacePorts
	autoDiscoverTarget   = client.AutoDiscoverTarget
)

// normalizeDiscoveredHost rewrites a discovered host of exactly "localhost" to the IPv4
// loopback literal, and leaves every other value untouched.
//
// The two are interchangeable as *names* -- isLoopbackHostname treats "localhost",
// "127.0.0.1" and "::1" as one set (pkg/client/inspector.go) -- but not as *dial targets*.
// "localhost" commonly resolves to ::1 ahead of 127.0.0.1. Go's dialer tries both, so a
// target bound only to IPv4 is usually still reached after a fast refusal on ::1; where ::1
// is filtered rather than refused, that same fallback is a timeout. This client is used to
// demo a local Liferay to a customer over a public URL, where a hang costs far more than
// the microsecond the literal saves.
//
// So it matches the rest of the client, which already dials the literal: NewInterceptorEngine
// and ReplayRequest both default an empty TargetHost to "127.0.0.1" rather than to
// "localhost" (pkg/client/interceptor.go, pkg/client/inspector.go).
//
// Exact equality, not a loopback test: AutoDiscoverTarget hardcodes "localhost" on both of
// its paths today, but the Docker path is the one that could reasonably learn to report a
// container name or a network alias, and rewriting a real hostname would send traffic to the
// wrong place. Only the literal this function was written for is touched.
func normalizeDiscoveredHost(host string) string {
	if host == "localhost" {
		return "127.0.0.1"
	}
	return host
}

// resolvePortsAndMappings decides which local ports the tunnel publishes.
//
// An empty resolved list means "nobody said" -- not "no ports" -- and is what makes the
// workspace scan and host auto-discovery reachable. An explicit -ports flag, ports: in the
// config file, or LFT_CLIENT_PORTS always wins and skips discovery entirely.
// portsFlagGiven reports whether -ports appeared on the command line at all -- including as an
// empty value, which is an error, not "not given" (review of #2484): a wrapper running
// `-ports "$PORTS"` with PORTS unset must not fall through to discovery.
//
// A variable so a test can stand in for flag.Visit: the flag package cannot forget that a flag
// was set, so setting it for real in one test would leak into every later one.
var portsFlagGiven = func() bool {
	given := *portsStr != ""
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "ports" {
			given = true
		}
	})
	return given
}

// validateRequestedPorts refuses a malformed port request before anything acts on it (#2477).
// Called before -background hands off as well as before a foreground start (review of #2484):
// otherwise the intermediate exited 0 and the error went only to the background log, so LDM saw a
// timeout and MCP reported "pending" for a tunnel that would never exist. An explicit -ports
// outranks LFT_CLIENT_PORTS, so a malformed variable only matters when -ports is absent.
func validateRequestedPorts(cfg *config.ClientConfig) error {
	if portsFlagGiven() {
		_, err := config.ParsePortList("-ports", *portsStr)
		return err
	}
	return cfg.PortsEnvErr
}

func resolvePortsAndMappings(cfg *config.ClientConfig) ([]client.PortMapping, error) {
	facts.liferayPort = 0 // set below only where a path identifies the portal (#2560)
	facts.liferayWeak = false
	facts.liferayCandidates = nil
	var ports []int
	var err error
	// A malformed list is an error, never a fall-through to discovery (#2477). The parser
	// used to drop what strconv.Atoi refused, so `-ports 9999:80` became an empty list and the
	// client published whatever answered on 8080.
	if err := validateRequestedPorts(cfg); err != nil {
		return nil, err
	}
	if portsFlagGiven() {
		ports, err = config.ParsePortList("-ports", *portsStr)
		if err != nil {
			return nil, err
		}
		facts.portOrigin = "from -ports"
	} else {
		ports = cfg.Ports
		// LoadClientConfig already applied LFT_CLIENT_PORTS over the file, so a non-empty
		// variable is where this list came from.
		facts.portOrigin = "from config file"
		if strings.TrimSpace(os.Getenv("LFT_CLIENT_PORTS")) != "" {
			facts.portOrigin = "from LFT_CLIENT_PORTS"
		}
		// The file's list arrives as YAML integers, so only the range is left to check.
		for _, p := range ports {
			if p < 1 || p > 65535 {
				return nil, fmt.Errorf("invalid port %q in ports: (%s): %s",
					strconv.Itoa(p), strings.TrimPrefix(facts.portOrigin, "from "), config.PortListForm)
			}
		}
	}

	var portMappings []client.PortMapping
	if len(ports) > 0 {
		facts.portSource = " (given explicitly)"
		for idx, port := range ports {
			suffix := ""
			if idx > 0 {
				// No leading dash: the separator is added when the suffix is joined to
				// the subdomain. Carrying one here produced ngriffin--58081 (#1154), and
				// left this inconsistent with client-extension suffixes, which never had
				// one.
				suffix = strconv.Itoa(port)
			}
			portMappings = append(portMappings, client.PortMapping{
				LocalPort:  port,
				NameSuffix: suffix,
			})
		}
	} else {
		if isLiferayWorkspace(".") {
			facts.portSource = " (from the Liferay workspace)"
			facts.portOrigin = "from Liferay workspace"
			slog.Info("[Client] Liferay workspace detected. Scanning for Client Extensions...")
			portMappings, err = detectWorkspacePorts(".")
			if err != nil {
				slog.Info(fmt.Sprintf("[Warning] Failed to scan workspace: %v. Using defaults.", err))
				facts.portOrigin = "default, workspace scan failed"
				portMappings = []client.PortMapping{{LocalPort: defaultLocalPort}}
			}
			// DetectWorkspacePorts puts the portal's 8080 first; the rest are client extensions.
			facts.liferayPort = portMappings[0].LocalPort
			// A workspace folder is a weak signal -- any Gradle project has gradlew -- so the port's
			// own Liferay-Portal header confirms or withdraws it once it answers (#2571).
			facts.liferayWeak = true
		} else {
			slog.Info("[Client] No explicit ports provided. Auto-discovering Liferay / LDM instances...")
			discoveryResult, err := autoDiscoverTarget()
			// Several candidate containers is a refusal, not a fall-through to 8080, which is
			// very likely one of them (#2462).
			var ambiguous *client.AmbiguousDiscoveryError
			if errors.As(err, &ambiguous) {
				return nil, err
			}
			// len(Ports) is part of the condition so the 8080 fallback below is total:
			// a result carrying no ports would otherwise leave portMappings nil and the
			// client would publish nothing at all.
			if err == nil && discoveryResult != nil && len(discoveryResult.Ports) > 0 {
				// Named, so a user can tell which environment is being shared (#2462).
				what := discoveryResult.Type
				if discoveryResult.Container != "" {
					what = fmt.Sprintf("%s container %q", discoveryResult.Type, discoveryResult.Container)
				}
				facts.portSource = fmt.Sprintf(" (auto-discovered: %s on %s)", what, discoveryResult.Host)
				facts.portOrigin = "auto-discovered"
				facts.liferayPort = discoveryResult.LiferayPort
				slog.Info(fmt.Sprintf("[Client] Auto-discovered %s on host '%s' with ports: %v", what, discoveryResult.Host, discoveryResult.Ports))

				// Discovery is the lowest-priority source of the target host: it fills the
				// value in only when nobody supplied one. cfg.TargetHost is empty at this
				// point exactly when no `target_host:` in the config file, no
				// LFT_TARGET_HOST and no -target-host reached it -- DefaultClientConfig
				// leaves the field empty, and all three overrides are guarded on "not
				// empty" -- so this single test covers the whole documented precedence
				// chain (docs/client_configuration.md, "Precedence").
				//
				// The condition used to be `*targetHost == "localhost"`, which was the
				// exact opposite of the comment above it. The flag defaults to "", so it
				// fired only for someone who typed `-target-host localhost` -- the one
				// case that must be left alone -- and was inert for everybody else (#1735).
				//
				// Deliberately not flag.Visit: an explicitly-passed `-target-host ""` is
				// documented to override nothing ("An empty value never overrides"), so it
				// must not suppress discovery either. Testing the resolved value keeps
				// that rule in one place instead of giving the empty flag a second meaning.
				if cfg.TargetHost == "" && discoveryResult.Host != "" {
					cfg.TargetHost = normalizeDiscoveredHost(discoveryResult.Host)
				}

				for idx, port := range discoveryResult.Ports {
					suffix := ""
					if idx > 0 {
						// See above: the separator is added at join time (#1154).
						suffix = strconv.Itoa(port)
					}
					portMappings = append(portMappings, client.PortMapping{
						LocalPort:  port,
						NameSuffix: suffix,
					})
				}
			} else {
				facts.portSource = " (fallback -- nothing discovered)"
				facts.portOrigin = "default, nothing discovered"
				slog.Info(fmt.Sprintf("[Client] No active LDM/Liferay instances discovered. Defaulting to port %d.", defaultLocalPort))
				portMappings = []client.PortMapping{{LocalPort: defaultLocalPort}}
			}
		}
	}
	facts.liferayCandidates = liferayWatchCandidates(portMappings)
	return portMappings, nil
}

// newClientEngine creates the interceptor engine and hands it the resolved local ports, so
// the TUI, /api/healthz, /api/info and the Settings view report the ports actually published
// rather than the engine's 8080 default (#2478). Must run before InterceptPort rewrites the
// mappings to the interceptor's own listeners.
func newClientEngine(cfg *config.ClientConfig, portMappings []client.PortMapping) *client.InterceptorEngine {
	engine := client.NewInterceptorEngine(cfg.TargetHost, addHeaders)
	engine.SetLocalTargets(portMappings, facts.portOrigin)
	return engine
}

// failoverLoudAttempts is how many failover attempts are each logged in full -- roughly one
// pass over the gateways -- before logging drops to every tenth attempt. It used to be the
// limit: after four failures (~9s) the client gave up and exited, and a share stayed offline
// for two days until someone restarted it by hand (#2710). Failover now retries until it
// registers, until a failure no gateway can fix, or until the client is stopped -- the same
// contract reregisterSameGateway already had for the same reason.
const failoverLoudAttempts = 4

// failbackEvictionWindow is how soon after a failback an eviction is taken as evidence
// that the primary cannot actually carry the session, rather than as an unrelated fault.
// The health check runs every 5s, so anything inside a couple of cycles is the primary
// rejecting us rather than a coincidence.
const failbackEvictionWindow = 20 * time.Second

// failbackSuppression is how long the failback prober is held off after that happens.
//
// This is now a backstop, not the main defence. The prober asks the primary whether it can
// actually carry a session before moving (issue #1165), so the common case never reaches
// here. It still matters for a gateway too old to report control_plane, or an edge that is
// wrong about itself.
//
// It was five minutes, chosen to outlast a control-plane reconnect. That proved far too
// blunt in practice: an edge that recovered in seconds still cost a full five minutes
// parked on a worse region, which reads as the client being stuck. With prevention doing
// the real work, this only has to outlast a flapping reconnect.
const failbackSuppression = 45 * time.Second

// failoverRetryBackoff is the initial pause between failover registration attempts,
// doubled on each retry. A variable so tests don't have to sit through real backoff.
var failoverRetryBackoff = time.Second

// centralControlPlaneURL returns the control plane that edge sessions should also
// report their tunnel status to, taken from the gateway-advertised region list. There
// is deliberately no hardcoded fallback: a deployment that does not advertise a
// "central" region gets no second report target, rather than having this project's
// production gateway assumed on its behalf (issue #1124).
func centralControlPlaneURL(cfg *config.ClientConfig) string {
	if url, ok := cfg.Regions["central"]; ok {
		return url
	}
	return ""
}

// excludeFailedRegion holds the region that just failed out of the candidate set and
// points region discovery at a different host.
//
// The exclusion has to be a cooldown rather than a delete from cfg.Regions, because
// resolveServerURL refreshes that map from the gateway and would restore the entry
// (issue #1121). Discovery has to move off the failed edge too, or that edge is the
// source of truth for the region list it is supposed to be excluded from.
//
// afterFailback makes the whole thing a no-op. A failed failback returns the client to
// the region it was already serving from, which never failed -- the session was
// cancelled deliberately to try the primary. Cooling it down there abandoned a healthy
// edge, and with only two regions configured the "everything excluded" fallback in
// regionCooldowns.filter could then re-elect the primary whose failback had just
// failed -- the loop #1121 exists to prevent (issue #1137).
// plannedShutdownCooldown holds a gateway out of the candidate set after moving off it
// ahead of a scheduled stop (#1246). Far longer than regionFailoverCooldown, because that
// one is sized for a transient fault whereas this gateway is about to be deliberately
// unreachable for hours -- a 90s hold-off would re-elect it while it is still powered off,
// fail to register, and start the cycle again.
//
// A fixed value rather than the real downtime: the warning carries shutdown_at but no return
// time, so the client cannot yet know how long the stop lasts. An hour covers a typical
// window well enough to stop the churn; carrying the return time would let this be exact.
// A var rather than a const so the E2E suite can compress it (#1374). Asserting that a client
// does NOT bounce back after a planned move -- the #1310 regression -- otherwise means waiting
// out a real hour, which is why that behaviour has only ever been covered by unit tests.
// Overridden only through the environment, and only by tests; nothing documents it as config.
var plannedShutdownCooldown = cooldownFromEnv("LFT_PLANNED_SHUTDOWN_COOLDOWN", time.Hour)

// logFieldRegion is the key every diagnostic event uses for the gateway region. A constant
// because a typo in one of them is invisible -- the event still writes, just under a key
// nothing queries.
const logFieldRegion = "region"

// logFieldURL is the same for the gateway URL.
const logFieldURL = "url"

// logFieldFailedRegion is the same for the region a failover is leaving.
const logFieldFailedRegion = "failed_region"

// logFieldFrom is the same for the region a move started from. Three events record one now --
// failback, failover and the node-set move (#1937) -- and a typo in any of them writes an event
// under a key nothing queries.
const logFieldFrom = "from"

func excludeFailedRegion(cfg *config.ClientConfig, primaryRegions map[string]string, failedURL string, afterFailback bool, planned bool) {
	if afterFailback {
		return
	}
	cooldown := regionFailoverCooldown
	if planned {
		cooldown = plannedShutdownCooldown
	}
	cooldowns.exclude(failedURL, cooldown)
	if discoveryURL := regionDiscoveryURL(cfg, primaryRegions, failedURL); discoveryURL != "" {
		cfg.ServerURL = discoveryURL
	}
}

// regionProbeTimeout bounds one latency probe. slowRegionProbeTimeout is the second, more patient
// probe a failover runs when nothing answered the first: a client on a struggling network -- the
// case behind #2677, 1.7s to its nearest edge -- times out every 1.5s probe while every gateway is
// fine. Variables so tests need not wait.
var (
	regionProbeTimeout     = 1500 * time.Millisecond
	slowRegionProbeTimeout = 5 * time.Second
)

// probeRanking remembers the most recent successful measurement in this session, fastest first.
type probeRanking struct {
	mu    sync.Mutex
	names []string
}

var lastProbeRanking = &probeRanking{}

func (r *probeRanking) record(rtts map[string]time.Duration) {
	names := make([]string, 0, len(rtts))
	for name := range rtts {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool {
		if rtts[names[i]] != rtts[names[j]] {
			return rtts[names[i]] < rtts[names[j]]
		}
		return names[i] < names[j]
	})
	r.mu.Lock()
	r.names = names
	r.mu.Unlock()
}

func (r *probeRanking) get() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.names...)
}

// electWithoutAQuickAnswer chooses a region for a failover whose latency probe heard nothing
// (#2677). It probes once more, more patiently; if that hears nothing either, it falls back on a
// fixed order rather than on whichever host map iteration produced, and says so.
//
// A cancelled ctx makes no choice at all (#2719), before the slow probe or after it: the fallback
// exists for a client that must register somewhere, and a stopped one must not.
func electWithoutAQuickAnswer(ctx context.Context, cfg *config.ClientConfig) {
	if ctx.Err() != nil {
		return
	}
	slog.Info(fmt.Sprintf("[Client] No region answered the latency probe within %s. Probing again, allowing %s...",
		regionProbeTimeout, slowRegionProbeTimeout))
	rtts, unreachable := probeRegionLatenciesWithin(ctx, cfg.Regions, slowRegionProbeTimeout)
	if ctx.Err() != nil {
		return
	}
	reportProbeResults(rtts, unreachable)
	if best := fastestRegion(rtts); best != "" {
		cfg.Region = best
		cfg.ServerURL = cfg.Regions[best]
		slog.Info(fmt.Sprintf("[Client] The slower probe elected '%s' -> %s.", best, cfg.ServerURL))
		return
	}
	// cfg.ServerURL is still the discovery host the region list was just fetched from -- a host
	// that answered seconds ago, and the one the code before #2677 registered with implicitly.
	name, target, why := unmeasuredFallback(cfg.Regions, lastProbeRanking.get(), cfg.ServerURL)
	if target == "" {
		return
	}
	cfg.Region = name
	cfg.ServerURL = target
	slog.Info(fmt.Sprintf("[Client] No region answered the latency probe. Registering with %s without a measurement: %s.",
		gatewayLabel(name, target), why))
}

// unmeasuredFallback picks where to register when nothing can be measured (#2677), in order:
//
//  1. the fastest region still offered in this session's last successful measurement;
//  2. the discovery host, which answered the region-list fetch moments ago. An E2E caught the
//     cost of skipping it: an edge advertised the control plane under a name that did not
//     resolve, and preferring the list over the host that served it left a drained client with
//     nowhere to go;
//  3. the first region by name, only when there is no discovery host at all.
//
// The same input always gives the same answer, which map iteration never did. name is "" when the
// chosen host is not among the advertised regions.
func unmeasuredFallback(regions map[string]string, ranking []string, discovery string) (name, target, why string) {
	for _, n := range ranking {
		if u, ok := regions[n]; ok && u != "" {
			return n, u, "the fastest still available when this session last measured"
		}
	}
	if discovery != "" {
		return regionNameFor(regions, discovery), discovery, "the gateway that just served the region list"
	}
	for _, n := range sortedRegionNames(dedupeRegionsByHost(regions)) {
		if regions[n] != "" {
			return n, regions[n], "the first by name, as there is no earlier measurement and no discovery host"
		}
	}
	return "", "", ""
}

// regionNameFor returns the shortest-then-first-by-name region advertised at target's host, or "".
func regionNameFor(regions map[string]string, target string) string {
	host := gatewayHostKey(target)
	best := ""
	for _, n := range sortedRegionNames(regions) {
		if gatewayHostKey(regions[n]) == host && (best == "" || len(n) < len(best)) {
			best = n
		}
	}
	return best
}

// gatewayLabel names a gateway for a log line: 'region' (url), or just the url when the host is not
// an advertised region -- never the ” that #2677 was reported with.
func gatewayLabel(region, url string) string {
	if region == "" {
		return url
	}
	return fmt.Sprintf("'%s' (%s)", region, url)
}

// regionDiscoveryURL picks a host to fetch the region list from during failover, in
// preference order: the central control plane, then any gateway other than the one that
// just failed. Returns "" when no better host than the current one is known.
//
// Compared on host rather than region name. Names are not unique per gateway -- 'central'
// and 'eu' are the same host, as are 'in' and 'edge-in' -- so a name comparison happily
// returned the failed gateway under its other name, which is the very host being
// excluded (issue #1166).
func regionDiscoveryURL(cfg *config.ClientConfig, primaryRegions map[string]string, failedURL string) string {
	failedHost := gatewayHostKey(failedURL)
	for _, regions := range []map[string]string{cfg.Regions, primaryRegions} {
		if u, ok := regions["central"]; ok && u != "" && gatewayHostKey(u) != failedHost {
			return u
		}
	}
	// Sorted, not map order (#2677): Go randomises map iteration, so the same failure picked a
	// different host each time and no two runs could be compared.
	for _, regions := range []map[string]string{cfg.Regions, primaryRegions} {
		for _, name := range sortedRegionNames(regions) {
			if u := regions[name]; u != "" && gatewayHostKey(u) != failedHost {
				return u
			}
		}
	}
	return ""
}

// sortedRegionNames returns the names in regions in a stable order.
func sortedRegionNames(regions map[string]string) []string {
	names := make([]string, 0, len(regions))
	for name := range regions {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// reregisterAcrossRegions re-elects a region and registers on it, moving on to the
// next-best region when a registration fails for a reason another region could
// satisfy, and starting over -- re-electing from a fresh region list -- once every one has
// failed. The backoff doubles to sameGatewayRetryCap and stays there (#2710).
//
// Returns false only when the failure is one no region can fix (refused), when ctx is
// cancelled because the client is stopping, or when there is no gateway at all to try.
// refused tells the first apart from the others, because it is reported differently: it is
// the user's to resolve, not an outage (#2342).
func reregisterAcrossRegions(ctx context.Context, cfg *config.ClientConfig, portMappings []client.PortMapping, sub string, addedHeaders map[string]string) (resp *client.RegisterResponse, ok bool, refused bool) {
	backoff := failoverRetryBackoff
	for attempt := 1; ctx.Err() == nil; attempt++ {
		cfg.Region = ""
		resolveServerURL(ctx, cfg, false)
		if ctx.Err() != nil {
			// Stopped during the election (#2719). Nothing was chosen, so there is nothing to
			// register with, and nothing to report: a stop is not an outage.
			return nil, false, false
		}
		if cfg.Region == "" && len(cfg.Regions) > 0 {
			// Nothing answered the probe, and resolveServerURL left cfg.ServerURL as the
			// discovery host excludeFailedRegion chose -- so the registration below went to
			// whichever gateway that happened to be, logged as region '' (#2677).
			electWithoutAQuickAnswer(ctx, cfg)
			if ctx.Err() != nil {
				return nil, false, false
			}
		}
		if cfg.ServerURL == "" {
			return nil, false, false
		}

		// AFTER resolveServerURL, which records probe/cache for the election it just ran, and
		// BEFORE the registration that reports it. Getting this order wrong is the whole bug:
		// a failover used to arrive at the gateway describing itself as an ordinary probe, so
		// the audit row was identical to a client that had just launched (#2086).
		client.RecordRegionSource(regionvocab.SourceFailover)

		regResp, failure := attemptRegistration(ctx, cfg, portMappings, sub, addedHeaders)
		if failure == nil {
			return regResp, true, false
		}
		if failure.stopped {
			return nil, false, false
		}

		// Loud for the first pass, then every tenth attempt, as reregisterSameGateway does: an
		// outage that lasts hours should leave evidence in the log without being all of it.
		if attempt <= failoverLoudAttempts || attempt%10 == 0 {
			slog.Info(fmt.Sprintf("[Warning] Registration on region '%s' failed (attempt %d): %v",
				cfg.Region, attempt, failure.err))
			for _, line := range failure.advice {
				slog.Info(line)
			}
		}

		if failure.terminal {
			// Another region would reject this identically.
			return nil, false, true
		}

		// Take this region out of the running and let the next pass elect a different
		// one. Without the cooldown, resolveServerURL would re-elect the same fastest
		// region every time and the retries would all hit the same broken gateway.
		cooldowns.exclude(cfg.ServerURL, regionFailoverCooldown)

		if attempt == failoverLoudAttempts {
			slog.Info(fmt.Sprintf("[Warning] No gateway has accepted the tunnel yet. Still retrying, at most every %s, "+
				"until one does or the client is stopped.", sameGatewayRetryCap))
		}

		select {
		case <-ctx.Done():
			return nil, false, false
		case <-time.After(jitterFailoverBackoff(backoff)):
		}
		backoff = nextFailoverBackoff(backoff)
	}
	return nil, false, false
}

// nextFailoverBackoff doubles the pause between failover attempts, up to sameGatewayRetryCap.
func nextFailoverBackoff(b time.Duration) time.Duration {
	if b *= 2; b > sameGatewayRetryCap {
		return sameGatewayRetryCap
	}
	return b
}

// jitterFailoverBackoff spreads a pause by up to 20% either way. Every client on a gateway loses
// it at the same instant, and with failover no longer giving up (#2710) identical schedules would
// keep them arriving at the next gateway together, round after round.
func jitterFailoverBackoff(b time.Duration) time.Duration {
	spread := int64(b) / 5
	if spread <= 0 {
		return b
	}
	return b - time.Duration(spread) + time.Duration(rand.Int64N(2*spread+1))
}

// sameGatewayRetryBackoff is the first pause between same-gateway re-registration attempts,
// doubled each time and capped at sameGatewayRetryCap. A variable so tests do not have to sit
// through real backoff, exactly as failoverRetryBackoff is.
var sameGatewayRetryBackoff = time.Second

// sameGatewayRetryCap bounds that backoff at two attempts a minute per client. A gateway being
// redeployed is the case this exists for, and it is about to be busy with every other client
// doing the same thing.
const sameGatewayRetryCap = 30 * time.Second

// reregisterSameGateway re-registers with the gateway the client is already on, retrying with
// exponential backoff until it succeeds, until the failure is one no retry can fix, or until
// the client is stopped.
//
// Unbounded attempts, because giving up means "stay offline until a human notices" (#1946).
// reregisterAcrossRegions is unbounded for the same reason since #2710; the difference between
// the two is that one re-elects a region each round and this one never does. This only ever runs
// for a client that has no other candidate (pinned with -server, or no region list), and it is
// only reachable on the branch where failover is impossible by construction.
//
// cfg.Region and cfg.ServerURL are never touched. This is a reconnect, not a failover.
func reregisterSameGateway(ctx context.Context, cfg *config.ClientConfig, portMappings []client.PortMapping, sub string, addedHeaders map[string]string) (*client.RegisterResponse, bool) {
	backoff := sameGatewayRetryBackoff
	for attempt := 1; ctx.Err() == nil; attempt++ {
		regResp, failure := attemptRegistration(ctx, cfg, portMappings, sub, addedHeaders)
		if failure == nil {
			return regResp, true
		}
		if failure.stopped {
			return nil, false
		}

		// Loud for the first few attempts, then every tenth. A gateway that stays down for an
		// hour should leave evidence in the log without being the only thing in it.
		if attempt <= 3 || attempt%10 == 0 {
			slog.Info(fmt.Sprintf("[Warning] Re-registration with '%s' failed (attempt %d): %v",
				cfg.ServerURL, attempt, failure.err))
			for _, line := range failure.advice {
				slog.Info(line)
			}
		}

		if failure.terminal {
			// A reservation, quota, consent or token problem. Retrying reproduces it forever, and
			// this client has nowhere else to take it.
			return nil, false
		}

		select {
		case <-ctx.Done():
			return nil, false
		case <-time.After(backoff):
		}
		if backoff < sameGatewayRetryCap {
			backoff *= 2
			if backoff > sameGatewayRetryCap {
				backoff = sameGatewayRetryCap
			}
		}
	}
	return nil, false
}

// registrationFailure describes why a registration attempt failed and whether trying
// a different region could possibly help.
type registrationFailure struct {
	err error
	// terminal marks a failure no region can satisfy -- a reservation or account-limit
	// problem the user has to resolve in the portal, or a token the gateway will not accept
	// (#2342). Retrying elsewhere just produces the same rejection from a different host.
	terminal bool
	// advice is the operator-facing guidance to print, if any.
	advice []string
	// stopped marks an attempt ended by the client being stopped, not by the gateway (#2714).
	// Callers return without reporting it: the gateway did not fail, and a warning with outage
	// advice is the last thing a user would read after pressing Ctrl+C.
	stopped bool
}

func (f *registrationFailure) Error() string { return f.err.Error() }

// stoppedFailure is the failure for an attempt the client's own stop ended, or overtook.
// registrationContext is ctx for a registration request, except that a stop ends it only after
// registrationStopGrace. Cancelled at once, the request still lands: the gateway's handler does
// not watch for the client hanging up, so it creates the lease, and the client -- holding only
// "context canceled" -- has no token to sign off. The release func must be called.
func registrationContext(ctx context.Context) (context.Context, context.CancelFunc) {
	reg, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stopWatch := context.AfterFunc(ctx, func() {
		time.AfterFunc(registrationStopGrace, cancel)
	})
	return reg, func() {
		stopWatch()
		cancel()
	}
}

func stoppedFailure(ctx context.Context) *registrationFailure {
	return &registrationFailure{err: fmt.Errorf("the client is stopping: %w", ctx.Err()), stopped: true}
}

// attemptRegistration performs the registration call and classifies any failure. It
// never exits the process; callers decide what a failure means in their context. The
// initial startup registration has nowhere to fall back to and treats everything as
// fatal, whereas failover and failback are recovery paths that must survive a
// transient error and keep trying -- see issue #1120.
func attemptRegistration(ctx context.Context, cfg *config.ClientConfig, portMappings []client.PortMapping, sub string, addedHeaders map[string]string) (*client.RegisterResponse, *registrationFailure) {
	clientOS := runtime.GOOS
	if client.IsDocker() {
		clientOS += " (Docker)"
	}
	// No token can never register: the gateway answers an empty one with the same 401 as a bad
	// one, so asking only spends a round trip to learn what is already known here (#2342).
	if cfg.AuthToken == "" {
		return nil, missingTokenFailure(cfg)
	}

	// Not ctx itself: a stop gives the request registrationStopGrace to finish, so a lease the
	// gateway is already creating comes back with a token that can be signed off (#2721).
	regCtx, release := registrationContext(ctx)
	defer release()
	regResp, err := registerTunnelFn(regCtx, cfg.ServerURL, cfg.AuthToken, sub, cfg.CustomDomain, portMappings, cfg.RateLimit, cfg.BasicAuth, addedHeaders, clientOS, cfg.Passcode, cfg.WhitelistIPs)
	if ctx.Err() != nil {
		// Whatever the gateway said, the client is stopping: a failure here is the cancelled
		// request, and a success arrived after the shutdown had already deregistered, so
		// carrying on with it would leave a lease the shutdown cannot see. So it is signed off
		// here instead of being left for the gateway's orphan sweep (#2721).
		if err == nil && regResp != nil {
			deregisterSessionFn(cfg.ServerURL, regResp.SessionToken)
		}
		return nil, stoppedFailure(ctx)
	}
	if err != nil {
		// Only the gateway's token refusal, not every 401. An edge relays central's edge-auth
		// refusals ("missing edge token", "invalid edge token") with the same status, and those
		// are an edge misconfigured mid-rotation -- another region can serve this user, and
		// their token is fine. Matching the message reveals nothing: it is the one string all
		// five token causes share.
		if regErr, ok := err.(*client.RegistrationError); ok && regErr.StatusCode == http.StatusUnauthorized && regErr.Message == gatewayTokenRefusal {
			return nil, unauthorizedFailure(cfg, err, portalURLForAdvice(cfg, regErr.PortalURL))
		}

		if regErr, ok := err.(*client.RegistrationError); ok && regErr.StatusCode == 403 {
			// A consent refusal is also a 403, but it is not a reservation or quota problem
			// and must not be reported as one -- the advice below would send the user
			// looking for a limit that is not the cause (#1707). Terminal all the same: no
			// other region will accept them either, since consent is per-user and held by
			// the control plane.
			if regErr.PolicyConsent != nil && regErr.PolicyConsent.Required {
				portalURL := regErr.PolicyConsent.PortalURL
				if portalURL == "" {
					portalURL = regErr.PortalURL
				}
				return nil, &registrationFailure{
					err:      err,
					terminal: true,
					advice: []string{
						"[Client] The Privacy Policy and Cookie Disclosure have changed and your acceptance is overdue.",
						"[Client] Accept the update in the User Portal to start tunnels again:",
						fmt.Sprintf("         👉 %s (Cmd/Ctrl+Click to open)\n", portalURL),
						"[Client] Tunnels already running are not affected.",
					},
				}
			}

			// A version refusal is also a 403, and is neither a consent problem nor a
			// reservation one (#1988). Terminal: every other region enforces the same floor,
			// so retrying elsewhere only produces the same refusal more slowly.
			if regErr.MinVersion != nil && regErr.MinVersion.Required {
				cmd := regErr.MinVersion.UpgradeCommand
				if cmd == "" {
					cmd = "lfr-tunnel -upgrade"
				}
				return nil, &registrationFailure{
					err:      err,
					terminal: true,
					advice: []string{
						fmt.Sprintf("[Client] This client (%s) is older than the minimum this gateway accepts (%s), and the upgrade period has ended.", regErr.MinVersion.ClientVersion, regErr.MinVersion.MinVersion),
						"[Client] Update it and start the tunnel again:",
						fmt.Sprintf("         👉 %s\n", cmd),
						"[Client] Tunnels already running are not affected.",
					},
				}
			}

			portalURL := portalURLForAdvice(cfg, regErr.PortalURL)
			return nil, &registrationFailure{
				err:      err,
				terminal: true,
				advice: []string{
					"[Client] Subdomain reservation or limit issue detected.",
					"[Client] Please visit the User Portal to resolve it:",
					fmt.Sprintf("         👉 %s (Cmd/Ctrl+Click to open)\n", portalURL),
				},
			}
		}

		// The gateway could not CHECK the token -- its token store failed -- which is neither a
		// refusal nor an outage (#2347). Retryable like any 5xx, but the generic 5xx advice below
		// ("offline or undergoing maintenance") would be wrong: the gateway answered.
		if regErr, ok := err.(*client.RegistrationError); ok && regErr.StatusCode == http.StatusServiceUnavailable && regErr.Message == gatewayTokenStoreUnavailable {
			return nil, &registrationFailure{
				err: err,
				advice: []string{
					"[Client] The gateway could not check your access token just now. Your token was not rejected and nothing needs changing;",
					"[Client] it will work again once the gateway recovers, usually within moments.",
				},
			}
		}

		// Another account holds the custom domain. Every gateway checks the same reservation, and
		// it lapses on a scale of days, so this is a refusal rather than something to retry every
		// 30s now that failover does not give up (#2710).
		if regErr, ok := err.(*client.RegistrationError); ok && regErr.StatusCode == http.StatusConflict &&
			(regErr.Message == gatewayDomainReservedByAnother || regErr.Message == gatewayDomainQuarantined) {
			return nil, &registrationFailure{
				err:      err,
				terminal: true,
				advice: []string{
					fmt.Sprintf("[Client] The custom domain '%s' is held by another account, so no gateway will accept it.", cfg.CustomDomain),
					"[Client] Choose a different domain, or ask an administrator to release it.",
				},
			}
		}

		errStr := err.Error()
		if strings.Contains(errStr, "registration request failed") ||
			strings.Contains(errStr, "gateway error (5") ||
			strings.Contains(errStr, "gateway returned status 5") {
			// A 5xx or transport error is the gateway's problem, not the user's, and
			// another region may well be healthy.
			return nil, &registrationFailure{
				err:    err,
				advice: append([]string{"[Client] Gateway appears to be offline or undergoing maintenance."}, statusPageAdvice()...),
			}
		}

		return nil, &registrationFailure{err: err}
	}

	if regResp.Warning != "" {
		slog.Info(fmt.Sprintf("\n[WARNING] %s\n\n", regResp.Warning))
	}
	warnTokenExpiryOnce(cfg, regResp, time.Now())
	return regResp, nil
}

// defaultTokenExpiryWarningDays is the window used when a gateway sends an expiry but no window.
// It matches the server's own default, config.DefaultTokenExpiryWarningDays.
const defaultTokenExpiryWarningDays = config.DefaultTokenExpiryWarningDays

// tokenExpiryWarned is the expiry most recently warned about, so a client that fails over or
// reconnects says it once per expiry date rather than on every registration. A new date -- the
// token replaced and a different one now expiring -- is warned about afresh.
var tokenExpiryWarned string

// warnTokenExpiryOnce prints tokenExpiryWarning's lines, once per expiry date per process.
//
// On every successful registration, not only at startup: a tunnel that runs for days and only
// ever reconnects is exactly the one whose token can come to the end of its life mid-session,
// and a reconnect is the only moment it hears from the gateway (#2344).
func warnTokenExpiryOnce(cfg *config.ClientConfig, resp *client.RegisterResponse, now time.Time) {
	lines := tokenExpiryWarning(cfg, resp, now)
	if len(lines) == 0 || resp.TokenExpiresAt == tokenExpiryWarned {
		return
	}
	tokenExpiryWarned = resp.TokenExpiresAt
	for _, line := range lines {
		slog.Info(line)
	}
}

// tokenExpiryWarning is what to tell the user when the token they registered with expires inside
// the gateway's warning window, or nothing. The remedy is chosen exactly as the 401 advice
// chooses it (#2342): `lfr-tunnel login` only where it actually replaces this token.
func tokenExpiryWarning(cfg *config.ClientConfig, resp *client.RegisterResponse, now time.Time) []string {
	if resp == nil || resp.TokenExpiresAt == "" {
		return nil
	}
	expires, err := time.Parse(time.RFC3339, resp.TokenExpiresAt)
	if err != nil {
		return nil
	}
	window := resp.TokenExpiryWarningDays
	if window <= 0 {
		window = defaultTokenExpiryWarningDays
	}
	remaining := expires.Sub(now)
	if remaining <= 0 || remaining > time.Duration(window)*24*time.Hour {
		return nil
	}

	lines := []string{
		fmt.Sprintf("[Warning] Your access token expires %s (%s). Tunnels started with it after that will be refused.",
			expiresIn(remaining), expires.Local().Format("2006-01-02 15:04 MST")),
		fmt.Sprintf("[Warning] The token was read from: %s", tokenSourceOrNone(cfg.TokenSource)),
	}
	if client.TokenPassedByLDM(cfg) {
		// LDM set the variable, not the user, and LDM's saved copy is what outranks login (#2671).
		lines = append(lines, client.LDMTokenAdvice("[Warning]")...)
	} else if loginReplacesToken(cfg.TokenSource) {
		lines = append(lines,
			"[Warning] Replace it before then:",
			fmt.Sprintf("         👉 %s", loginCommand),
		)
	} else {
		lines = append(lines,
			"[Warning] Create a new token in the User Portal and put it there in place of this one:",
			fmt.Sprintf("         👉 %s (Cmd/Ctrl+Click to open)\n", portalURLForAdvice(cfg, resp.PortalURL)),
		)
	}
	return lines
}

// expiresIn renders a remaining duration the way a person would say it.
func expiresIn(d time.Duration) string {
	switch days := int(d.Hours() / 24); {
	case days >= 2:
		return fmt.Sprintf("in %d days", days)
	case days == 1:
		return "in 1 day"
	default:
		switch hours := int(d.Hours()); {
		case hours >= 2:
			return fmt.Sprintf("in %d hours", hours)
		case hours == 1:
			return "in 1 hour"
		default:
			return "within the hour"
		}
	}
}

// loginCommand is the remedy both token failures point at. It writes ~/.lfr-tunnel/token, and
// nowhere else -- see TokenSourceDefaultFile for why that limits when it can be advised.
const loginCommand = "lfr-tunnel login"

// gatewayTokenRefusal is the body of the gateway's refusal of a user token -- the same for a
// missing, unknown, revoked or expired token and an unapproved account (validatePAT, and the
// isValidToken checks in handleRegister and handleEdgeRegister).
const gatewayTokenRefusal = "unauthorized"

// gatewayTokenStoreUnavailable is the message of the gateway's 503 when it could not look a token up
// at all (#2347). Held in step with the server's tokenStoreUnavailableMessage by
// TestGatewayTokenStoreMessageMatchesTheServer.
const gatewayTokenStoreUnavailable = "the gateway could not check your token just now; retry in a moment"

// gatewayDomainReservedByAnother and gatewayDomainQuarantined are the messages of the gateway's
// 409s for a custom domain another account holds (handleRegister). Held in step with the server
// by TestGatewayDomainRefusalsMatchTheServer.
const (
	gatewayDomainReservedByAnother = "Domain is reserved by another user"
	gatewayDomainQuarantined       = "Domain is currently in quarantine"
)

// unauthorizedFailure describes the gateway refusing the user's token (#2342).
//
// Terminal: user tokens are checked on central, and an edge relays that answer, so no region can
// accept a token another refused. Before this it was retried against every region and ended
// "Failover exhausted every candidate region" -- a credential problem reported as an outage --
// and a pinned client retried it forever.
//
// The advice is deliberately the same whatever the cause. The gateway folds a missing,
// unknown, revoked or expired token and an unapproved account into one 401 (validatePAT), so
// that nobody can use the answer to learn whether a token exists. Saying "expired" here would
// be a guess, and a guess that is sometimes right is no better than one that discloses. It
// names every cause instead, and adds only what this machine already knows: where the token
// came from, which decides what will actually replace it.
func unauthorizedFailure(cfg *config.ClientConfig, err error, portalURL string) *registrationFailure {
	advice := []string{
		"[Client] The gateway did not accept this access token. It may have expired or been revoked, or the account may not be active.",
		fmt.Sprintf("[Client] The token was read from: %s", tokenSourceOrNone(cfg.TokenSource)),
	}
	if client.TokenPassedByLDM(cfg) {
		// LDM set the variable, not the user, and LDM's saved copy is what outranks login (#2671).
		advice = append(advice, client.LDMTokenAdvice("[Client]")...)
	} else if loginReplacesToken(cfg.TokenSource) {
		advice = append(advice,
			"[Client] Sign in again to replace it:",
			fmt.Sprintf("         👉 %s", loginCommand),
			fmt.Sprintf("[Client] Or create a new token in the User Portal: %s (Cmd/Ctrl+Click to open)\n", portalURL),
		)
	} else {
		// Every other source outranks the file login writes, or points the client elsewhere,
		// so login would save a new token and this one would go on being used.
		advice = append(advice,
			"[Client] Create a new token in the User Portal and put it there in place of this one:",
			fmt.Sprintf("         👉 %s (Cmd/Ctrl+Click to open)\n", portalURL),
		)
	}
	return &registrationFailure{err: err, terminal: true, advice: advice}
}

// loginReplacesToken reports whether `lfr-tunnel login` would replace a token read from source.
// The rule is config.LoginReplacesToken, shared with `doctor` (#2593).
func loginReplacesToken(source string) bool {
	return config.LoginReplacesToken(source)
}

// missingTokenFailure is the refusal for a client with no token at all, decided without
// contacting the gateway (#2342). Terminal for the same reason a 401 is.
func missingTokenFailure(cfg *config.ClientConfig) *registrationFailure {
	advice := []string{"[Client] No access token was found, so registration was not attempted."}
	// Tested exactly as the loader tests it, untrimmed, so the two cannot disagree about whether
	// the default file was read.
	if path := os.Getenv("LFT_TOKEN_FILE"); path != "" {
		// LFT_TOKEN_FILE replaces the default path, so the file login writes is never read.
		advice = append(advice,
			fmt.Sprintf("[Client] LFT_TOKEN_FILE points at %s, which holds no token. Put one there, or unset LFT_TOKEN_FILE and run:", path),
			fmt.Sprintf("         👉 %s", loginCommand),
		)
	} else {
		advice = append(advice,
			"[Client] Sign in to get one:",
			fmt.Sprintf("         👉 %s", loginCommand),
		)
	}
	advice = append(advice, fmt.Sprintf("[Client] Or create a token in the User Portal and pass it with -token: %s (Cmd/Ctrl+Click to open)\n", portalURLForAdvice(cfg, "")))
	return &registrationFailure{
		err:      errors.New("no access token configured"),
		terminal: true,
		advice:   advice,
	}
}

// portalURLForAdvice is the portal link to print: the one the gateway reported, or a guess
// from the gateway URL when there was no response to report one.
func portalURLForAdvice(cfg *config.ClientConfig, reported string) string {
	if reported != "" {
		return reported
	}
	portalURL := strings.Replace(cfg.ServerURL, "tunnel.", "portal.", 1)
	if !strings.Contains(portalURL, "portal.") {
		portalURL = cfg.ServerURL + "/portal"
	}
	return portalURL
}

// performRegistrationHandshake registers and exits the process on any failure. Only
// correct for the initial registration at startup, where there is no established
// tunnel to preserve and nothing to fall back to.
//
// It returns the subdomain it registered with. That is sub, except when sub was only the
// machine's name and the gateway refused it as unreserved: then the user's one reserved
// subdomain is tried instead, or the advice says what to do (#2616).
func performRegistrationHandshake(cfg *config.ClientConfig, portMappings []client.PortMapping, sub string, addedHeaders map[string]string) (*client.RegisterResponse, string) {
	regResp, sub, failure := registerWithReservedFallback(cfg, portMappings, sub, addedHeaders)
	if failure != nil {
		slog.Info(fmt.Sprintf("[Error] Failed to register: %v\n", failure.err))
		for _, line := range failure.advice {
			slog.Info(line)
		}
		os.Exit(1)
	}
	return regResp, sub
}

func getPIDFilePath(subdomain string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(home, ".lfr-tunnel")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	return filepath.Join(dir, client.TunnelPIDFileName(subdomain)), nil
}

func writePID(subdomain string, pid int) error {
	path, err := getPIDFilePath(subdomain)
	if err != nil {
		return err
	}
	return os.WriteFile(path, []byte(strconv.Itoa(pid)), 0600)
}

func readPID(subdomain string) (int, error) {
	path, err := getPIDFilePath(subdomain)
	if err != nil {
		return 0, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	pidStr := strings.TrimSpace(string(data))
	return strconv.Atoi(pidStr)
}

func isPIDRunning(pid int) bool {
	return client.IsPIDRunning(pid)
}

// applyGatewayAccessControl copies the reservation's access control, as the GATEWAY holds it,
// onto the engine -- which is what the Inspector displays.
//
// Before this the engine carried cfg.Passcode, cfg.WhitelistIPs and a hardcoded "or": the local
// config file and a constant, describing the machine rather than the tunnel. A gateway that
// predates this sends nothing and the previous values stand, so an older gateway behaves exactly
// as it did.
//
// The passcode arrives as PasscodeMask when one is set, never the stored hash. Sending the mask
// back means "unchanged", so the panel can show that a passcode exists without ever holding it.
func applyGatewayAccessControl(engine *client.InterceptorEngine, resp *client.RegisterResponse) {
	if engine == nil || resp == nil {
		return
	}
	if resp.AccessMode == "" && resp.WhitelistIPs == "" && resp.Passcode == "" {
		return
	}
	engine.SetAccessControlFromGateway(resp.Passcode, resp.WhitelistIPs, resp.AccessMode)
}

func getActiveSubdomains() ([]string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(home, ".lfr-tunnel")
	files, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var subs []string
	for _, f := range files {
		if f.IsDir() {
			continue
		}
		// Same helper the writer and the upgrade path use, so all three agree by
		// construction rather than by three people spelling it the same way (#2128).
		if sub, ok := client.TunnelPIDFileSubdomain(f.Name()); ok {
			subs = append(subs, sub)
		}
	}
	return subs, nil
}

// recordBackgroundRefusal writes why a -background start was refused to the log the tunnel would
// have written, rotating the previous run's log aside first as handleBackground does, so the
// file a tray user opens says what happened rather than what happened last time. Best effort: the
// refusal is also printed, and a log that cannot be written must not mask it.
func recordBackgroundRefusal(sub string, cause error) {
	logPath, err := client.ClientLogPath(sub)
	if err != nil {
		return
	}
	if rerr := client.RotateFile(logPath, client.DefaultLogGenerations); rerr != nil {
		slog.Debug("could not rotate the previous log", "error", rerr)
	}
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return
	}
	if _, werr := fmt.Fprintf(f, "%s [Error] Not started: %v\n", time.Now().Format("2006/01/02 15:04:05"), cause); werr != nil {
		slog.Debug("could not record the refusal in the log", "error", werr)
	}
	if cerr := f.Close(); cerr != nil {
		slog.Debug("could not close the log", "error", cerr)
	}
}

func handleBackground(sub string) {
	isGUI := false
	var childArgs []string
	for _, arg := range os.Args[1:] {
		if arg == "-background" || arg == "--background" {
			continue
		}
		if arg == "-gui" || arg == "--gui" {
			isGUI = true
		}
		childArgs = append(childArgs, arg)
	}

	execPath, err := os.Executable()
	if err != nil {
		log.Fatalf("[Client] Failed to get executable path: %v\n", err)
	}

	if isGUI {
		cmd := osutil.BackgroundCommand(execPath, childArgs...)
		cmd.Dir = "."
		if err := cmd.Start(); err != nil {
			log.Fatalf("[Client] Failed to start GUI in background: %v\n", err)
		}
		fmt.Println("[Client] GUI started in background.")
		return
	}

	pid, err := readPID(sub)
	if err == nil && pid > 0 && isPIDRunning(pid) {
		log.Fatalf("[Client] A background tunnel for subdomain '%s' is already running (PID: %d). Stop it first using: lfr-tunnel -stop -subdomain %s\n", sub, pid, sub)
	}

	logPath, err := client.ClientLogPath(sub)
	if err != nil {
		log.Fatalf("[Client] Failed to resolve the log directory: %v\n", err)
	}

	// Rotated rather than truncated: this previously opened O_TRUNC, so every restart
	// destroyed the log of the run that had just ended -- the one worth reading after
	// an unexplained exit.
	//
	// Rotation is done separately from opening so that logFile stays a real *os.File.
	// os/exec passes an *os.File to the child as a file descriptor, but wraps any other
	// io.Writer in a pipe serviced by a goroutine in *this* process -- and this process
	// exits immediately after Start() for a detached background run, which would tear
	// the child's stdout down with it.
	if rerr := client.RotateFile(logPath, client.DefaultLogGenerations); rerr != nil {
		slog.Info(fmt.Sprintf("[Warning] Could not rotate the previous log: %v", rerr))
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		log.Fatalf("[Client] Failed to create log file: %v\n", err)
	}
	defer logFile.Close() //nolint:errcheck

	cmd := osutil.BackgroundCommand(execPath, childArgs...)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.Dir = "."

	if err := cmd.Start(); err != nil {
		log.Fatalf("[Client] Failed to start background process: %v\n", err)
	}

	if err := writePID(sub, cmd.Process.Pid); err != nil {
		slog.Info(fmt.Sprintf("[Warning] Failed to write PID file: %v\n", err))
	}

	// "(PID: n)" is parsed by the MCP server's start_tunnel (backgroundPIDPattern): keep it.
	slog.Info(fmt.Sprintf("[Client] Tunnel started in background for subdomain '%s' (PID: %d); waiting up to %s for the gateway to accept it...\n", sub, cmd.Process.Pid, backgroundRegistrationWait))

	// Wait for the gateway's answer rather than returning on spawn (#2573). Stdout and stderr are
	// real files, so Wait has no output to copy and returns as soon as the tunnel exits.
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	res := backgroundStart{
		pid:       cmd.Process.Pid,
		exited:    exited,
		findState: client.FindStateByPID,
		wait:      backgroundRegistrationWait,
		interval:  backgroundPollInterval,
	}.awaitRegistration()

	switch res.outcome {
	case backgroundRefused:
		removePIDFileIfOwned(sub, cmd.Process.Pid)
		reportBackgroundRefusal(os.Stderr, sub, logPath, res.exitErr)
		if cerr := logFile.Close(); cerr != nil {
			slog.Debug("could not close the log", "error", cerr)
		}
		os.Exit(1)
	case backgroundRegistered:
		// The tunnel may have registered under the user's reserved subdomain rather than the
		// machine's name it was started with (#2616). The PID file and the commands printed
		// below follow the name it actually holds, or -stop -subdomain <that name> finds nothing.
		if res.state != nil && res.state.Subdomain != "" && res.state.Subdomain != sub {
			if err := renamePIDFileIfOwned(sub, res.state.Subdomain, cmd.Process.Pid); err != nil {
				slog.Info(fmt.Sprintf("[Warning] Could not rename the PID file to '%s': %v\n", res.state.Subdomain, err))
			}
			slog.Info(fmt.Sprintf("[Client] Registered as '%s', your reserved subdomain: this machine's name '%s' is not one of your reservations.\n", res.state.Subdomain, sub))
			sub = res.state.Subdomain
		}
		for _, u := range res.state.PublicURLs {
			slog.Info(fmt.Sprintf("[Client] Registered: %s\n", u))
		}
	case backgroundPending:
		slog.Info(fmt.Sprintf("[Client] Not registered yet after %s; the tunnel keeps trying in the background. Check it with: lfr-tunnel -status -subdomain %s\n", backgroundRegistrationWait, sub))
	}
	slog.Info(fmt.Sprintf("[Client] Logs: %s\n", logPath))
	slog.Info(fmt.Sprintf("[Client] To stop this tunnel, run: lfr-tunnel -stop -subdomain %s\n", sub))
}

func handleStop(sub string, targetSpecific bool) {
	var subsToStop []string
	if targetSpecific {
		subsToStop = []string{sub}
	} else {
		var err error
		subsToStop, err = getActiveSubdomains()
		if err != nil {
			log.Fatalf("[Error] Failed to read active subdomains: %v\n", err)
		}
		if len(subsToStop) == 0 {
			slog.Info("[Client] No active background tunnels found.")
			return
		}
	}

	for _, s := range subsToStop {
		pid, err := readPID(s)
		if err != nil || pid <= 0 {
			if targetSpecific {
				slog.Info(fmt.Sprintf("[Client] No background tunnel is active for subdomain '%s'.\n", s))
			}
			continue
		}
		if !isPIDRunning(pid) {
			slog.Info(fmt.Sprintf("[Client] Stale PID file found for subdomain '%s'. Process %d is not running. Cleaning up...\n", s, pid))
			pidPath, _err := getPIDFilePath(s)
			_ = _err               //nolint:errcheck
			_ = os.Remove(pidPath) //nolint:errcheck
			client.DeleteState(s)
			continue
		}
		proc, err := os.FindProcess(pid)
		if err != nil {
			slog.Info(fmt.Sprintf("[Warning] Failed to find process for subdomain '%s': %v\n", s, err))
			continue
		}

		slog.Info(fmt.Sprintf("[Client] Stopping background tunnel for subdomain '%s' (PID: %d)...\n", s, pid))
		// Windows cannot send another process a Ctrl+C, so the tunnel is asked through its
		// stop-request file and given time to deregister (#2609). Elsewhere, SIGINT does it.
		budget := unixStopWait
		if lifecycleGOOS == goosWindowsName {
			budget = windowsStopWait
			if err := requestStop(s); err != nil {
				slog.Info(fmt.Sprintf("[Warning] Could not ask the tunnel to stop: %v\n", err))
			}
		} else if err := proc.Signal(syscall.SIGINT); err != nil {
			slog.Debug("could not signal the tunnel", "pid", pid, "error", err)
		}

		if !waitForExit(func() bool { return isPIDRunning(pid) }, budget, 200*time.Millisecond) {
			slog.Info(fmt.Sprintf("[Client] Process %d did not stop within %s. Force terminating...\n", pid, budget))
			if err := proc.Kill(); err != nil {
				slog.Info(fmt.Sprintf("[Warning] Could not terminate process %d: %v\n", pid, err))
			}
		}
		clearStopRequest(s)
		pidPath, _err := getPIDFilePath(s)
		_ = _err               //nolint:errcheck
		_ = os.Remove(pidPath) //nolint:errcheck
		client.DeleteState(s)
		slog.Info(fmt.Sprintf("[Client] Tunnel for subdomain '%s' stopped.\n", s))
	}

	stopTray()
}

// stopTray closes the menu-bar app, if one is running.
//
// -stop used to walk tunnel pid files only and never look at gui.pid, so a tray survived it and
// could not be closed from the CLI at all -- the only command that terminated it was --upgrade,
// which is not a reasonable way to ask (#2128). The pairing was backwards in both directions:
// -stop left the tray, --upgrade left the tunnel.
//
// "Stop" is read as "stop what this tool started". The tray is not useful without the tunnel it
// manages, and it does not respawn one on its own -- watchRunningState only refreshes the menu --
// so leaving it behind strands an icon with nothing behind it.
//
// Silent when there is no tray, and explicit when there is: a command that closes a window
// should say that it did.
func stopTray() {
	if !trayStopWanted(os.Getenv) {
		// The tray ran this -stop for its own Disconnect (#2621).
		return
	}
	path, err := trayPIDPath()
	if err != nil {
		slog.Info(fmt.Sprintf("[Warning] Could not resolve the %s's lock file: %v", trayName(), err))
		return
	}
	data, err := os.ReadFile(path)
	if err != nil {
		// No tray running, which is the common case and not worth a line.
		return
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		removeStaleTrayLock(path, "it does not contain a usable process id")
		return
	}
	if !isPIDRunning(pid) {
		removeStaleTrayLock(path, fmt.Sprintf("process %d is not running", pid))
		return
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		slog.Info(fmt.Sprintf("[Warning] Could not address the %s (PID %d): %v", trayName(), pid, err))
		return
	}

	slog.Info(fmt.Sprintf("[Client] Closing the %s (PID: %d)...", trayName(), pid))
	// The tray holds nothing to clean up on exit (it installs no signal handler), so on Windows,
	// where no signal can be sent, it is simply ended rather than waited on (#2609).
	if lifecycleGOOS != goosWindowsName {
		if err := proc.Signal(syscall.SIGINT); err != nil {
			slog.Debug("could not signal the tray", "pid", pid, "error", err)
		}
		waitForExit(func() bool { return isPIDRunning(pid) }, 2*time.Second, 100*time.Millisecond)
	}
	if isPIDRunning(pid) {
		if err := proc.Kill(); err != nil {
			slog.Info(fmt.Sprintf("[Warning] Could not close the %s: %v", trayName(), err))
			return
		}
	}
	removeStaleTrayLock(path, "")
}

// removeStaleTrayLock deletes the tray's lock file, saying why it was stale when it was.
//
// Reported rather than discarded: a lock file that cannot be removed makes the NEXT tray refuse
// to start, and a silent failure here surfaces much later as "the tray will not open".
func removeStaleTrayLock(path, because string) {
	if because != "" {
		slog.Info(fmt.Sprintf("[Client] Clearing the menu-bar app's lock file: %s.", because))
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		slog.Info(fmt.Sprintf("[Warning] Could not remove %s: %v -- the next tray may refuse to start", path, err))
	}
}

func handleStatus(sub string, targetSpecific bool) {
	var subsToCheck []string
	if targetSpecific {
		subsToCheck = []string{sub}
	} else {
		var err error
		subsToCheck, err = getActiveSubdomains()
		if err != nil {
			log.Fatalf("[Error] Failed to read active subdomains: %v\n", err)
		}
		if len(subsToCheck) == 0 {
			slog.Info("[Client] No active background tunnels found.")
			return
		}
	}

	for _, s := range subsToCheck {
		pid, err := readPID(s)
		if err != nil || pid <= 0 {
			if targetSpecific {
				slog.Info(fmt.Sprintf("[Client] No background tunnel is active for subdomain '%s'.\n", s))
			}
			continue
		}
		if isPIDRunning(pid) {
			slog.Info(fmt.Sprintf("[Client] Background tunnel for subdomain '%s' is active (PID: %d).\n", s, pid))
			slog.Info(fmt.Sprintf("[Client] Logs: %s\n", statusLogPath(s)))
		} else {
			slog.Info(fmt.Sprintf("[Client] No background tunnel is active for subdomain '%s' (found stale PID file). Cleaning up...\n", s))
			pidPath, _err := getPIDFilePath(s)
			_ = _err               //nolint:errcheck
			_ = os.Remove(pidPath) //nolint:errcheck
			client.DeleteState(s)
		}
	}
}

func handleStatusJSON(sub string, targetSpecific bool) {
	if targetSpecific {
		statePath, err := client.GetStateFilePath(sub)
		if err != nil {
			fmt.Println(`{"running":false}`)
			return
		}
		bytes, err := client.QueryStatusJSON(statePath, isPIDRunning)
		if err != nil {
			fmt.Println(`{"running":false}`)
			return
		}
		fmt.Println(string(bytes))
		return
	}

	// Global query: print aggregated status list
	subs, err := getActiveSubdomains()
	if err != nil || len(subs) == 0 {
		fmt.Println(`{"tunnels":[]}`)
		return
	}

	type Response struct {
		Tunnels []json.RawMessage `json:"tunnels"`
	}
	resp := Response{Tunnels: []json.RawMessage{}}

	for _, s := range subs {
		statePath, err := client.GetStateFilePath(s)
		if err != nil {
			continue
		}
		bytes, err := client.QueryStatusJSON(statePath, isPIDRunning)
		if err == nil {
			resp.Tunnels = append(resp.Tunnels, json.RawMessage(bytes))
		}
	}

	outputBytes, err := json.MarshalIndent(resp, "", "  ")
	if err != nil {
		fmt.Println(`{"tunnels":[]}`)
		return
	}
	fmt.Println(string(outputBytes))
}

type RegionCacheData struct {
	BestRegion string    `json:"best_region"`
	ServerURL  string    `json:"server_url"`
	Timestamp  time.Time `json:"timestamp"`
	// Provisional marks an election made while one or more advertised regions did not
	// answer. That choice is the best of what was reachable, not the best available, so
	// it expires quickly rather than pinning the client for a day (issue #1148).
	Provisional bool `json:"provisional,omitempty"`
	// Candidates is the set of gateways this election chose between, so a later run can tell
	// that the menu has changed (#1706).
	//
	// Without it the cache could only notice its own choice DISAPPEARING, never a better one
	// APPEARING -- so a client that elected the control plane while its nearest edge was
	// asleep kept using it after the edge returned: nothing had failed, and the cached region
	// was still on offer.
	//
	// Hosts rather than region names, because one gateway is advertised under several names
	// ('us' and 'edge-us') and a rename would otherwise read as a changed menu and re-probe
	// for no reason.
	Candidates []string `json:"candidates,omitempty"`
}

// candidateHosts reduces a region map to the sorted, deduplicated gateways it offers.
func candidateHosts(regions map[string]string) []string {
	seen := make(map[string]bool, len(regions))
	hosts := make([]string, 0, len(regions))
	for _, regionURL := range regions {
		host := gatewayHostKey(regionURL)
		if host == "" || seen[host] {
			continue
		}
		seen[host] = true
		hosts = append(hosts, host)
	}
	sort.Strings(hosts)
	return hosts
}

// sameCandidates reports whether two candidate sets offer the same gateways.
func sameCandidates(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// regionCacheTTL is how long a complete election is trusted.
//
// One hour, not the day it used to be (#1706). The probe this avoids runs every region
// concurrently with a 1.5s timeout and answers in well under a millisecond in practice, so the
// cache was saving a fraction of a second per client start -- during which the client is
// already making an HTTP round trip to /api/version anyway. Edge nodes cycle daily on an
// 08:00-00:00 local schedule, so a 24h window was near certain to span a sleep/wake and go on
// handing the user a gateway that was no longer the best one.
//
// This is a backstop now rather than the main mechanism: a changed candidate set invalidates
// the cache immediately, which covers the sleep/wake case exactly instead of waiting out a
// timer. The TTL still catches what that comparison cannot see, such as a path getting slower
// with the node list unchanged.
const regionCacheTTL = time.Hour

// provisionalRegionCacheTTL is how long an election made with regions missing is trusted.
// Short enough that a client started while an edge sat in its power-off window re-probes
// within the working day instead of staying on a distant region until tomorrow.
//
// It is consulted in resolveServerURL and nowhere else, so it has only ever applied to a client
// that STARTS inside the window -- a client already running when the edge wakes never re-reads it
// and was never helped by it, which is the case the comment above describes (#1937). Left as a
// startup backstop deliberately rather than turned into a running timer: the node-set signal now
// covers the running client, and it fires on the edge actually returning rather than 30 minutes
// later whether anything changed or not. A timer that re-probes on a schedule would re-elect
// clients for no reason on every tick where nothing had moved.
const provisionalRegionCacheTTL = 30 * time.Minute

func getRegionCachePath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(home, ".lfr-tunnel")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	return filepath.Join(dir, "region_cache.json"), nil
}

func loadRegionCache(current []string) *RegionCacheData {
	path, err := getRegionCachePath()
	if err != nil {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var cache RegionCacheData
	if err := json.Unmarshal(data, &cache); err != nil {
		return nil
	}
	ttl := regionCacheTTL
	if cache.Provisional {
		ttl = provisionalRegionCacheTTL
	}
	if time.Since(cache.Timestamp) > ttl {
		return nil
	}
	// A cache written before the set of gateways changed is answering a different question
	// from the one being asked now (#1706). An absent Candidates means a cache written by an
	// older client: fall back to the TTL alone rather than discarding it, so upgrading does
	// not force one needless re-probe on everybody.
	if len(cache.Candidates) > 0 && !sameCandidates(cache.Candidates, current) {
		return nil
	}
	return &cache
}

func saveRegionCache(bestRegion, serverURL string, provisional bool, candidates []string) {
	path, err := getRegionCachePath()
	if err != nil {
		return
	}
	cache := RegionCacheData{
		BestRegion:  bestRegion,
		ServerURL:   serverURL,
		Candidates:  candidates,
		Timestamp:   time.Now(),
		Provisional: provisional,
	}
	bytes, err := json.Marshal(cache)
	if err == nil {
		_ = os.WriteFile(path, bytes, 0600) //nolint:errcheck
	}
}

// Indirection seams for resolveServerURL's two side-effecting dependencies: a live
// HTTP call to the gateway, and a write to the user's real home directory. Tests
// swap these so region resolution can be exercised without production being reachable
// (or being mutated). Production always runs the real implementations.
var (
	fetchRemoteRegionsFn = fetchRemoteRegions
	saveRegionCacheFn    = saveRegionCache
	// registerTunnelFn lets a test place a stop exactly between the gateway's answer and the
	// check that follows it, which a real round trip can only do by racing (#2714).
	registerTunnelFn = client.RegisterTunnelContext
)

// regionFailoverCooldown is how long a region we have just failed away from stays out
// of the candidate set. It has to outlast the control plane's own lease cleanup sweep
// (documented at 10s in docs/architecture.md section 5), otherwise the edge can still
// be advertising a stale lease for this subdomain when we reconsider it.
// Also a var, for the same reason as plannedShutdownCooldown above (#1374): an end-to-end
// failover-then-failback test would otherwise spend 90 seconds of every CI run waiting for a
// timer whose behaviour is not what the test is trying to prove.
var regionFailoverCooldown = cooldownFromEnv("LFT_REGION_FAILOVER_COOLDOWN", 90*time.Second)

// cooldownFromEnv reads a test override, falling back to the production value. An unparseable
// value is ignored rather than fatal: a typo in a test harness must not change how the client
// behaves for a real user, and silently keeping the safe default is the conservative failure.
func cooldownFromEnv(key string, fallback time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return fallback
	}
	return d
}

// gatewayHostKey reduces a gateway URL to the host that identifies it, so aliases collapse
// onto one entry.
//
// The gateway advertises every region under more than one name -- 'central' and 'eu' are
// both https://tunnel.lfr-demo.se, 'in' and 'edge-in' are both the Mumbai edge. Keying
// anything on the region *name* therefore treats one gateway as several places: a cooldown
// on 'in' left 'edge-in' electable, and a failover from 'in' to 'eu' and then to 'central'
// looked like two moves while never leaving the same host (issue #1166).
func gatewayHostKey(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(strings.TrimRight(trimmed, "/"))
	if err != nil || u.Hostname() == "" {
		return strings.ToLower(trimmed)
	}

	host := strings.ToLower(u.Hostname())
	// The port is part of the identity: two gateways can share a hostname and differ
	// only by port, which is the normal shape for local and test deployments. A default
	// port is dropped so https://x and https://x:443 are recognised as one gateway.
	port := u.Port()
	if port == "" || (u.Scheme == "https" && port == "443") || (u.Scheme == "http" && port == "80") {
		return host
	}
	return host + ":" + port
}

// cooldowns records gateways that recently failed, keyed by host. Exclusion cannot be done
// by deleting from cfg.Regions, because resolveServerURL refreshes that map from the
// gateway on every call and would restore the entry -- see issue #1121.
var cooldowns = &regionCooldowns{until: make(map[string]time.Time)}

type regionCooldowns struct {
	mu    sync.Mutex
	until map[string]time.Time
}

// exclude puts the gateway at serverURL into cooldown for d, covering every region name
// that resolves to it.
func (c *regionCooldowns) exclude(serverURL string, d time.Duration) {
	host := gatewayHostKey(serverURL)
	if host == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.until[host] = time.Now().Add(d)
}

// coolingDown reports whether a gateway is still being held out of the candidate set, and for
// how much longer.
//
// Failover set cooldowns from the start; failback never consulted them, so a client moved off
// its primary by a shutdown warning was dragged straight back the moment that gateway answered
// (#1310). For a scheduled stop the node is genuinely powered off, so the probe failed for
// hours and the hour-long plannedShutdownCooldown looked like it was doing the work -- it was
// not, the node being down was. A drain (#1303) brings the gateway back in seconds, and the
// return trip costs a re-registration and a chisel reconnect: exactly the interruption the
// drain exists to avoid.
//
// Expired entries are left for filter() to reap rather than deleted here, so this stays a
// read and can be called from the probe loop without contending on writes.
func (c *regionCooldowns) coolingDown(serverURL string) (bool, time.Duration) {
	host := gatewayHostKey(serverURL)
	if host == "" {
		return false, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	deadline, ok := c.until[host]
	if !ok {
		return false, 0
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return false, 0
	}
	return true, remaining
}

// clear drops any cooldown on a gateway, used once we are successfully connected to it
// again so a later failure starts from a clean slate.
func (c *regionCooldowns) clear(serverURL string) {
	host := gatewayHostKey(serverURL)
	if host == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.until, host)
}

// filter returns regions whose gateway is still in cooldown removed. If that would leave
// nothing to connect to, the original map is returned unchanged: retrying a gateway that
// recently failed is strictly better than having none at all.
func (c *regionCooldowns) filter(regions map[string]string) map[string]string {
	if len(regions) == 0 {
		return regions
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	now := time.Now()
	out := make(map[string]string, len(regions))
	for name, regionURL := range regions {
		host := gatewayHostKey(regionURL)
		if deadline, ok := c.until[host]; ok {
			if now.Before(deadline) {
				continue
			}
			delete(c.until, host)
		}
		out[name] = regionURL
	}
	if len(out) == 0 {
		return regions
	}
	return out
}

// firstNonEmpty returns the first value that isn't blank, which is how every client
// setting picks between flag, environment variable and config file.
func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// statusPageAdvice returns the "check the status page" lines, or nothing at all when this
// build has no status page configured (#1188).
//
// Pointing someone at a status page for an unrelated service while they debug their own
// outage is worse than staying quiet, so a build with no DefaultStatusPageURL simply omits
// the suggestion rather than printing a bare arrow.
func statusPageAdvice() []string {
	if config.DefaultStatusPageURL == "" {
		return nil
	}
	return []string{
		"[Client] Check the service status page for active outages:",
		fmt.Sprintf("         👉 %s (Cmd/Ctrl+Click to open)", config.DefaultStatusPageURL),
	}
}

// startupFacts records HOW the client reached its configuration, not just what it reached.
//
// The value alone is not diagnosable (#1693): "gateway https://tunnel.lfr-demo.se" reads the
// same whether the user chose it, a cached election chose it, or it is a compiled-in fallback
// nobody intended -- and those three took several rounds of questions to tell apart when a US
// user was stranded on the control plane.
type startupFacts struct {
	regionSource string // how the gateway was chosen, in words
	pinnedBy     string // the mechanism that pinned it, or "" when not pinned
	advertised   int    // regions the gateway offered
	unavailable  []string
	portSource   string
	// portOrigin is portSource in the few words the TUI has room for ("from -ports").
	portOrigin string
	// liferayPort is the local port identified as the Liferay portal, or 0 (#2560).
	liferayPort int
	// liferayWeak is true when liferayPort rests only on the workspace-folder guess (#2571).
	liferayWeak bool
	// liferayCandidates are the local ports asked for their Liferay-Portal header (#2571).
	liferayCandidates []int
	// preserveHostSource names the flag that set preserve_host, when one did.
	preserveHostSource string
}

var facts startupFacts

// resolveServerURL fetches the region list and elects the gateway to use: the cached election,
// the region asked for, or a fresh latency probe.
//
// A cancelled ctx decides nothing (#2719): no election, no log of unreachable regions, no region
// source and no cache write. A probe cut short by a stop looks exactly like "nothing answered",
// and treating it as one would leave a provisional election built from half a measurement.
func resolveServerURL(ctx context.Context, cfg *config.ClientConfig, isExplicitServer bool) {
	if *refreshRegion {
		if path, err := getRegionCachePath(); err == nil {
			_ = os.Remove(path) //nolint:errcheck
		}
	}

	fetchRemoteRegionsFn(ctx, cfg)
	if ctx.Err() != nil {
		return
	}

	// Applied after the refresh, not before: fetchRemoteRegions replaces cfg.Regions
	// wholesale, so anything removed beforehand comes straight back.
	cfg.Regions = cooldowns.filter(cfg.Regions)

	if cfg.Region == "" {
		if !isExplicitServer && len(cfg.Regions) > 0 {
			if !*refreshRegion {
				if cached := loadRegionCache(candidateHosts(cfg.Regions)); cached != nil && cached.BestRegion != "" {
					if url, ok := cfg.Regions[cached.BestRegion]; ok {
						cfg.Region = cached.BestRegion
						cfg.ServerURL = url
						ttl := regionCacheTTL
						if cached.Provisional {
							ttl = provisionalRegionCacheTTL
						}
						slog.Info(fmt.Sprintf("[Client] Using cached best region: '%s' -> %s (cached for %s, use -refresh-region to re-probe)", cfg.Region, cfg.ServerURL, ttl))
						facts.regionSource = fmt.Sprintf("cached election (valid for %s, -refresh-region re-probes)", ttl)
						client.RecordRegionSource(regionvocab.SourceCache)
						return
					}
				}
			}

			slog.Info(fmt.Sprintf("[Client] No region specified. Performing latency auto-probing across %d regions...", len(cfg.Regions)))
			missing := missingRegionNames(cfg.Regions, cfg.RegionsUnavailable)
			bestRegion, unreachable := probeFastestRegion(ctx, cfg.Regions)
			if ctx.Err() != nil {
				return
			}
			if bestRegion != "" {
				cfg.Region = bestRegion
				cfg.ServerURL = cfg.Regions[bestRegion]
				absent := append(append([]string{}, unreachable...), missing...)
				sort.Strings(absent)
				facts.regionSource = "fresh latency probe"
				client.RecordRegionSource(regionvocab.SourceProbe)
				facts.advertised = len(cfg.Regions)
				facts.unavailable = absent
				saveRegionCacheFn(bestRegion, cfg.ServerURL, len(absent) > 0, candidateHosts(cfg.Regions))
				if len(absent) > 0 {
					slog.Info(fmt.Sprintf("[Client] Auto-detected best reachable region: '%s' -> %s. %d region(s) are currently unavailable (%s), so this choice is provisional and is re-probed within %s.",
						bestRegion, cfg.ServerURL, len(absent), strings.Join(absent, ", "), provisionalRegionCacheTTL))
				} else {
					slog.Info(fmt.Sprintf("[Client] Auto-detected best region: '%s' -> %s (cached for %s)", bestRegion, cfg.ServerURL, regionCacheTTL))
				}
			}
		}
		return
	}

	regionLower := strings.TrimSpace(strings.ToLower(cfg.Region))
	if url, ok := cfg.Regions[regionLower]; ok {
		cfg.ServerURL = url
		facts.regionSource = "named explicitly (-prefer-region), no latency probe"
		client.RecordRegionSource(regionvocab.SourceExplicitRegion)
		facts.advertised = len(cfg.Regions)
		slog.Info(fmt.Sprintf("[Client] Selected region '%s' -> %s", regionLower, url))
	} else {
		if len(cfg.Regions) > 0 {
			slog.Info(fmt.Sprintf("[Client] Specified region '%s' is currently unavailable or offline. Performing latency auto-probing across %d active regions...", regionLower, len(cfg.Regions)))
			missing := missingRegionNames(cfg.Regions, cfg.RegionsUnavailable)
			bestRegion, unreachable := probeFastestRegion(ctx, cfg.Regions)
			if ctx.Err() != nil {
				return
			}
			if bestRegion != "" {
				cfg.Region = bestRegion
				cfg.ServerURL = cfg.Regions[bestRegion]
				// The region the user actually asked for is itself one of the absent ones, so
				// this election is provisional for the same reason (#1690) -- without it, asking
				// for a sleeping edge by name pinned the client to the fallback for 24h.
				facts.regionSource = fmt.Sprintf("requested region %q unavailable, re-probed", regionLower)
				// A probe DID run here, whatever was asked for first.
				client.RecordRegionSource(regionvocab.SourceProbe)
				facts.advertised = len(cfg.Regions)
				facts.unavailable = append(append([]string{}, unreachable...), missing...)
				saveRegionCacheFn(bestRegion, cfg.ServerURL, len(unreachable) > 0 || len(missing) > 0, candidateHosts(cfg.Regions))
				slog.Info(fmt.Sprintf("[Client] Auto-selected next best online region: '%s' -> %s", bestRegion, cfg.ServerURL))
				return
			}
		}
		slog.Info(fmt.Sprintf("[Client] Warning: Region '%s' unavailable and no active edge nodes found. Using default server URL: %s", regionLower, cfg.ServerURL))
	}
}

func fetchRemoteRegions(ctx context.Context, cfg *config.ClientConfig) {
	client := &http.Client{
		Timeout: 2 * time.Second,
	}
	apiURL := strings.TrimRight(cfg.ServerURL, "/") + "/api/version"
	// ctx so a stop during a failover's fetch is honoured at once rather than after the 2s
	// timeout (#2719); the timeout stays as the upper bound.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return
	}
	resp, err := client.Do(req)
	if err != nil {
		return // Silently fall back to built-in defaults
	}
	defer func() {
		_ = resp.Body.Close() //nolint:errcheck
	}()

	if resp.StatusCode == http.StatusOK {
		var payload struct {
			Regions            map[string]string `json:"regions"`
			RegionsUnavailable map[string]string `json:"regions_unavailable"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&payload); err == nil && len(payload.Regions) > 0 {
			cfg.Regions = payload.Regions
			// Assigned unconditionally, including when empty: a stale set left over from an
			// earlier fetch would keep re-probing every 30 minutes after the edge returned.
			cfg.RegionsUnavailable = payload.RegionsUnavailable
		}
	}
}

// missingRegionNames names the gateways the server knows about but which are currently down,
// so an election made without them can be recognised as incomplete (#1690).
//
// Deduped by host and filtered against the regions that ARE up, because the same gateway is
// advertised under several names ('edge-us' and 'us'). Counting names rather than hosts would
// report one sleeping edge as two missing regions, and a name that also serves a live region
// is not missing at all.
func missingRegionNames(available, unavailable map[string]string) []string {
	if len(unavailable) == 0 {
		return nil
	}
	upHosts := make(map[string]bool, len(available))
	for _, regionURL := range available {
		if host := gatewayHostKey(regionURL); host != "" {
			upHosts[host] = true
		}
	}
	var names []string
	for name, regionURL := range dedupeRegionsByHost(unavailable) {
		host := gatewayHostKey(regionURL)
		if host == "" || upHosts[host] {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// dedupeRegionsByHost collapses region names that resolve to the same gateway, keeping one
// name per host.
//
// Which name survives is user-visible -- it becomes the region shown in the TUI and written
// to the state file -- so the choice is deliberate rather than map-order luck: prefer the
// shorter name, and the alphabetically earlier one to break ties.
//
// That keeps 'in' over 'edge-in', and 'eu' over 'central'. This comment previously claimed the
// rule "keeps the familiar 'in' and 'central'", which is wrong in its second half -- 'central'
// is SEVEN characters and 'eu' is two, so the rule discards 'central'. That mistake was not
// only in the prose: pkg/db then mapped central's node_id to "central", matched no probed
// region, and the node placement report read 0% closest (#1919).
//
// The rule lives in pkg/regionvocab now so the analytics can apply the same one without
// importing this main package.
func dedupeRegionsByHost(regions map[string]string) map[string]string {
	if len(regions) < 2 {
		return regions
	}
	best := make(map[string]string, len(regions)) // host -> chosen name
	for name, regionURL := range regions {
		host := gatewayHostKey(regionURL)
		if host == "" {
			continue
		}
		current, seen := best[host]
		if !seen || len(name) < len(current) || (len(name) == len(current) && name < current) {
			best[host] = name
		}
	}

	out := make(map[string]string, len(best))
	for _, name := range best {
		out[name] = regions[name]
	}
	return out
}

// probeFastestRegion elects the lowest-RTT region and reports which regions did not
// answer at all. The unreachable list matters: an election made while some regions were
// down is provisional, and caching it for the full 24h strands the client on a worse
// region long after the better one returns (issue #1148).
// newProbeTransport builds a transport used only for latency probing (#1947).
//
// Three properties, each load-bearing:
//
//   - DisableKeepAlives, so no probe can reuse a connection another request left warm.
//   - A private TLSClientConfig with its own ClientSessionCache, because session RESUMPTION
//     would reintroduce the same asymmetry one layer down: a host the process has already
//     negotiated with completes its handshake in fewer round trips than one it has not.
//     Go's default cache is shared, so leaving this nil would leave half the bug in place.
//   - A fresh transport per call, so nothing accumulates across elections. A client that
//     re-elects on failover must measure the candidates as they are now, not as they were.
//
// Deliberately NOT a package-level var: a shared instance is exactly what went wrong.
func newProbeTransport() *http.Transport {
	return newProbeTransportWithin(regionProbeTimeout)
}

// newProbeTransportWithin is newProbeTransport with the handshake bounded by timeout, for the
// slower second probe a failover runs when the first one heard nothing (#2677).
func newProbeTransportWithin(timeout time.Duration) *http.Transport {
	return &http.Transport{
		DisableKeepAlives: true,
		// Sized for one probe round: a handful of concurrent hosts, none reused.
		MaxIdleConns:        0,
		IdleConnTimeout:     time.Second,
		TLSHandshakeTimeout: timeout,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
			// Not shared with any other transport, so resumption cannot favour a host
			// this process has already spoken to.
			ClientSessionCache: tls.NewLRUClientSessionCache(0),
		},
	}
}

func probeFastestRegion(ctx context.Context, regions map[string]string) (string, []string) {
	rtts, unreachable := probeRegionLatencies(ctx, regions)
	if ctx.Err() != nil {
		// Stopped, not unreachable: reporting every gateway as down would be a false alarm.
		return "", nil
	}
	reportProbeResults(rtts, unreachable)
	return fastestRegion(rtts), unreachable
}

// probeRegionLatencies measures every advertised gateway and returns the round trips it got,
// keyed by region name, plus the names that did not answer.
//
// Split out of probeFastestRegion so the mid-session re-election (#1937) measures with exactly
// this code rather than a second copy of it. A copy would have to be told about #1947's
// dedicated transport, #1166's per-host dedupe and #1165's carry-a-session check separately,
// and each of those was a real defect found in production.
func probeRegionLatencies(ctx context.Context, regions map[string]string) (map[string]time.Duration, []string) {
	return probeRegionLatenciesWithin(ctx, regions, regionProbeTimeout)
}

// probeRegionLatenciesWithin is probeRegionLatencies with each probe bounded by timeout. Every
// measurement that got an answer is remembered as this session's ranking (#2677), so a later
// failover that hears nothing at all can still fall back on something measured.
//
// A measurement cut short by ctx returns nothing and is not remembered (#2719): the gateways
// that had not answered yet were not slow, they were never given the chance.
func probeRegionLatenciesWithin(ctx context.Context, regions map[string]string, timeout time.Duration) (map[string]time.Duration, []string) {
	rtts, unreachable := measureRegionLatencies(ctx, regions, timeout)
	if ctx.Err() != nil {
		return nil, nil
	}
	if len(rtts) > 0 {
		lastProbeRanking.record(rtts)
	}
	return rtts, unreachable
}

func measureRegionLatencies(ctx context.Context, regions map[string]string, timeout time.Duration) (map[string]time.Duration, []string) {
	// One probe per gateway, not per name. The gateway advertises each region twice
	// ('in' and 'edge-in' are the same host), so probing by name doubled the health
	// requests and ranked a host against itself on RTT noise (issue #1166).
	regions = dedupeRegionsByHost(regions)

	type probeResult struct {
		region string
		rtt    time.Duration
	}
	ch := make(chan probeResult, len(regions))
	// Named to leave the imported client package reachable inside the probe goroutine.
	probeClient := &http.Client{
		Timeout: timeout,
		// Its OWN transport, never http.DefaultTransport (#1947).
		//
		// This is the whole defect. A zero Transport means DefaultTransport, which is
		// shared process-wide and pools idle connections for 90 seconds. resolveServerURL
		// calls fetchRemoteRegions IMMEDIATELY BEFORE this, fetching /api/version from the
		// gateway the client is already using -- so that gateway entered its own election
		// with a live, pooled, TLS-established connection while every rival paid a fresh
		// TCP and TLS handshake.
		//
		// The incumbent was therefore timed at roughly one round trip and its rivals at
		// three. Measured against a real user in Orlando: Ireland reported 133ms when a
		// cold request to it costs ~480ms, while Ohio -- four times closer -- reported
		// 237ms against a true 160ms. The election inverted, and because every client
		// fetches /api/version from the same default gateway first, central won nearly
		// every election fleet-wide.
		//
		// DisableKeepAlives makes each probe open and close its own connection, so the
		// comparison is between equals. It costs a handshake per probe per start, which is
		// the price of the measurement meaning anything.
		Transport: newProbeTransportWithin(timeout),
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	var wg sync.WaitGroup
	for reg, u := range regions {
		wg.Add(1)
		go func(r, targetURL string) {
			defer wg.Done()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL+"/api/healthz", nil)
			if err != nil {
				return
			}
			start := time.Now()
			resp, err := probeClient.Do(req)
			if err == nil {
				body, _ := io.ReadAll(io.LimitReader(resp.Body, 512)) //nolint:errcheck
				_ = resp.Body.Close()                                 //nolint:errcheck
				// A 200 alone is not enough: an edge that cannot reach central still
				// answers healthz but will evict any session that lands there. Electing
				// on the status code is how a client ends up on an edge that throws it
				// off five seconds later (issue #1165).
				if client.GatewayCanCarrySession(resp.StatusCode, body) {
					ch <- probeResult{region: r, rtt: time.Since(start)}
				}
			}
		}(reg, u)
	}

	wg.Wait()
	close(ch)

	rtts := make(map[string]time.Duration, len(regions))
	for res := range ch {
		rtts[res.region] = res.rtt
	}

	var unreachable []string
	for reg := range regions {
		if _, answered := rtts[reg]; !answered {
			unreachable = append(unreachable, reg)
		}
	}
	sort.Strings(unreachable)

	return rtts, unreachable
}

// reportProbeResults prints the measurement and hands it to the registration path.
//
// Keep the whole measurement, not just the winner (#1151). Every one of these numbers was
// paid for and thrown away, and together they are the best evidence there is for whether a
// region needs an edge -- better than geography, which cannot see a VPN or a tethered
// phone.
func reportProbeResults(rtts map[string]time.Duration, unreachable []string) {
	if len(rtts) == 0 && len(unreachable) == 0 {
		return
	}

	// Fastest first, and by name where two are identical: map order is random, so without
	// this the same measurement prints in a different order every run and no two log lines
	// from two clients can be compared.
	ranked := make([]string, 0, len(rtts))
	for reg := range rtts {
		ranked = append(ranked, reg)
	}
	sort.Slice(ranked, func(i, j int) bool {
		if rtts[ranked[i]] != rtts[ranked[j]] {
			return rtts[ranked[i]] < rtts[ranked[j]]
		}
		return ranked[i] < ranked[j]
	})

	fmt.Println("[Client] Region latency probe results:")
	probes := make([]client.RegionProbe, 0, len(ranked)+len(unreachable))
	for _, reg := range ranked {
		fmt.Printf("  - %s: %v\n", reg, rtts[reg])
		probes = append(probes, client.RegionProbe{
			Region: reg,
			RTTMs:  int(rtts[reg].Milliseconds()),
		})
	}
	for _, reg := range unreachable {
		fmt.Printf("  - %s: no response\n", reg)
		probes = append(probes, client.RegionProbe{Region: reg, Unreachable: true})
	}
	reportRegionProbes(probes)
}

// fastestRegion returns the name with the lowest round trip, or "" when nothing answered.
//
// Ties break on the name so the result is a function of the measurement alone. It used to
// depend on which goroutine finished first, which made a tie unreproducible.
func fastestRegion(rtts map[string]time.Duration) string {
	best := ""
	for reg, rtt := range rtts {
		if best == "" || rtt < rtts[best] || (rtt == rtts[best] && reg < best) {
			best = reg
		}
	}
	return best
}

// reportRegionProbes hands the measurement to the registration path, unless the user has turned
// reporting off.
//
// The opt-out is read from the environment rather than threaded through probeFastestRegion,
// because the probe runs from several call sites and none of them should have to remember this.
// Config file and environment both work: LFT_DISABLE_LATENCY_REPORT for a one-off,
// disable_latency_report in the config for a permanent choice.
func reportRegionProbes(probes []client.RegionProbe) {
	if latencyReportDisabled() {
		return
	}
	client.RecordRegionProbes(probes)
}

func latencyReportDisabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("LFT_DISABLE_LATENCY_REPORT"))) {
	case "1", "true", "yes":
		return true
	}
	return latencyReportDisabledByConfig
}

// latencyReportDisabledByConfig mirrors the config file's disable_latency_report, set once the
// config is loaded. A plain variable rather than a lookup because the probe runs before the
// client package has anything to ask.
var latencyReportDisabledByConfig bool

func rewriteRemotes(regResp *client.RegisterResponse, portMap map[int]int) {
	for idx, remote := range regResp.Remotes {
		parts := strings.Split(remote, ":")
		if len(parts) >= 4 {
			lastPart := parts[len(parts)-1]
			if targetP, err := strconv.Atoi(lastPart); err == nil {
				if intP, exists := portMap[targetP]; exists {
					parts[len(parts)-1] = strconv.Itoa(intP)
					regResp.Remotes[idx] = strings.Join(parts, ":")
				}
			}
		}
	}
}

func printAndCollectPublicURLs(cfg *config.ClientConfig, regResp *client.RegisterResponse, portMappings []client.PortMapping, subHost string) []string {
	var publicURLs []string
	slog.Info("[Client] Registration successful! Your public tunnel URLs are:")
	for _, domain := range regResp.Domains {
		for _, pm := range portMappings {
			var urlStr string
			if subHost == "" {
				if pm.NameSuffix == "" {
					urlStr = fmt.Sprintf("https://%s", domain)
				} else {
					cleanSuffix := strings.TrimPrefix(pm.NameSuffix, "-")
					urlStr = fmt.Sprintf("https://%s.%s", cleanSuffix, domain)
				}
			} else {
				var fullSubdomain string
				if pm.NameSuffix == "" {
					fullSubdomain = subHost
				} else {
					fullSubdomain = fmt.Sprintf("%s-%s", subHost, pm.NameSuffix)
				}
				urlStr = fmt.Sprintf("https://%s.%s", fullSubdomain, domain)
			}
			publicURLs = append(publicURLs, urlStr)
			slog.Info(fmt.Sprintf("  %s -> local port %d", urlStr, pm.LocalPort))
		}
	}
	return publicURLs
}

// pinnedBy names the mechanism that pinned the client, or "" when nothing did.
//
// Named rather than reported as a boolean because the three mechanisms are not equivalent
// (#1691): -server and the environment variables pin, disabling region election and failover,
// while server_url: in the config file does not. "pinned: yes" would not have been enough to
// tell a US user why they never left the control plane.
func pinnedBy(serverFlag string) string {
	if serverFlag != "" {
		return "-pin flag"
	}
	for _, name := range pinEnvVars {
		if os.Getenv(name) != "" {
			return name + " environment variable"
		}
	}
	return ""
}

// logStartupConfiguration prints, once, what the client is actually running with (#1693).
//
// The point is to make a support conversation start from fact instead of from asking someone
// what they typed. Every line reports the SOURCE of a value as well as the value, because the
// value alone does not distinguish a deliberate choice from a fallback -- and that distinction
// is what took several rounds of questions when a US user was stranded on the control plane.
//
// Safe to paste. It deliberately contains no token and nothing derived from one: the config
// file holds a PAT, and being pasted into Slack is the whole purpose of this block.
func logStartupConfiguration(cfg *config.ClientConfig, mappings []client.PortMapping) {
	compiled := config.DefaultServerURL
	if compiled == "" {
		// The condition that forced every user onto -server, and so pinned them (#1692).
		// Worth stating outright rather than leaving as an absence to be inferred.
		compiled = "none compiled in"
	}

	region := cfg.Region
	if region == "" {
		region = "none"
	}
	source := facts.regionSource
	if source == "" {
		source = "gateway used as given, no election"
	}

	pinned := "no"
	if facts.pinnedBy != "" {
		pinned = fmt.Sprintf("yes, by %s -- region election and failover are OFF", facts.pinnedBy)
	}

	ports := make([]string, 0, len(mappings))
	for _, m := range mappings {
		ports = append(ports, strconv.Itoa(m.LocalPort))
	}
	portList := strings.Join(ports, ", ")
	if portList == "" {
		portList = "none"
	}

	configFile := *configPath
	if configFile == "" {
		configFile = "default location"
	}

	lines := []string{
		"[Client] Configuration:",
		fmt.Sprintf("  version        %s (default gateway: %s)", config.Version, compiled),
		fmt.Sprintf("  gateway        %s  (region: %s)", cfg.ServerURL, region),
		fmt.Sprintf("  region source  %s", source),
		fmt.Sprintf("  pinned         %s", pinned),
		fmt.Sprintf("  ports          %s%s", portList, facts.portSource),
		fmt.Sprintf("  preserve_host  %s", preserveHostSummary(cfg)),
		fmt.Sprintf("  subdomain      %s", subdomainSummary(cfg.Subdomain, implicitSubdomain)),
		fmt.Sprintf("  config file    %s", configFile),
		// The source, never the value (#1758). Which of five places supplied the token is
		// the question behind "it says I am not authenticated", and it is answerable from
		// here without anyone being asked to reveal anything.
		fmt.Sprintf("  token from     %s", tokenSourceOrNone(cfg.TokenSource)),
	}
	if facts.advertised > 0 {
		lines = append(lines, fmt.Sprintf("  regions        %d advertised", facts.advertised))
	}
	if len(facts.unavailable) > 0 {
		// The gateway now reports edges it knows about but cannot reach (#1690). Naming them
		// explains a worse-than-expected route without anyone having to ask.
		lines = append(lines, fmt.Sprintf("  unavailable    %s", strings.Join(facts.unavailable, ", ")))
	}

	for _, line := range lines {
		slog.Info(line)
	}
}

// tokenSourceOrNone renders where the token came from. It is deliberately incapable of
// rendering the token: it only ever sees ClientConfig.TokenSource, which holds a source name and
// at most a file path.
func tokenSourceOrNone(s string) string {
	if s == "" {
		return "nowhere -- no token was found"
	}
	return s
}

// tunnelStateName is the name a running tunnel's state file is keyed on, and the name it reports
// as its subdomain: the one `-status-json -subdomain`, `-stop` and the MCP server look it up by.
// A custom domain keeps the requested subdomain, because the domain is not a subdomain and an
// empty name wrote `lfr-tunnel-.state`, which no lookup could find, so LDM's health check saw a
// connected tunnel as not running and stopped it (#2595). Otherwise the gateway's assigned prefix
// wins when it sent one, as before.
func tunnelStateName(requested, customDomain, assignedPrefix string) string {
	if customDomain == "" && assignedPrefix != "" {
		return assignedPrefix
	}
	return requested
}

// statusLogPath is the log `-status` points a user at: the file the tunnel writes, which is the
// one `-background` printed. It used to rebuild the pre-#2128 path by hand, so `-status` named
// ~/.lfr-tunnel/client-<sub>.log while the tunnel wrote ~/.lfr-tunnel/logs/ (#2594). The legacy
// file is named only when it is the one that exists, as everywhere else that resolves the log.
func statusLogPath(sub string) string {
	if p, err := client.ResolveClientLogPath(sub); err == nil {
		return p
	}
	return "(unknown: home directory not found)"
}
