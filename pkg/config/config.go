package config

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// DomainRefusalConfig is the page an SSO sign-in from outside allowed_email_domains is shown
// (#2471). A gateway run for one organisation can say so, and point the person at running their
// own -- the project is MIT-licensed -- rather than answering a bare 403.
type DomainRefusalConfig struct {
	// Enabled shows the page. Unset means on; false restores the short plain-text refusal.
	Enabled *bool `yaml:"enabled"`
	// Message replaces the built-in text. Plain text: it is escaped, and line breaks are kept.
	Message string `yaml:"message"`
}

// Shown reports whether the refusal page is shown rather than the short refusal.
func (c DomainRefusalConfig) Shown() bool {
	return c.Enabled == nil || *c.Enabled
}

type OwnerConfig struct {
	UserID string `yaml:"user_id"`
	Name   string `yaml:"name"`
	Role   string `yaml:"role"`
}

type SMTPServerConfig struct {
	Host        string `yaml:"host"`
	Port        int    `yaml:"port"`
	Username    string `yaml:"username"`
	Password    string `yaml:"password"`
	FromAddress string `yaml:"from_address"`
}

type WebhookConfig struct {
	// Enabled is superseded by admin_alerts.slack.method (#2435) and no longer sends anything on
	// its own. Still parsed so an existing file keeps loading; LoadServerConfig warns when it is set.
	Enabled              bool   `yaml:"enabled"`
	SlackURL             string `yaml:"slack_url"`
	TeamsURL             string `yaml:"teams_url"`
	BatchIntervalSeconds int    `yaml:"batch_interval_seconds"`
}

// SlackAppConfig holds the OAuth credentials for an installable Slack app (the
// "Add to Slack" / distributable-app flow, issue #909) -- distinct from
// WebhookConfig.SlackURL above, which is a much simpler incoming-webhook URL
// for posting admin alerts and needs no OAuth at all. All fields here are
// normally supplied via LFT_SLACK_* env vars (see secrets.env,
// docs/server/setup_guide.md §4.5) rather than this YAML block directly, same
// as SMTPServerConfig's credentials, since ClientSecret/SigningSecret/
// VerificationToken are real secrets even though AppID/ClientID aren't.
type SlackAppConfig struct {
	AppID             string `yaml:"app_id"`
	ClientID          string `yaml:"client_id"`
	ClientSecret      string `yaml:"client_secret"`
	SigningSecret     string `yaml:"signing_secret"`
	VerificationToken string `yaml:"verification_token"`
}

// ServerConfig holds configuration settings for the lfr-tunneld server.
type ServerConfig struct {
	Domains                []string `yaml:"domains"`
	BindAddr               string   `yaml:"bind_addr"`
	HTTPBindAddr           string   `yaml:"http_bind_addr"`
	ChiselBindAddr         string   `yaml:"chisel_bind_addr"`
	DefaultMaxReservations int      `yaml:"default_max_reservations"`
	AdminMaxReservations   *int     `yaml:"admin_max_reservations"`
	OwnerMaxReservations   *int     `yaml:"owner_max_reservations"`
	// DefaultMaxCustomDomains and its admin/owner overrides are a separate quota from the
	// plain reservation one above -- a custom domain costs meaningfully more than a
	// subdomain on the shared wildcard domain (its own Let's Encrypt certificate, its own
	// nginx vhost, ongoing Certbot renewal) and shouldn't share a counter with the cheaper
	// resource, or a user reserving both hits their limit faster than one who only ever
	// uses subdomains (#1004). Same three-tier resolution as MaxReservations otherwise:
	// per-role RoleSettings entry, then these admin/owner-specific overrides, then this
	// default.
	DefaultMaxCustomDomains int  `yaml:"default_max_custom_domains"`
	AdminMaxCustomDomains   *int `yaml:"admin_max_custom_domains"`
	OwnerMaxCustomDomains   *int `yaml:"owner_max_custom_domains"`
	DefaultMaxActiveTunnels int  `yaml:"default_max_active_tunnels"`
	AdminMaxActiveTunnels   *int `yaml:"admin_max_active_tunnels"`
	OwnerMaxActiveTunnels   *int `yaml:"owner_max_active_tunnels"`
	// BandwidthQuota governs the cumulative per-user bandwidth allowance (#1959). See
	// BandwidthQuotaConfig -- the fleet-wide default lives inside it, alongside the two
	// numbers that decide what "throttled" means.
	BandwidthQuota             BandwidthQuotaConfig `yaml:"bandwidth_quota"`
	AllowClientAutoReservation bool                 `yaml:"allow_client_auto_reservation"`
	// NeverExpires governs which resources may be granted permanently, and on whose say-so
	// (#2264). One policy per resource; see NeverExpiresConfig. Absent means all three are
	// "disabled", which is the strict position -- an upgrade must not widen what a gateway
	// grants.
	NeverExpires            NeverExpiresConfig `yaml:"never_expires"`
	SubdomainQuarantineDays int                `yaml:"subdomain_quarantine_days"`
	SSLCertFile             string             `yaml:"ssl_cert_file"`
	SSLKeyFile              string             `yaml:"ssl_key_file"`
	ClientCAFile            string             `yaml:"client_ca_file"`
	ClientCAKeyFile         string             `yaml:"client_ca_key_file"`
	ForceClientCert         bool               `yaml:"force_client_cert"`
	ForcePasscode           bool               `yaml:"force_passcode"`
	ForceIPWhitelist        bool               `yaml:"force_ip_whitelist"`
	ForceMFA                bool               `yaml:"force_mfa"`
	DBPath                  string             `yaml:"db_path"`
	// CountryDBPath points at a country database in MaxMind's .mmdb format, used to
	// resolve a client IP to a country in memory at registration (#1152). Empty -- the
	// default -- disables the anonymous geographic distribution entirely; the panel
	// reports itself unavailable and registration is unaffected. No database file ships
	// with the server: every vendor forbids redistribution, so obtaining the ~15-120MB
	// artefact is the operator's job, and the feature is designed to be absent.
	//
	// Provider-neutral because the feature is (#1921): MaxMind GeoLite2/GeoIP2, DB-IP Lite
	// and IP2Location's MMDB editions all work, and the old spelling below named one of
	// the three in a setting that is really just "where the country database lives".
	CountryDBPath string `yaml:"country_db_path"`
	// GeoLite2DBPath is the original, MaxMind-named spelling of CountryDBPath, kept
	// working as an alias (#1921).
	//
	// Not a deprecation that removes anything: a live gateway is configured with this key,
	// and a rename that breaks a running deployment is not an improvement. See
	// CountryDatabasePath for which one wins when both are set.
	GeoLite2DBPath string `yaml:"geolite2_db_path"`
	// CountryDBProvider names the vendor that published the file at CountryDBPath, and is
	// REQUIRED to turn the feature on (#1964).
	//
	// It is declared rather than derived because deriving it does not work. #1921 read the
	// vendor out of the mmdb's own metadata, reasoning that "the file already knows what it
	// is". Measured against a real IP2Location LITE MMDB, it does not:
	//
	//	database_type="GeoLite2-City"   description="GeoLite2City database"
	//	languages=[en de es fr ja pt-BR ru zh-CN]
	//	country: {geoname_id, iso_code, names{...}}   <- MaxMind's record schema too
	//
	// IP2Location ship a deliberate drop-in clone, so an IP2Location file is
	// indistinguishable from MaxMind's in every observable property. Derivation therefore
	// resolved it to "maxmind" and the panel rendered MaxMind's credit over IP2Location's
	// data: a false statement about provenance, with IP2Location's own required
	// acknowledgment left unshown.
	//
	// Every supported vendor's licence obliges a visible credit and each obliges a DIFFERENT
	// one, so guessing wrong is a licence breach rather than a cosmetic error. Naming it
	// makes the operator the author of that claim -- a wrong value is then their
	// misconfiguration, not a false statement this code invented.
	//
	// Valid values are geo.Provider's: "maxmind", "dbip", "ip2location". Empty disables the
	// feature even when CountryDBPath is set, and the panel says which of the two is missing.
	CountryDBProvider string           `yaml:"country_db_provider"`
	SMTPServer        SMTPServerConfig `yaml:"smtp_server"`
	Webhooks          WebhookConfig    `yaml:"webhooks"`
	// AdminAlerts.Slack chooses how admin alerts reach Slack, alongside email (#2435).
	AdminAlerts            AdminAlertsConfig `yaml:"admin_alerts"`
	SlackApp               SlackAppConfig    `yaml:"slack_app"`
	AdminNotificationEmail string            `yaml:"admin_notification_email"`
	InsecureSkipVerify     bool              `yaml:"insecure_skip_verify"`
	Owner                  OwnerConfig       `yaml:"owner"`
	AllowedEmailDomains    []string          `yaml:"allowed_email_domains"`
	// DomainRefusal is what an SSO sign-in from outside AllowedEmailDomains is shown (#2471).
	DomainRefusal         DomainRefusalConfig `yaml:"domain_refusal"`
	IPBlacklist           []string            `yaml:"ip_blacklist"`
	MaxTunnelRateLimit    int                 `yaml:"max_tunnel_rate_limit"`
	EnableUserPortal      bool                `yaml:"enable_user_portal"`
	PortalSessionDuration time.Duration       `yaml:"portal_session_duration"`
	// PortalSessionMaxLifetime bounds the TOTAL life of a session, however active it is
	// (#1679). PortalSessionDuration above is an idle timeout and slides on use, which means a
	// continuously-used session renews forever -- and since #1676 that sliding is suppressed by
	// a client-supplied header, so the idle bound depends on the client behaving. This one does
	// not: it is measured from the session's creation and nothing the client sends can move it.
	//
	// Zero disables it, which is the pre-#1679 behaviour, so an existing deployment that has
	// not set it keeps working exactly as before.
	PortalSessionMaxLifetime time.Duration `yaml:"portal_session_max_lifetime"`
	// ReservedSubdomains are the labels no tunnel or reservation may claim, typically because
	// another service owns that hostname's DNS record (#2667). Absent means the built-in list;
	// present REPLACES it, so copy the defaults from server-config.example.yaml and add to
	// them. Each gateway reads its own copy: keep central and every edge identical.
	ReservedSubdomains []string `yaml:"reserved_subdomains"`
	MinClientVersion   string   `yaml:"min_client_version"`
	// MinClientVersionGraceDays is how long a client below min_client_version keeps being
	// accepted after this gateway first sees it below the floor (#1988). Measured from that
	// client's own first sight, not from a global effective date, so somebody returning from
	// leave gets the whole window rather than a deadline that expired while they were away.
	//
	// Configured per rollout rather than constant: the first bump wants a generous window
	// because the fleet still contains clients too old to have been warned at all, while a
	// later one tightening an already-current fleet does not. Zero means the default (14),
	// not "no grace" -- reading an unset key as an instant fleet-wide lockout is exactly the
	// surprise the grace window exists to prevent.
	MinClientVersionGraceDays int `yaml:"min_client_version_grace_days"`
	// MinClientVersionWarningDays is how long before the deadline the client starts saying
	// so in its own output. Clamped to the grace window at read time, so a warning cannot
	// begin before the window it warns about.
	MinClientVersionWarningDays int    `yaml:"min_client_version_warning_days"`
	LatestClientVersion         string `yaml:"latest_client_version"`

	// TunnelKeepAlive is how often the gateway pings each attached tunnel client over the
	// chisel control channel. Zero means the default in pkg/server (25s).
	//
	// Configurable rather than constant because it is one half of a pair whose other half is
	// nginx's proxy_read_timeout on `location /tunnel`: the ping is what keeps an idle
	// upstream from looking silent to nginx, so anyone who changes that timeout has to be
	// able to change this too, without a new gateway binary (#1946).
	TunnelKeepAlive time.Duration `yaml:"tunnel_keepalive"`

	// ClientReconnectWindow is how long a client should keep trying to reattach to this
	// gateway -- across a restart, say -- before handing control back to its own region
	// failover. Advertised on /api/version; zero means "not configured", and a client then
	// uses its own compiled-in default.
	//
	// This exists so a wrong number can be corrected from the server side rather than by
	// shipping a client release (#1946). Its reach is limited and the limit is the point:
	// it only steers clients new enough to read it, and a client that has already given up
	// is not listening at all -- which is why the client's default has to be defensible on
	// its own, and why the client clamps whatever this says into a range that can neither
	// undo the fix nor starve failover.
	ClientReconnectWindow time.Duration `yaml:"client_reconnect_window"`
	// ClientHeartbeatInterval is how often this gateway would like attached clients to post
	// /api/tunnel-status. Zero means "no opinion" and the client uses its own default (5s).
	//
	// Advertised in the client_settings block on /api/version (#1948) so it can be corrected
	// from the server side. The cost of this number lands HERE rather than on the client --
	// a large fleet reporting too often is load only the gateway can see -- which is what
	// makes it worth advertising at all. The client clamps whatever this says into a range
	// that can neither flood the gateway nor leave a lease eviction unnoticed.
	ClientHeartbeatInterval time.Duration `yaml:"client_heartbeat_interval"`
	DocumentationURL        string        `yaml:"documentation_url"`
	RepositoryURL           string        `yaml:"repository_url"`
	SecureTokenGuideURL     string        `yaml:"secure_token_guide_url"`
	DockerHubURL            string        `yaml:"docker_hub_url"`
	StatusPageURL           string        `yaml:"status_page_url"`

	// ClassicPortalPath is where Portal V1 is served, and only to admins (#2528). V2 is the
	// portal at /portal; V1 stays as a fallback for admins in case V2 missed something. The
	// path is unadvertised and given to admins alone through /api/me, so nobody else lands on
	// a portal that is no longer maintained -- but it is not the control: every request for it
	// is checked for an admin session, and anyone else is redirected to /portal.
	//
	// One path segment, such as "/classic-7f3k9q2m". Empty means V1 is not served at all.
	ClassicPortalPath string `yaml:"classic_portal_path"`

	PruneInterval time.Duration `yaml:"prune_interval"`

	// WatchdogSpoolPath is where scripts/common/gateway-watchdog.sh records the services it
	// restarted, so the gateway can forward them to the owner once it is back up (#1875). Empty
	// means the default both sides agree on; override only if the watchdog was installed with
	// LFT_WATCHDOG_SPOOL pointing somewhere else.
	WatchdogSpoolPath      string        `yaml:"watchdog_spool_path"`
	MagicLinkExpiry        time.Duration `yaml:"magic_link_expiry"`
	InviteLinkExpiry       time.Duration `yaml:"invite_link_expiry"`
	VerificationLinkExpiry time.Duration `yaml:"verification_link_expiry"`
	PrivacyPolicyURL       string        `yaml:"privacy_policy_url"`
	CookiePolicyURL        string        `yaml:"cookie_policy_url"`
	EnforcePolicyConsent   bool          `yaml:"enforce_policy_consent"`
	// PolicyVersion identifies the edition of the privacy/cookie policy currently in
	// force. Bumping it is the whole re-consent trigger (#1707): every user whose
	// acceptance history does not contain this exact string is asked again.
	//
	// Opaque by design -- a date, a content hash, "2". Nothing compares two versions for
	// order, only for equality, so an operator cannot accidentally publish a version that
	// sorts below one somebody already accepted and have it silently count.
	//
	// Empty disables re-consent entirely, which is the pre-#1707 behaviour: an existing
	// deployment that has not set it keeps working exactly as before. The default is
	// therefore empty, NOT "1" -- defaulting to a version would put every existing
	// deployment's whole user base into a grace window on upgrade, without the operator
	// having asked for it.
	PolicyVersion string `yaml:"policy_version"`
	// PolicyConsentGraceDays is how long a user may keep using the service after first
	// being shown a new policy version. Measured from that user's own first sight of it,
	// not from a global effective date, so somebody returning from leave gets the whole
	// window rather than a deadline that expired while they were away.
	//
	// Zero means the default below rather than "no grace"; a deployment that genuinely
	// wants no grace should not be configuring this at all, it should be blocking at the
	// door. Configuration rather than a constant because different deployments will want
	// different answers, and a hardcoded value here is the sort of thing that gets
	// discovered during an incident.
	PolicyConsentGraceDays int `yaml:"policy_consent_grace_days"`
	// PolicyConsentWarningDays is how long before the deadline the escalated warning
	// starts: a louder portal banner, a startup warning from the client, and one email.
	// Clamped to the grace window at read time, so a warning cannot begin before the
	// window it warns about.
	PolicyConsentWarningDays int `yaml:"policy_consent_warning_days"`
	// PolicyConsentStopsActiveTunnels extends expiry enforcement from "refuse new
	// tunnels" to "drop the ones already running".
	//
	// Off by default, and separately configurable rather than implied, because this is a
	// tunnel service used for live customer demos: refusing the next tunnel enforces the
	// policy just as completely -- no tunnel survives a restart -- while cutting an
	// established connection at the instant a timer expires is the exact outcome the
	// five-day warning exists to prevent. An operator who needs the harder behaviour has
	// to ask for it.
	PolicyConsentStopsActiveTunnels bool                      `yaml:"policy_consent_stops_active_tunnels"`
	EnableOnboarding                bool                      `yaml:"enable_onboarding"`
	DisableBackupScheduler          bool                      `yaml:"disable_backup_scheduler"`
	DockerImage                     string                    `yaml:"docker_image"`
	DockerBypassURL                 string                    `yaml:"docker_bypass_url"`
	MaintenanceTriggerPath          string                    `yaml:"maintenance_trigger_path"`
	ClientPlatforms                 map[string]PlatformConfig `yaml:"client_platforms"`
	VisitorTimeout                  time.Duration             `yaml:"visitor_timeout"`
	PATRetentionDays                int                       `yaml:"pat_retention_days"`
	// TokenExpiryWarningDays is how long before a Personal Access Token expires its holder is
	// warned: one email, and a warning from the client on every tunnel started inside the
	// window (#2344). Configuration rather than a constant because the right lead time depends
	// on how long a deployment's tokens live and how often its users start a tunnel. Set in the
	// server config file only, deliberately with no environment override: the config file is
	// where an operator looks for it. Zero or less reads as the default at use, as
	// policy_consent_warning_days does -- it is not a way to turn the warning off.
	TokenExpiryWarningDays int  `yaml:"token_expiry_warning_days"`
	EnableWAF              bool `yaml:"enable_waf"`
	// MaxRequestBodyBytes caps one request body sent through a tunnel (#2689). The gateway
	// enforces it itself, so it holds even where nothing fronts the listener (TLS-offloaded or
	// HTTP-only mode); nginx is rendered with the same default by lfr-tunnel-ops. Zero or less
	// reads as DefaultMaxRequestBodyBytes at use -- it is not a way to remove the limit. Server
	// config file only, no environment override.
	MaxRequestBodyBytes int64 `yaml:"max_request_body_bytes"`
	DisableEmailLogin   bool  `yaml:"disable_email_login"`
	// DisableNewRegistrations is the umbrella flag gating NEW account creation regardless
	// of method (email registration or first-time SSO login) -- see issue #910. This is
	// distinct from DisableEmailLogin, which only affects the email-specific login/register
	// UI and backend path; without this flag, first-time SSO login always auto-provisioned
	// a new account with no way to close that off independent of disabling SSO entirely.
	DisableNewRegistrations bool          `yaml:"disable_new_registrations"`
	DisableClientDownloads  bool          `yaml:"disable_client_downloads"`
	DisableBrew             bool          `yaml:"disable_brew"`
	DisableScoop            bool          `yaml:"disable_scoop"`
	DisableAPIRateLimit     bool          `yaml:"disable_api_rate_limit"`
	AutoBan                 AutoBanConfig `yaml:"auto_ban"`
	// TrustedProxies lists the CIDRs whose X-Real-IP / X-Forwarded-For headers may be believed
	// (#1325). A header is only as trustworthy as the hop that set it, and the resolved address
	// drives the per-tunnel IP whitelist, the API rate limiter and every audit entry.
	//
	// Empty means loopback, which matches every documented deployment: nginx terminates TLS on
	// the same host and proxies to 127.0.0.1. Widen it only for a proxy you actually run --
	// naming a range you do not control hands anyone inside it the ability to choose their own
	// client address.
	TrustedProxies []string `yaml:"trusted_proxies"`
	PortalURL      string   `yaml:"portal_url"`
	// CentralURL is how the control plane advertises itself to clients in the region map.
	// Empty falls back to ControlPlaneURL on an edge (#2711), and otherwise to the historical
	// construction, "https://tunnel." + the first configured domain, which assumes both the
	// scheme and the hostname prefix (#1286). Set it when either is untrue -- a control plane
	// at gateway.example.com, or one behind a proxy terminating TLS elsewhere, otherwise hands
	// clients a URL that does not answer.
	CentralURL      string           `yaml:"central_url"`
	ControlPlaneURL string           `yaml:"control_plane_url"`
	EdgeToken       string           `yaml:"edge_token"`
	EdgeNodes       []EdgeNodeConfig `yaml:"edge_nodes"`
	// EdgeProvisionerURL points at the optional, AWS-specific edge-provisioner
	// sidecar (see cmd/lfr-tunnel-edge-provisioner, issue #888) that this server
	// calls to start/stop/restart edge node instances and manage their stop/start
	// schedules. Empty by default -- when unset, those portal actions are simply
	// absent, not erroring. Never set this to anything but a loopback address.
	EdgeProvisionerURL         string `yaml:"edge_provisioner_url"`
	EdgeProvisionerTokenFile   string `yaml:"edge_provisioner_token_file"`
	EdgeShutdownWarningMinutes int    `yaml:"edge_shutdown_warning_minutes" json:"edge_shutdown_warning_minutes"`
	// EdgeMetricsIntervalSeconds is how often an edge reports the bytes its leases have
	// carried, up the edge control channel to the control plane (#1958). An edge has no
	// database, so this is the only route its traffic has into tunnel_metrics.
	//
	// 0 means the 30s default. This interval IS the worst case an UNGRACEFUL stop loses:
	// every edge is powered off nightly and has no database to spool to, so a graceful stop,
	// a drain announcement and a scheduled-shutdown warning all flush first -- see
	// defaultEdgeMetricsInterval for the full reasoning. Set only on an edge; ignored on the
	// control plane.
	EdgeMetricsIntervalSeconds int    `yaml:"edge_metrics_interval_seconds"`
	VanityDomainHook           string `yaml:"vanity_domain_hook"`
	// DNSHook is an operator-supplied executable that publishes and withdraws the DNS record
	// for a tunnel, so a visitor reaches the gateway actually serving it rather than whichever
	// one the wildcard points at (#1247). Empty leaves DNS alone entirely.
	//
	// Contract, mirroring the power hook in pkg/ops:
	//
	//	<hook> upsert <fqdn> <target>
	//	<hook> delete <fqdn>
	//
	// See scripts/common/lfr-dns-hook-route53.sh for a reference implementation. This belongs
	// on the control plane, which is the only gateway that knows which node holds which lease.
	DNSHook string `yaml:"dns_hook"`
	// DNSWithdrawGrace is how long a withdrawal waits before deleting the record. A lease is
	// cleaned up on any disconnect, so deleting immediately would blank the record on every
	// wifi blip. Zero uses the built-in default.
	DNSWithdrawGrace time.Duration          `yaml:"dns_withdraw_grace"`
	ProxyHeaders     map[string]string      `yaml:"proxy_headers"`
	RoleSettings     map[string]RoleSetting `yaml:"role_settings"`

	// Dynamic SSO/OIDC Providers
	SSOProviders []SSOProviderConfig `yaml:"sso_providers"`

	ViewConfigAllowedRole string `yaml:"view_config_allowed_role"`

	DomainAllocationRule string `yaml:"domain_allocation_rule"`
	DefaultDomain        string `yaml:"default_domain"`
	// TunnelDomains restricts which of Domains a tunnel may actually be issued on.
	//
	// Domains is the list this gateway *answers* on, and an edge needs regional names in it
	// -- in.lfr-demo.se, aws-edge-in.lfr-demo.se -- for direct and internal addressing. But a
	// lease issued on one of those puts the serving node into the visitor's URL, so the URL
	// changes the moment the client moves to another gateway, which is exactly what a planned
	// move (#1246) was meant to avoid. The region belongs in DNS resolution, not in the name
	// a visitor types (#1285).
	//
	// Set this to the shared domain(s) on an edge so registration always issues an
	// apex-level host regardless of which node handled it. Empty means every entry in
	// Domains is eligible, which is correct for a single-gateway deployment and for central.
	// Entries not present in Domains are dropped at startup -- a gateway cannot issue a host
	// it does not serve.
	TunnelDomains []string `yaml:"tunnel_domains"`
}

// CountryDatabasePath resolves the two spellings of the geo-IP database setting to the one
// path the gateway actually opens (#1921).
//
// **The neutral key wins when both are set**, and the direction is not arbitrary. The alias
// is what an OLD config file carries; the neutral key is what someone has just typed. If the
// alias won, adding `country_db_path` to a config that still has `geolite2_db_path` would do
// nothing at all -- silently, with the log line naming the old path and looking entirely
// healthy. That is the one outcome an operator cannot debug from the outside. The reverse
// mistake (the new key taking effect) is visible the moment they read the startup log.
//
// bothSet is reported so the caller can warn rather than choose in silence; two paths in one
// file is a config the operator should be told about either way.
func (c *ServerConfig) CountryDatabasePath() (path string, bothSet bool) {
	if c == nil {
		return "", false
	}
	neutral := strings.TrimSpace(c.CountryDBPath)
	alias := strings.TrimSpace(c.GeoLite2DBPath)
	if neutral != "" {
		return neutral, alias != "" && alias != neutral
	}
	return alias, false
}

type RoleSetting struct {
	MaxReservations     *int `yaml:"max_reservations" json:"max_reservations"`
	MaxCustomDomains    *int `yaml:"max_custom_domains" json:"max_custom_domains"`
	SubdomainExpiryDays *int `yaml:"subdomain_expiry_days" json:"subdomain_expiry_days"`
	// CustomDomainExpiryDays is how long this role's CUSTOM DOMAIN reservations live, in days,
	// with 0 or less meaning permanent -- the same shape as SubdomainExpiryDays and a
	// separate setting from it on purpose (#2264).
	//
	// Borrowing subdomain_expiry_days for custom domains is what this replaces. A gateway
	// with `developer.subdomain_expiry_days: 99` was handing out 99-day custom domains that
	// nobody had configured and nobody could tune independently -- the same misattribution as
	// letting never_expires.subdomains decide whether a custom domain may be permanent, just
	// expressed in days instead of yes/no.
	//
	// nil means this role says nothing and the resource's own default applies. It does NOT
	// mean permanent: 0 means permanent, and it is then subject to
	// never_expires.custom_domains exactly as the subdomain equivalent is subject to
	// never_expires.subdomains.
	CustomDomainExpiryDays *int  `yaml:"custom_domain_expiry_days" json:"custom_domain_expiry_days"`
	AllowAutoReservation   *bool `yaml:"allow_auto_reservation" json:"allow_auto_reservation"`
	// BandwidthQuotaBytes is this role's cumulative bandwidth allowance per period, in
	// bytes (#1959). The middle of three levels: a per-user override beats it, and it
	// beats BandwidthQuota.DefaultBytes. nil means this role says nothing and the global
	// default applies; 0 means unlimited for the role.
	BandwidthQuotaBytes *int64 `yaml:"bandwidth_quota_bytes" json:"bandwidth_quota_bytes"`
}

// BandwidthQuotaConfig is the cumulative per-user bandwidth quota (#1959).
//
// The per-tunnel RateLimit this repo already had caps an INSTANTANEOUS rate and protects a
// node from being saturated right now. This is the other half: what one account may move in
// total over a period, so no single user can take the system's resources or the bill.
//
// Enforcement is staged, because this tool runs live demos and killing one mid-presentation
// is a worse failure than making it slow:
//
//	under ThrottlePercent of the allowance -> nothing
//	over  ThrottlePercent                  -> rate limit dropped to ThrottleRateLimit
//	over  the allowance                    -> tunnels terminated, registration refused
//
// Throttling alone is not enforcement -- a throttled tunnel still transfers -- so the hard
// cap is what actually bounds the invoice. The soft stage exists to give a warning that the
// user can feel before anything stops.
type BandwidthQuotaConfig struct {
	// DefaultBytes is the fleet-wide allowance per period, applying to every account with
	// no role setting and no per-user override. 0 disables the quota entirely, which is
	// what a deployment that does not want one sets.
	DefaultBytes int64 `yaml:"default_bytes"`
	// ThrottlePercent is where the soft stage begins, as a percentage of the allowance.
	// Values outside 1..99 are ignored in favour of the built-in default: a soft cap at or
	// above the hard one would mean the throttle and the stop fire together, which is the
	// staged behaviour silently collapsing back to the unstaged one.
	ThrottlePercent int `yaml:"throttle_percent"`
	// ThrottleRateLimit is the requests-per-second a throttled tunnel is dropped to. It is
	// deliberately low rather than merely lower: the point is that the user notices and
	// asks, rather than quietly continuing to spend the remaining allowance at full speed.
	ThrottleRateLimit int `yaml:"throttle_rate_limit"`
	// PeriodDays, when > 0, replaces the calendar-month period with a fixed-length one.
	// Present for tests and for a deployment that wants a shorter cycle; the default is
	// the calendar month, which is what the AWS invoice is cut on.
	PeriodDays int `yaml:"period_days"`
}

type PlatformConfig struct {
	URL              string `yaml:"url" json:"url"`
	BinaryName       string `yaml:"binary_name" json:"binary_name"`
	InstallDir       string `yaml:"install_dir" json:"install_dir"`
	SHA256           string `yaml:"sha256" json:"sha256"`
	Cmd              string `yaml:"cmd" json:"cmd"`
	CmdLabel         string `yaml:"cmd_label" json:"cmd_label"`
	CmdFallback      string `yaml:"cmd_fallback" json:"cmd_fallback"`
	CmdFallbackLabel string `yaml:"cmd_fallback_label" json:"cmd_fallback_label"`
	Recommended      string `yaml:"recommended" json:"recommended"` // "cmd", "cmd_fallback", "url"
	ShowDownload     *bool  `yaml:"show_download" json:"show_download"`
	DownloadLabel    string `yaml:"download_label" json:"download_label"`
}

type SSOProviderConfig struct {
	ID              string `yaml:"id"`
	Name            string `yaml:"name"`
	ClientID        string `yaml:"client_id"`
	ClientSecret    string `yaml:"client_secret"`
	IssuerURL       string `yaml:"issuer_url"`
	Icon            string `yaml:"icon"`
	SkipIssuerCheck bool   `yaml:"skip_issuer_check"`
	// SkipEmailVerifiedCheck accepts an ID token without email_verified: true (#2451). Only for
	// a provider that never sends the claim (Microsoft Entra ID) and whose directory owns every
	// address it asserts; otherwise an unverified address could sign in as whoever owns it here.
	SkipEmailVerifiedCheck bool `yaml:"skip_email_verified_check"`
	// EmailVerification says who vouches for the address an ID token asserts (#2472): "provider"
	// requires email_verified: true; "gateway" accepts that claim when it is true and otherwise
	// emails the address a one-time link and completes the sign-in only when it is used; "trust"
	// accepts the address as asserted. Unset means "trust" when skip_email_verified_check is true
	// and "provider" otherwise, so existing configs keep their meaning.
	EmailVerification string `yaml:"email_verification"`
	// SatisfiesMFA makes a sign-in through this provider meet force_mfa (#2482): the provider
	// performs MFA itself, so the gateway does not also require its own TOTP. Per session, not
	// per account -- a magic-link session for the same user is still held to force_mfa. Only for
	// a provider whose sign-on policy really requires MFA; each sign-in logs the token's amr claim
	// so that can be checked.
	SatisfiesMFA bool `yaml:"satisfies_mfa"`
}

// The email_verification modes (#2472).
const (
	EmailVerificationProvider = "provider"
	EmailVerificationGateway  = "gateway"
	EmailVerificationTrust    = "trust"
)

// EmailVerificationMode resolves email_verification, falling back to what
// skip_email_verified_check has always meant.
func (p SSOProviderConfig) EmailVerificationMode() string {
	if p.EmailVerification != "" {
		return p.EmailVerification
	}
	if p.SkipEmailVerifiedCheck {
		return EmailVerificationTrust
	}
	return EmailVerificationProvider
}

// validateSSOProviders refuses an email_verification this gateway does not have. Falling back to
// a default would silently pick a trust level the operator did not ask for.
func validateSSOProviders(cfg *ServerConfig) error {
	for _, p := range cfg.SSOProviders {
		switch p.EmailVerification {
		case "", EmailVerificationProvider, EmailVerificationGateway, EmailVerificationTrust:
		default:
			return fmt.Errorf("sso_providers %q: email_verification %q is not one of %s, %s or %s",
				p.ID, p.EmailVerification, EmailVerificationProvider, EmailVerificationGateway, EmailVerificationTrust)
		}
	}
	return nil
}

// AutoBanConfig governs the automatic bans the API rate limiter issues (#1353).
//
// Modelled on fail2ban, because the failure mode it guards against is the same: an automatic
// ban acts on a noisy signal -- shared NAT, CGNAT, mobile carriers and corporate egress all
// look like one busy address -- so a ban that never lifts eventually punishes someone who did
// nothing. fail2ban answers that with a finite ban time, a longer one for repeat offenders,
// and an ignore list; so does this.
//
// The blacklist is enforced ahead of all routing, so a banned address cannot reach the admin
// API to undo its own ban. That is what makes the expiry matter rather than merely being tidy.
type AutoBanConfig struct {
	// Duration is the ban time for a first offence. Zero means the ban never expires, which
	// was the behaviour before this existed -- available deliberately, but not the default.
	Duration time.Duration `yaml:"duration"`
	// Increment turns on longer bans for repeat offenders (fail2ban's bantime.increment).
	Increment bool `yaml:"increment"`
	// Factor multiplies the ban time per prior ban. 2 doubles it each time.
	Factor float64 `yaml:"factor"`
	// MaxDuration caps the escalation, so a repeat offender cannot reach a ban that is
	// effectively permanent by another route.
	MaxDuration time.Duration `yaml:"max_duration"`
	// HistoryRetention is how long an expired ban is kept so that escalation still sees it.
	// An address only starts from zero once it has stayed clean for this long.
	HistoryRetention time.Duration `yaml:"history_retention"`
	// Ignore lists CIDRs that are never auto-banned -- fail2ban's ignoreip. Loopback is the
	// default: locking an operator out of their own gateway is a worse outcome than a missed
	// ban, and the ban cannot be lifted from the banned address.
	Ignore []string `yaml:"ignore"`
}

// AcceptedTokenHashes returns every hash that authenticates as this node: the current one plus
// any additional hashes configured for a rotation in progress.
//
// One accessor rather than each caller assembling the list, for the reason #1308 exists -- the
// REST endpoints and the control channel must agree on what counts as this node's token, or a
// half-rotated edge passes /api/internal/* and then silently fails to establish its control
// channel, losing schedules, shutdown warnings and lease kicks.
//
// Empty entries are dropped: an unconfigured node has TokenHash "", and a caller presenting ""
// must not match it.
func (e EdgeNodeConfig) AcceptedTokenHashes() []string {
	out := make([]string, 0, 1+len(e.AdditionalTokenHashes))
	if e.TokenHash != "" {
		out = append(out, e.TokenHash)
	}
	for _, h := range e.AdditionalTokenHashes {
		if h != "" {
			out = append(out, h)
		}
	}
	return out
}

type EdgeNodeConfig struct {
	ID        string `yaml:"id"`
	TokenHash string `yaml:"token_hash"`
	// AdditionalTokenHashes are accepted alongside TokenHash, so a token can be rotated without
	// a flag day: add the incoming hash, roll the edges one at a time, then remove the old one
	// (#1491). Without it, changing a token means every edge fails to authenticate until it has
	// been re-provisioned -- which is why rotation is something nobody does.
	//
	// Additive on purpose. Every existing deployment has TokenHash and nothing else, and must
	// keep working untouched.
	AdditionalTokenHashes []string `yaml:"additional_token_hashes,omitempty"`
	URL                   string   `yaml:"url"`
	// Schedule optionally declares when this node stops and starts, for deployments with no
	// edge-provisioner sidecar to ask (#1282). Nil means "ask the provisioner, or treat the
	// node as unscheduled" -- the previous and still the default behaviour.
	//
	// The provisioner keeps precedence where it is configured and working, since it reflects
	// what the scheduler will actually do. This is a fallback, not an override.
	Schedule *EdgeScheduleConfig `yaml:"schedule,omitempty"`
}

// EdgeScheduleConfig is a statically declared stop/start window for an edge node.
//
// Only the *discovery* of a schedule was ever AWS-specific. Everything downstream -- the
// shutdown warning, a client moving ahead of the stop (#1246), the Disabled classification
// (#887), an edge knowing its own window (#1276) -- is provider-neutral, but none of it
// happened without EventBridge because there was no other way to tell central the times.
// Anyone stopping a node with cron can now say so here.
type EdgeScheduleConfig struct {
	Enabled   bool   `yaml:"enabled"`
	StopTime  string `yaml:"stop_time"`  // "HH:MM" in Timezone
	StartTime string `yaml:"start_time"` // "HH:MM" in Timezone
	Timezone  string `yaml:"timezone"`   // IANA name, e.g. "Asia/Kolkata"
}

// ClientHooksConfig defines script paths/commands for client lifecycle hook triggers.
type ClientHooksConfig struct {
	WarningReceived string `yaml:"warning_received" json:"warning_received,omitempty"`
	Stopping        string `yaml:"stopping" json:"stopping,omitempty"`
	Stopped         string `yaml:"stopped" json:"stopped,omitempty"`
	Starting        string `yaml:"starting" json:"starting,omitempty"`
	Started         string `yaml:"started" json:"started,omitempty"`
}

// ClientConfig holds configuration settings for the lfr-tunnel client.
type ClientConfig struct {
	// PortsEnvErr is a malformed LFT_CLIENT_PORTS, kept rather than returned (review of #2484).
	// Returning it made every command fail -- -stop, -status, -version -- so a stale variable left
	// a running tunnel impossible to stop. It is reported when a tunnel is about to start, and an
	// explicit -ports, which outranks the variable, makes it moot. Never saved.
	PortsEnvErr error `yaml:"-" json:"-"`

	ServerURL string `yaml:"server_url"`
	AuthToken string `yaml:"auth_token"`
	// TokenFile names a file holding the Personal Access Token, so the token itself need not
	// sit in this file (#1758). It matters because this file is shared: it gets pasted into
	// support threads, copied between machines, and is what the startup configuration block
	// (#1693) points people at.
	//
	// An explicitly configured token_file OUTRANKS an inline auth_token in the same file.
	// Writing it says "the token is not in this file", so an auth_token left beside it is
	// stale by construction, and the alternative -- silently preferring the inline value --
	// is the failure #1709 filed this key under in the first place. Everything above the
	// config file in docs/client_configuration.md's ladder still wins: LFT_CLIENT_TOKEN and
	// -token both beat it.
	//
	// Unlike the implicit fallbacks in LoadClientConfig, an unreadable token_file is a fatal
	// error rather than a fall-through to "no token": the latter surfaces as an
	// authentication failure and sends people debugging the wrong thing.
	TokenFile       string            `yaml:"token_file,omitempty"`
	Subdomain       string            `yaml:"subdomain"`
	CustomDomain    string            `yaml:"custom_domain"`
	Ports           []int             `yaml:"ports"`
	MaintenancePath string            `yaml:"maintenance_path"`
	RateLimit       int               `yaml:"rate_limit"`
	BasicAuth       string            `yaml:"basic_auth"`
	TargetHost      string            `yaml:"target_host"`
	Passcode        string            `yaml:"passcode"`
	WhitelistIPs    string            `yaml:"whitelist_ips"`
	Region          string            `yaml:"region"`
	Regions         map[string]string `yaml:"regions"`
	// RegionsUnavailable is filled in from the gateway at runtime, never from the config
	// file: it is the set of regions the gateway knows about but which are currently down.
	// It exists so an election made while an edge is asleep can be recognised as incomplete
	// and cached provisionally rather than for a full day (#1690).
	RegionsUnavailable map[string]string `yaml:"-"`
	Latency            time.Duration     `yaml:"latency"`
	Bandwidth          string            `yaml:"bandwidth"`
	// PreserveHost true is an explicit every-port on. FALSE IN THE FILE MEANS "NOT SET" (#2560):
	// every tray and Inspector save before #2560 wrote `preserve_host: false` whether or not
	// anyone chose it, so it cannot be allowed to switch off Liferay detection. That is
	// PreserveHostAuto's job. A pointer with omitempty so a save no longer writes the false.
	PreserveHost *bool `yaml:"preserve_host,omitempty"`
	// PreserveHostAuto is whether preserve_host turns on by itself for a port identified as
	// Liferay. Unset means on; `preserve_host_auto: false` is the only file setting that turns
	// detection off. No Settings form writes it.
	PreserveHostAuto   *bool  `yaml:"preserve_host_auto,omitempty"`
	InsecureSkipVerify bool   `yaml:"insecure_skip_verify,omitempty"`
	Theme              string `yaml:"theme,omitempty"`
	// LogDir is where the persistent traffic and error logs are written. Empty means
	// ~/.lfr-tunnel/logs (#1223). A leading ~ is expanded, since this is a value people
	// type by hand.
	LogDir string            `yaml:"log_dir,omitempty"`
	Hooks  ClientHooksConfig `yaml:"hooks" json:"hooks,omitempty"`
	// DisableLatencyReport suppresses reporting the region probe RTTs this client already
	// measures to choose a gateway (#1151). Opt-out rather than opt-in because the figures are
	// only useful in aggregate and a sample nobody sends is a region nobody can justify -- but
	// a self-hosted deployment that would rather send nothing has one switch to throw.
	//
	// What is reported is a region name and a round trip in milliseconds. No IP, no location,
	// nothing derived from either.
	DisableLatencyReport bool `yaml:"disable_latency_report,omitempty"`
	// AutoUpgrade lets this client replace its own binary at START when the gateway
	// advertises a newer version (#2000).
	//
	// OFF by default and opt-in, deliberately: a binary on somebody's machine should not
	// change without them asking. The backstop for anyone who never opts in is the
	// min_version floor (#1988), which refuses a client rather than changing it.
	//
	// It only ever runs before a tunnel exists. Replacing the binary under a live tunnel
	// would drop a customer demo, which is worse than the problem this solves -- and that is
	// enforced at runtime in pkg/client, not merely by where this happens to be called.
	AutoUpgrade bool `yaml:"auto_upgrade,omitempty"`
	// TokenSource names where AuthToken came from, for the startup configuration block
	// (#1693) -- which reports the source, not just the value. Never the token itself, and
	// never anything derived from it: that block exists to be pasted into a support channel.
	// Not a config key; yaml:"-" also keeps it out of TestClientExampleConfigCoversEveryField.
	TokenSource string `yaml:"-"`
}

// TokenSourceConfigFile is the TokenSource value meaning "AuthToken came from auth_token: in
// the config file itself". It is the only provenance SaveClientConfig writes back into
// auth_token: -- see clientTokenBelongsInConfigFile (#1772). Named rather than spelled as a
// literal at each site so the save guard and the loader cannot drift apart silently.
const TokenSourceConfigFile = "config file"

// DefaultTokenExpiryWarningDays is TokenExpiryWarningDays when unset (#2344). Seven because the
// shortest lifetime either portal's form offers is 30 days, so a week's notice leaves a working
// week to replace it. A token created through the API with a shorter life, or any token when the
// window is set longer than its life, is warned on the first sweep -- correctly, since it does
// expire inside the window.
const DefaultTokenExpiryWarningDays = 7

// TokenSourceDefaultFile prefixes the TokenSource of a token read from the implicit
// ~/.lfr-tunnel/token, the file `lfr-tunnel login` writes. The client's 401 advice keys on it
// (#2342): login only fixes a rejected token when this is where the token came from, because
// every other source either outranks that file or points the client somewhere else, and would
// go on supplying the rejected token after login had saved a new one.
const TokenSourceDefaultFile = "token file"

// TokenSourceLDMFile prefixes the TokenSource of a token read from LDM's credentials file. It is
// consulted only when ~/.lfr-tunnel/token supplied nothing, so it is the one other source that
// `lfr-tunnel login` does replace (#2342).
const TokenSourceLDMFile = "LDM credentials file"

// TokenSourceClientTokenEnv is the TokenSource of a token read from LFT_CLIENT_TOKEN. Named
// because `ldm share` hands its token over in exactly that variable, and the client tells that
// case apart to say where the token really came from (#2671).
const TokenSourceClientTokenEnv = "LFT_CLIENT_TOKEN environment variable"

// defaultQuotaThrottlePercent is the share of the allowance at which the soft stage starts.
// 80% leaves a fifth of the allowance to be consumed at the throttled rate, which is enough
// for a user to notice and ask before anything is terminated.
const defaultQuotaThrottlePercent = 80

// defaultQuotaThrottleRateLimit is the requests per second a throttled tunnel is held to.
// One is chosen rather than inherited: a demo remains navigable, slowly, and the user finds
// out by using it rather than by reading an email they may not have.
const defaultQuotaThrottleRateLimit = 1

// DefaultServerConfig returns a ServerConfig with sensible default values.
// DefaultMaxRequestBodyBytes is the request-body cap when the config sets none (#2689): 500 MiB,
// the value nginx's client_max_body_size was hard-coded to before it was configurable, so adopting
// the setting changes nothing for anyone.
const DefaultMaxRequestBodyBytes int64 = 500 << 20

// EffectiveMaxRequestBodyBytes is the cap the gateway enforces: the configured value, or the default
// for zero or less.
func (c *ServerConfig) EffectiveMaxRequestBodyBytes() int64 {
	if c == nil || c.MaxRequestBodyBytes <= 0 {
		return DefaultMaxRequestBodyBytes
	}
	return c.MaxRequestBodyBytes
}

func DefaultServerConfig() *ServerConfig {
	trueVal := true
	return &ServerConfig{
		BindAddr:                ":443",
		HTTPBindAddr:            ":80",
		ChiselBindAddr:          ":8081",
		DefaultMaxReservations:  3,
		DefaultMaxCustomDomains: 1,
		DefaultMaxActiveTunnels: 3,
		// The fleet-wide bandwidth allowance (#1959).
		//
		// 50 GiB per calendar month per user is PROVISIONAL and deliberately generous. It
		// cannot yet be chosen from data: every tunnel_metrics row written before
		// v1.48.35 re-reported a session's running total every five minutes (#1970,
		// measured at ~30x over-count), so the only usable figures start at the
		// 2026-09-17 07:00 cutoff and there is not yet a representative period of them.
		//
		// Shipping a number rather than waiting is the right trade: the mechanism is what
		// needs building and proving now, and the threshold is a one-line config change
		// once the clean feed has run long enough to characterise normal usage. A quota
		// nobody can reach still proves it enforces, via the per-user override.
		BandwidthQuota: BandwidthQuotaConfig{
			DefaultBytes:      50 * 1024 * 1024 * 1024,
			ThrottlePercent:   defaultQuotaThrottlePercent,
			ThrottleRateLimit: defaultQuotaThrottleRateLimit,
		},
		SubdomainQuarantineDays:     3,
		MaxRequestBodyBytes:         DefaultMaxRequestBodyBytes,
		NeverExpires:                DefaultNeverExpiresConfig(),
		MaxTunnelRateLimit:          100,
		EdgeShutdownWarningMinutes:  5,
		EnableUserPortal:            true,
		EnableOnboarding:            true,
		PortalSessionDuration:       24 * time.Hour,
		MinClientVersion:            "v1.0.0",
		MinClientVersionGraceDays:   14,
		MinClientVersionWarningDays: 5,
		LatestClientVersion:         "",
		DocumentationURL:            DefaultDocumentationURL,
		RepositoryURL:               DefaultRepositoryURL,
		SecureTokenGuideURL:         DefaultSecureTokenGuideURL,
		DockerHubURL:                DefaultDockerHubURL,
		StatusPageURL:               DefaultStatusPageURL,
		PruneInterval:               1 * time.Hour,
		MagicLinkExpiry:             15 * time.Minute,
		PATRetentionDays:            30,
		TokenExpiryWarningDays:      DefaultTokenExpiryWarningDays,
		PolicyConsentGraceDays:      14,
		PolicyConsentWarningDays:    5,
		InviteLinkExpiry:            7 * 24 * time.Hour,
		VerificationLinkExpiry:      24 * time.Hour,
		DockerImage:                 "peterjrichards/lfr-tunnel:latest",
		DockerBypassURL:             DefaultDockerBypassURL,
		VisitorTimeout:              5 * time.Minute,
		EnableWAF:                   true,
		// 24h matches what the ban alert has always told operators, and sits in the range the
		// comparable tools use for an automated block. Escalation is on by default: a genuine
		// repeat offender should be held longer, and it is the presence of escalation that
		// makes a finite first ban safe rather than lenient.
		AutoBan: AutoBanConfig{
			Duration:         24 * time.Hour,
			Increment:        true,
			Factor:           2,
			MaxDuration:      7 * 24 * time.Hour,
			HistoryRetention: 30 * 24 * time.Hour,
			Ignore:           []string{"127.0.0.1/32", "::1/128"},
		},
		RoleSettings: map[string]RoleSetting{
			"admin": {
				AllowAutoReservation: &trueVal,
			},
			"owner": {
				AllowAutoReservation: &trueVal,
			},
		},
		ClientPlatforms: map[string]PlatformConfig{
			"macos_arm64": {
				URL:              "/static/downloads/lfr-tunnel-darwin-arm64",
				BinaryName:       "lfr-tunnel-darwin-arm64",
				Cmd:              "brew tap peterrichards-lr/tap && brew trust peterrichards-lr/tap && brew install lfr-tunnel",
				CmdLabel:         "🚀 Recommended (Package Manager):",
				CmdFallback:      "curl -sSfL https://raw.githubusercontent.com/peterrichards-lr/lfr-tunnel/master/pkg/server/static/install.sh | sh",
				CmdFallbackLabel: "🛠️ Direct Script Fallback:",
				Recommended:      "cmd",
				ShowDownload:     &trueVal,
				DownloadLabel:    "⬇️ Download Binary",
			},
			"macos_amd64": {
				URL:              "/static/downloads/lfr-tunnel-darwin-amd64",
				BinaryName:       "lfr-tunnel-darwin-amd64",
				Cmd:              "brew tap peterrichards-lr/tap && brew trust peterrichards-lr/tap && brew install lfr-tunnel",
				CmdLabel:         "🚀 Recommended (Package Manager):",
				CmdFallback:      "curl -sSfL https://raw.githubusercontent.com/peterrichards-lr/lfr-tunnel/master/pkg/server/static/install.sh | sh",
				CmdFallbackLabel: "🛠️ Direct Script Fallback:",
				Recommended:      "cmd",
				ShowDownload:     &trueVal,
				DownloadLabel:    "⬇️ Download Binary",
			},
			"windows_amd64": {
				URL:              "/static/downloads/lfr-tunnel-windows-amd64.exe",
				BinaryName:       "lfr-tunnel-windows-amd64.exe",
				Cmd:              "scoop bucket add peterrichards-lr https://github.com/peterrichards-lr/scoop-bucket && scoop install lfr-tunnel",
				CmdLabel:         "🚀 Recommended (Package Manager):",
				CmdFallback:      "iwr https://raw.githubusercontent.com/peterrichards-lr/lfr-tunnel/master/pkg/server/static/install.ps1 | iex",
				CmdFallbackLabel: "🛠️ Direct Script Fallback:",
				Recommended:      "cmd",
				ShowDownload:     &trueVal,
				DownloadLabel:    "⬇️ Download Binary",
			},
			"linux_amd64": {
				URL:           "/static/downloads/lfr-tunnel-linux-amd64",
				BinaryName:    "lfr-tunnel-linux-amd64",
				Cmd:           "curl -sSfL https://raw.githubusercontent.com/peterrichards-lr/lfr-tunnel/master/pkg/server/static/install.sh | sh",
				CmdLabel:      "🚀 Recommended (Direct Script):",
				Recommended:   "cmd",
				ShowDownload:  &trueVal,
				DownloadLabel: "⬇️ Download Binary",
			},
		},
	}
}

// DefaultClientConfig returns a ClientConfig with sensible default values.
//
// Ports is deliberately left empty. Seeding it with []int{8080} made "the user asked for
// 8080" and "the user said nothing" the same value, and resolvePortsAndMappings only runs
// workspace/host discovery when the list is empty -- so the zero-config workspace scan
// documented in docs/getting_started.md was unreachable for everyone who had not written
// an explicit `ports: []` in their config file (#1710). 8080 is still what you end up with
// when nothing is discovered; it is applied at the point of use, not here. Consumers that
// need a value to display (pkg/gui, pkg/client/inspector) already fall back to 8080
// themselves when the list is empty.
func DefaultClientConfig() *ClientConfig {
	return &ClientConfig{
		ServerURL: DefaultServerURL,
		Regions:   map[string]string{}, // Regions are now fetched dynamically from the Control Plane at runtime
	}
}

// NormalizeEmail is the one form an email address is stored, compared and looked up in: trimmed
// and lowercased (#2466). A user's id IS their address, so this is also the form of a user id.
//
// Lowercase because every entry point already chose it -- registration, magic link, invite, the
// SSO callback and LFT_OWNER_USER_ID all lowercased -- and the gaps between them (owner.user_id
// from YAML, the owner row seeded from it) let one person become two accounts. The domain part is
// case-insensitive by definition; the local part is in practice, at every provider this gateway
// signs people in through.
func NormalizeEmail(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

// LoadServerConfig loads the server configuration from a YAML file and/or environment variables.
//
// Nil-on-error, like LoadClientConfig -- see the contract stated there, and
// TestEveryConfigLoaderIsNilOnError, which holds both to it.
func LoadServerConfig(path string) (*ServerConfig, error) {
	cfg := DefaultServerConfig()

	if path != "" {
		file, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		defer file.Close() //nolint:errcheck

		dec := yaml.NewDecoder(file)
		// An unknown key is a mistake, and the gateway says so rather than ignoring it.
		//
		// A silently skipped key is indistinguishable from one that took effect: an operator
		// mistypes `country_db_provder`, restarts, sees the feature still off and has nothing
		// to go on. Same shape as a gate that cannot fail -- the system knows something is
		// wrong and does not say.
		//
		// Server-side ONLY. LoadClientConfig stays lenient deliberately and a test holds it
		// that way: people have `bypass_proxy` and `nav_placement` in ~/.lfr-tunnel/config.yaml
		// from copying old examples, and a client that refuses to start cannot be fixed
		// remotely for a user in another timezone. A gateway config is one file, edited
		// deliberately, by the person who can also read the error.
		//
		// KnownFields rejects unknown STRUCT fields only; map keys are data and still parse.
		// Verified against all five live gateways before this landed -- central's
		// `client_platforms` (map[string]PlatformConfig) and `role_settings` carry keys like
		// `linux_amd64` and `admin` that are not fields and must keep working.
		if !allowUnknownConfigKeys() {
			dec.KnownFields(true)
		}
		if err := dec.Decode(cfg); err != nil {
			if !allowUnknownConfigKeys() && strings.Contains(err.Error(), "not found in type") {
				return nil, fmt.Errorf("%w\n\nThat key is not one this gateway understands. Check it "+
					"for a typo against resources/server/server-config.example.yaml. If you are rolling "+
					"BACK to an older gateway and the key belongs to a newer one, set %s=true to start "+
					"anyway -- deliberately, and visible in the log", err, allowUnknownKeysEnv)
			}
			return nil, err
		}
	}

	// Environment variable overrides
	if val := os.Getenv("LFT_DOMAINS"); val != "" {
		domains := strings.Split(val, ",")
		for i, d := range domains {
			domains[i] = strings.ToLower(strings.TrimSpace(d))
		}
		cfg.Domains = domains
	}
	if val := os.Getenv("LFT_BIND_ADDR"); val != "" {
		cfg.BindAddr = val
	}
	if val := os.Getenv("LFT_HTTP_BIND_ADDR"); val != "" {
		cfg.HTTPBindAddr = val
	}
	if val := os.Getenv("LFT_CHISEL_BIND_ADDR"); val != "" {
		cfg.ChiselBindAddr = val
	}
	if val := os.Getenv("LFT_SSL_CERT"); val != "" {
		cfg.SSLCertFile = val
	}
	if val := os.Getenv("LFT_SSL_KEY"); val != "" {
		cfg.SSLKeyFile = val
	}
	if val := os.Getenv("LFT_CLIENT_CA_FILE"); val != "" {
		cfg.ClientCAFile = val
	}
	if val := os.Getenv("LFT_CLIENT_CA_KEY_FILE"); val != "" {
		cfg.ClientCAKeyFile = val
	}
	if val := os.Getenv("LFT_FORCE_CLIENT_CERT"); val != "" {
		cfg.ForceClientCert = strings.ToLower(val) == "true" || val == "1"
	}
	if val := os.Getenv("LFT_FORCE_PASSCODE"); val != "" {
		cfg.ForcePasscode = strings.ToLower(val) == "true" || val == "1"
	}
	if val := os.Getenv("LFT_FORCE_IP_WHITELIST"); val != "" {
		cfg.ForceIPWhitelist = strings.ToLower(val) == "true" || val == "1"
	}
	if val := os.Getenv("LFT_FORCE_MFA"); val != "" {
		cfg.ForceMFA = strings.ToLower(val) == "true" || val == "1"
	}
	if val := os.Getenv("LFT_DB_PATH"); val != "" {
		cfg.DBPath = val
	}
	if val := os.Getenv("LFT_GEOLITE2_DB_PATH"); val != "" {
		cfg.GeoLite2DBPath = val
	}
	if val := os.Getenv("LFT_COUNTRY_DB_PATH"); val != "" {
		cfg.CountryDBPath = val
	}
	if val := os.Getenv("LFT_SMTP_HOST"); val != "" {
		cfg.SMTPServer.Host = val
	}
	if val := os.Getenv("LFT_SMTP_PORT"); val != "" {
		if p, err := strconv.Atoi(val); err == nil {
			cfg.SMTPServer.Port = p
		}
	}
	if val := os.Getenv("LFT_SMTP_USERNAME"); val != "" {
		cfg.SMTPServer.Username = val
	}
	if val := os.Getenv("LFT_SMTP_PASSWORD"); val != "" {
		cfg.SMTPServer.Password = val
	}
	if val := os.Getenv("LFT_SMTP_FROM"); val != "" {
		cfg.SMTPServer.FromAddress = val
	}
	if val := os.Getenv("LFT_SLACK_APP_ID"); val != "" {
		cfg.SlackApp.AppID = val
	}
	if val := os.Getenv("LFT_SLACK_CLIENT_ID"); val != "" {
		cfg.SlackApp.ClientID = val
	}
	if val := os.Getenv("LFT_SLACK_CLIENT_SECRET"); val != "" {
		cfg.SlackApp.ClientSecret = val
	}
	if val := os.Getenv("LFT_SLACK_SIGNING_SECRET"); val != "" {
		cfg.SlackApp.SigningSecret = val
	}
	if val := os.Getenv("LFT_SLACK_VERIFICATION_TOKEN"); val != "" {
		cfg.SlackApp.VerificationToken = val
	}
	if val := os.Getenv("LFT_ADMIN_EMAIL"); val != "" {
		cfg.AdminNotificationEmail = val
	}
	if val := os.Getenv("LFT_OWNER_USER_ID"); val != "" {
		cfg.Owner.UserID = NormalizeEmail(val)
	}
	if val := os.Getenv("LFT_OWNER_NAME"); val != "" {
		cfg.Owner.Name = val
	}
	if val := os.Getenv("LFT_OWNER_ROLE"); val != "" {
		cfg.Owner.Role = val
	}
	if val := os.Getenv("LFT_ALLOWED_DOMAINS"); val != "" {
		domains := strings.Split(val, ",")
		for i, d := range domains {
			domains[i] = strings.ToLower(strings.TrimSpace(d))
		}
		cfg.AllowedEmailDomains = domains
	}

	if val := os.Getenv("LFT_INSECURE_SKIP_VERIFY"); val != "" {
		cfg.InsecureSkipVerify = strings.ToLower(val) == "true" || val == "1"
	}
	if val := os.Getenv("LFT_ENABLE_USER_PORTAL"); val != "" {
		cfg.EnableUserPortal = strings.ToLower(val) == "true" || val == "1"
	}
	if val := os.Getenv("LFT_PORTAL_URL"); val != "" {
		cfg.PortalURL = val
	}
	if val := os.Getenv("LFT_CONTROL_PLANE_URL"); val != "" {
		cfg.ControlPlaneURL = val
	}
	if val := os.Getenv("LFT_EDGE_TOKEN"); val != "" {
		cfg.EdgeToken = val
	}
	if val := os.Getenv("LFT_EDGE_SHUTDOWN_WARNING_MINUTES"); val != "" {
		if m, err := strconv.Atoi(val); err == nil {
			cfg.EdgeShutdownWarningMinutes = m
		}
	}
	if val := os.Getenv("LFT_EDGE_METRICS_INTERVAL_SECONDS"); val != "" {
		if secs, err := strconv.Atoi(val); err == nil {
			cfg.EdgeMetricsIntervalSeconds = secs
		}
	}
	if val := os.Getenv("LFT_PORTAL_SESSION_DURATION"); val != "" {
		if d, err := time.ParseDuration(val); err == nil {
			cfg.PortalSessionDuration = d
		}
	}
	if val := os.Getenv("LFT_PORTAL_SESSION_MAX_LIFETIME"); val != "" {
		if d, err := time.ParseDuration(val); err == nil {
			cfg.PortalSessionMaxLifetime = d
		}
	}
	if val := os.Getenv("LFT_MIN_CLIENT_VERSION"); val != "" {
		cfg.MinClientVersion = val
	}
	if val := os.Getenv("LFT_CLIENT_HEARTBEAT_INTERVAL"); val != "" {
		if d, err := time.ParseDuration(val); err == nil {
			cfg.ClientHeartbeatInterval = d
		}
	}
	if val := os.Getenv("LFT_MIN_CLIENT_VERSION_GRACE_DAYS"); val != "" {
		if days, err := strconv.Atoi(val); err == nil {
			cfg.MinClientVersionGraceDays = days
		}
	}
	if val := os.Getenv("LFT_MIN_CLIENT_VERSION_WARNING_DAYS"); val != "" {
		if days, err := strconv.Atoi(val); err == nil {
			cfg.MinClientVersionWarningDays = days
		}
	}
	if val := os.Getenv("LFT_LATEST_CLIENT_VERSION"); val != "" {
		cfg.LatestClientVersion = val
	}
	if val := os.Getenv("LFT_DOCKER_IMAGE"); val != "" {
		cfg.DockerImage = val
	}
	if val := os.Getenv("LFT_DEFAULT_MAX_RESERVATIONS"); val != "" {
		if limit, err := strconv.Atoi(val); err == nil {
			cfg.DefaultMaxReservations = limit
		}
	}
	if val := os.Getenv("LFT_DEFAULT_MAX_CUSTOM_DOMAINS"); val != "" {
		if limit, err := strconv.Atoi(val); err == nil {
			cfg.DefaultMaxCustomDomains = limit
		}
	}
	if val := os.Getenv("LFT_DEFAULT_MAX_ACTIVE_TUNNELS"); val != "" {
		if limit, err := strconv.Atoi(val); err == nil {
			cfg.DefaultMaxActiveTunnels = limit
		}
	}
	if val := os.Getenv("LFT_SUBDOMAIN_QUARANTINE_DAYS"); val != "" {
		if days, err := strconv.Atoi(val); err == nil {
			cfg.SubdomainQuarantineDays = days
		}
	}
	if val := os.Getenv("LFT_VISITOR_TIMEOUT"); val != "" {
		if d, err := time.ParseDuration(val); err == nil {
			cfg.VisitorTimeout = d
		}
	}
	if val := os.Getenv("LFT_POLICY_VERSION"); val != "" {
		cfg.PolicyVersion = val
	}
	if val := os.Getenv("LFT_POLICY_CONSENT_GRACE_DAYS"); val != "" {
		if days, err := strconv.Atoi(val); err == nil {
			cfg.PolicyConsentGraceDays = days
		}
	}
	if val := os.Getenv("LFT_POLICY_CONSENT_WARNING_DAYS"); val != "" {
		if days, err := strconv.Atoi(val); err == nil {
			cfg.PolicyConsentWarningDays = days
		}
	}
	if val := os.Getenv("LFT_POLICY_CONSENT_STOPS_ACTIVE_TUNNELS"); val != "" {
		cfg.PolicyConsentStopsActiveTunnels = strings.ToLower(val) == "true" || val == "1"
	}
	if val := os.Getenv("LFT_PAT_RETENTION_DAYS"); val != "" {
		if days, err := strconv.Atoi(val); err == nil {
			cfg.PATRetentionDays = days
		}
	}
	if val := os.Getenv("LFT_ENABLE_WAF"); val != "" {
		cfg.EnableWAF = strings.ToLower(val) == "true" || val == "1"
	}
	if val := os.Getenv("LFT_DISABLE_EMAIL_LOGIN"); val != "" {
		cfg.DisableEmailLogin = strings.ToLower(val) == "true" || val == "1"
	}
	if val := os.Getenv("LFT_DISABLE_NEW_REGISTRATIONS"); val != "" {
		cfg.DisableNewRegistrations = strings.ToLower(val) == "true" || val == "1"
	}
	if val := os.Getenv("LFT_DISABLE_CLIENT_DOWNLOADS"); val != "" {
		cfg.DisableClientDownloads = strings.ToLower(val) == "true" || val == "1"
	}
	if val := os.Getenv("LFT_DISABLE_BREW"); val != "" {
		cfg.DisableBrew = strings.ToLower(val) == "true" || val == "1"
	}
	if val := os.Getenv("LFT_DISABLE_SCOOP"); val != "" {
		cfg.DisableScoop = strings.ToLower(val) == "true" || val == "1"
	}
	if val := os.Getenv("LFT_DISABLE_API_RATE_LIMIT"); val != "" {
		cfg.DisableAPIRateLimit = strings.ToLower(val) == "true" || val == "1"
	}
	if val := os.Getenv("LFT_PROXY_HEADERS"); val != "" {
		var m map[string]string
		if strings.HasPrefix(strings.TrimSpace(val), "{") {
			if err := json.Unmarshal([]byte(val), &m); err == nil {
				cfg.ProxyHeaders = m
			}
		}
		if len(cfg.ProxyHeaders) == 0 {
			m = make(map[string]string)
			pairs := strings.Split(val, ",")
			for _, pair := range pairs {
				kv := strings.SplitN(pair, "=", 2)
				if len(kv) == 2 {
					m[strings.TrimSpace(kv[0])] = strings.TrimSpace(kv[1])
				}
			}
			if len(m) > 0 {
				cfg.ProxyHeaders = m
			}
		}
	}

	// Identity fields in their one form, whether they came from the YAML or the environment
	// (#2466). The environment overrides always were; the YAML was used exactly as written, so a
	// mixed-case owner was not recognised as the owner, an SSO sign-in created them a second
	// account, and a mixed-case domain admitted nobody.
	cfg.Owner.UserID = NormalizeEmail(cfg.Owner.UserID)
	for i, d := range cfg.AllowedEmailDomains {
		cfg.AllowedEmailDomains[i] = NormalizeEmail(d)
	}

	// Every admin alert -- new registrations, approval requests, IP bans, tunnel
	// offline -- is addressed to AdminNotificationEmail, and each send site returns
	// silently when it is empty. An operator who has configured owner.user_id has
	// already said who runs this gateway, so treat that as the destination rather than
	// notifying nobody and saying nothing about it.
	if cfg.AdminNotificationEmail == "" && cfg.Owner.UserID != "" {
		cfg.AdminNotificationEmail = cfg.Owner.UserID
		slog.Info(fmt.Sprintf("[Config] admin_notification_email is not set; defaulting admin alerts to owner.user_id (%s).", cfg.Owner.UserID))
	}
	if cfg.AdminNotificationEmail == "" {
		slog.Warn("[Config] Neither admin_notification_email nor owner.user_id is set -- admin alerts (new registrations, approval requests, IP bans) will not be sent to anyone.")
	}

	// Applied before validation so an override is held to the same three names as the file
	// (#2264). An env var that names a policy this gateway does not have is the same mistake
	// as a file that does, and gets the same refusal.
	applyNeverExpiresEnv(cfg)
	if err := cfg.NeverExpires.Validate(); err != nil {
		return nil, err
	}
	if err := validateAdminAlerts(cfg); err != nil {
		return nil, err
	}
	if err := validateSSOProviders(cfg); err != nil {
		return nil, err
	}
	if err := validateClassicPortalPath(cfg); err != nil {
		return nil, err
	}

	return cfg, nil
}

// classicPortalPathMinLength keeps the classic portal's path from being a word someone would try,
// and, as a side effect, off every exact path the gateway already routes (all shorter).
const classicPortalPathMinLength = 12

// classicPortalPathRoutedPrefix is the one prefix the gateway routes without a following slash:
// anything beginning /tunnel goes to the tunnel handler before a portal page is considered, so a
// classic portal there would be advertised to admins and never reached.
const classicPortalPathRoutedPrefix = "tunnel"

// validateClassicPortalPath normalises classic_portal_path to "/<segment>" and refuses one that
// is not a single, long segment (#2528).
func validateClassicPortalPath(cfg *ServerConfig) error {
	p := strings.TrimSpace(cfg.ClassicPortalPath)
	p = strings.TrimSuffix(strings.TrimPrefix(p, "/"), "/")
	if p == "" {
		cfg.ClassicPortalPath = ""
		return nil
	}
	for _, c := range p {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '-' && c != '_' {
			return fmt.Errorf("classic_portal_path %q: use one path segment of letters, digits, '-' and '_'", cfg.ClassicPortalPath)
		}
	}
	if len(p) < classicPortalPathMinLength {
		return fmt.Errorf("classic_portal_path %q: use at least %d characters, so the path cannot be guessed", cfg.ClassicPortalPath, classicPortalPathMinLength)
	}
	if strings.HasPrefix(p, classicPortalPathRoutedPrefix) {
		return fmt.Errorf("classic_portal_path %q: paths beginning /%s belong to the tunnel handler", cfg.ClassicPortalPath, classicPortalPathRoutedPrefix)
	}
	cfg.ClassicPortalPath = "/" + p
	return nil
}

// SaveClientConfig saves the client configuration to a YAML file.
func SaveClientConfig(path string, cfg *ClientConfig) error {
	if path == "" {
		path = ResolveDefaultConfigPath()
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}

	// Keep the previous file before truncating it (#2056). Every save rewrites the whole
	// document, so a caller that sends a partial one -- a form owning a subset of the fields,
	// a truncated request -- overwrites settings it never mentioned. Merge semantics in the
	// handlers are the fix; this is the net underneath them, and it costs one file copy.
	//
	// Best effort on purpose: a config that cannot be backed up is still a config the user
	// asked to save, and failing the save because the BACKUP failed would be a worse outcome
	// than the risk it guards. Mode 0600, matching the file it copies -- it holds the same
	// secrets.
	if existing, err := os.ReadFile(path); err == nil {
		if err := os.WriteFile(path+".bak", existing, 0600); err != nil {
			// Deliberately not fatal; see above.
			_ = err
		}
	}

	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	defer file.Close() //nolint:errcheck
	enc := yaml.NewEncoder(file)
	defer enc.Close() //nolint:errcheck

	// The whole in-memory config is written back, and it carries the token whichever source
	// resolved it, so anything the user kept OUT of this file lands back in it on the first
	// save (#1772). See clientTokenBelongsInConfigFile for the rule.
	if cfg.AuthToken != "" && !clientTokenBelongsInConfigFile(cfg) {
		redacted := *cfg
		redacted.AuthToken = ""
		return enc.Encode(&redacted)
	}
	return enc.Encode(cfg)
}

// clientTokenBelongsInConfigFile reports whether cfg's AuthToken may be written into
// auth_token: in the config file.
//
// The property, which SaveClientConfig is the single place that can enforce: **a token
// resolved from anywhere other than auth_token: in this very file must never be persisted
// into auth_token:.** LoadClientConfig will take a token from ~/.lfr-tunnel/token, from
// token_file:, from LFT_TOKEN_FILE, from ~/.config/lfr/secrets, or from LFT_CLIENT_TOKEN --
// and the Inspector's Settings tab and the tray GUI then save the whole config, so without
// this every one of those users has their PAT copied into the file they were told was safe to
// paste into a support thread. Nothing tells them. #1758 guarded only the token_file: case.
//
// **Unknown provenance is denied**, deliberately. A caller that sets AuthToken without saying
// where it came from gets a token that is not persisted -- a visible bug -- rather than one
// silently copied out of the user's token file, which is not. That makes the guard safe
// against a resolution path added later that forgets to set TokenSource, so it cannot be
// forgotten at a fifth call site the way a per-caller check could. The counterpart is
// SetInlineAuthToken, which is how a caller that genuinely authors a token says so.
func clientTokenBelongsInConfigFile(cfg *ClientConfig) bool {
	// A config that names token_file: has said the token lives elsewhere; token_file:
	// outranks an inline auth_token: on load, so writing one beside it would be both a leak
	// and dead weight (#1758). This is not subsumed by the TokenSource rule below: a token
	// typed into the Settings form of a config that names a token_file is authored, and would
	// otherwise be written into a key the next load ignores.
	if strings.TrimSpace(cfg.TokenFile) != "" {
		return false
	}
	return cfg.TokenSource == TokenSourceConfigFile
}

// SetInlineAuthToken records a token the user supplied for the config file itself -- the
// Inspector's and the tray GUI's Settings forms are the only things that do -- so that
// SaveClientConfig will persist it.
//
// Assigning AuthToken directly is deliberately not sufficient: see
// clientTokenBelongsInConfigFile for why unknown provenance is denied.
func (c *ClientConfig) SetInlineAuthToken(token string) {
	c.AuthToken = token
	c.TokenSource = TokenSourceConfigFile
}

// PreserveHostOn reports whether preserve_host is explicitly on. Unset reads as off, which is
// what the Settings forms show: their checkbox has two states and the third (automatic) is not
// "checked" (#2560).
func (c *ClientConfig) PreserveHostOn() bool {
	return c.PreserveHost != nil && *c.PreserveHost
}

// FormPreserveHost is the preserve_host a Settings form save leaves behind, given the current
// value and the checkbox the form sent (#2560).
//
// Checked is an explicit every-port on. Unchecked is unset, which is also what a false in the
// file means, so the stale false older saves wrote is dropped rather than carried forward.
// Neither can switch off Liferay detection: only preserve_host_auto: false does, and no form
// writes that key -- the save round-trips whatever the file already holds.
func FormPreserveHost(_ *bool, checked bool) *bool {
	if checked {
		on := true
		return &on
	}
	return nil
}

// ResolveDefaultConfigPath returns the canonical path to the user's config file.
func ResolveDefaultConfigPath() string {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return "client-config.yaml"
	}
	return filepath.Join(homeDir, ".lfr-tunnel", "config.yaml")
}

// LoadClientConfig loads the client configuration from a YAML file and/or environment variables.
//
// Contract: on success it returns a non-nil *ClientConfig and a nil error. **On every error it
// returns a nil config** -- the same shape as LoadServerConfig and every other loader here.
// Callers must not read the config without checking the error.
//
// The contract used to hold on two error paths in three. The token_file: branch returned its
// partially-populated config alongside the error, under a comment claiming that kept pkg/gui
// from dereferencing a nil -- a safety property the function did not have. An unopenable file
// and unparseable YAML both still returned nil, and unparseable YAML is the failure that was
// actually reported. #1771 fixed that caller (pkg/gui normalises the contract itself now), so
// nothing depends on the accommodation (#1777).
//
// nil rather than DefaultClientConfig() is the deliberate half of the choice. Returning a
// usable-looking config beside an error invites a caller to carry on with defaults it never
// asked for; it also means the error path hands out an object carrying AuthToken, TokenFile and
// TokenSource together, which is exactly the combination SaveClientConfig has to reason about to
// keep a token out of config.yaml (#1772). An error path that returns nothing cannot be saved.
//
// The contract is asserted, not just described -- a comment is what failed here.
// TestLoadClientConfigReturnsNilOnEveryErrorPath covers each cause behaviourally, and
// TestEveryConfigLoaderIsNilOnError enforces it structurally across every Load*Config in the
// package, so a new error path inherits the contract instead of having to remember it.
func LoadClientConfig(path string) (*ClientConfig, error) {
	cfg := DefaultClientConfig()

	if path == "" {
		defaultPath := ResolveDefaultConfigPath()
		if _, err := os.Stat(defaultPath); err == nil {
			path = defaultPath
		}
	}

	if path != "" {
		file, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		defer file.Close() //nolint:errcheck

		dec := yaml.NewDecoder(file)
		if err := dec.Decode(cfg); err != nil {
			return nil, err
		}
	}

	if cfg.AuthToken != "" {
		cfg.TokenSource = TokenSourceConfigFile
	}

	// 2. An explicit token_file: in the config file (#1758). Handled separately from the
	// implicit fallbacks below, and differently in both directions: it overrides an inline
	// auth_token: rather than deferring to it, and a path that cannot be read is an error
	// rather than a silent fall-through.
	//
	// LFT_TOKEN_FILE *moves* the token file -- that is already how
	// docs/client_configuration.md describes it -- so when it is set it replaces the
	// configured path. Environment above config file is the ladder's own rule; inventing the
	// opposite one here would make the key whose whole purpose is indirection the one key the
	// environment cannot redirect.
	if configured := strings.TrimSpace(cfg.TokenFile); configured != "" {
		tokenPath, source := expandClientHome(configured), "token_file"
		if env := strings.TrimSpace(os.Getenv("LFT_TOKEN_FILE")); env != "" {
			tokenPath, source = expandClientHome(env), "LFT_TOKEN_FILE"
		}
		token, err := readClientTokenFile(tokenPath)
		if err != nil {
			return nil, err
		}
		cfg.AuthToken = token
		cfg.TokenSource = fmt.Sprintf("%s (%s)", source, tokenPath)
	}

	// 2a. Implicit token file fallbacks, only when nothing above supplied a token. These are
	// guesses at where a token might be, so an absent or unreadable file is not an error.
	if cfg.AuthToken == "" {
		tokenFilePath := os.Getenv("LFT_TOKEN_FILE")
		source := "LFT_TOKEN_FILE"
		if tokenFilePath == "" {
			source = TokenSourceDefaultFile
			homeDir, err := os.UserHomeDir()
			if err == nil {
				tokenFilePath = filepath.Join(homeDir, ".lfr-tunnel", "token")
			}
		}
		if tokenFilePath != "" {
			if data, err := os.ReadFile(tokenFilePath); err == nil {
				content := string(data)
				if strings.Contains(content, "LFT_CLIENT_TOKEN") || strings.Contains(content, "LFT_TOKEN") {
					if val, parseErr := parseSecretsFile(tokenFilePath); parseErr == nil && val != "" {
						cfg.AuthToken = val
					}
				} else {
					cfg.AuthToken = strings.TrimSpace(content)
				}

				if cfg.AuthToken != "" {
					cfg.TokenSource = fmt.Sprintf("%s (%s)", source, tokenFilePath)
				}
				checkInsecurePermissions(tokenFilePath, "Token")
			}
		}
	}

	// 2b. Load from LDM secrets file if still empty
	if cfg.AuthToken == "" {
		homeDir, err := os.UserHomeDir()
		if err == nil {
			paths := []string{
				filepath.Join(homeDir, ".config", "lfr", "secrets"),
				filepath.Join(homeDir, ".config", "lfr", "secrets.ps1"),
			}
			for _, p := range paths {
				if val, parseErr := parseSecretsFile(p); parseErr == nil && val != "" {
					cfg.AuthToken = val
					cfg.TokenSource = fmt.Sprintf("%s (%s)", TokenSourceLDMFile, p)
					checkInsecurePermissions(p, "Secrets")
					break
				}
			}
		}
	}

	// Environment variable overrides
	if val := os.Getenv("LFT_CLIENT_SERVER"); val != "" {
		cfg.ServerURL = val
	} else if val := os.Getenv("LFT_SERVER_URL"); val != "" {
		cfg.ServerURL = val
	} else if val := os.Getenv("LFT_SERVER"); val != "" {
		cfg.ServerURL = val
	}

	if val := os.Getenv("LFT_CLIENT_TOKEN"); val != "" {
		cfg.AuthToken = val
		cfg.TokenSource = TokenSourceClientTokenEnv
	} else if val := os.Getenv("LFT_TOKEN"); val != "" {
		cfg.AuthToken = val
		cfg.TokenSource = "LFT_TOKEN environment variable"
	}

	if val := os.Getenv("LFT_CLIENT_SUBDOMAIN"); val != "" {
		cfg.Subdomain = cleanSubdomainPrefix(val)
	} else if val := os.Getenv("LFT_SUBDOMAIN"); val != "" {
		cfg.Subdomain = cleanSubdomainPrefix(val)
	}

	// Malformed is an error, never ignored (#2477): ignoring it left the file's ports, or
	// discovery's, in force while the user believed they had chosen.
	if val := os.Getenv("LFT_CLIENT_PORTS"); strings.TrimSpace(val) != "" {
		ports, err := ParsePortList("LFT_CLIENT_PORTS", val)
		if err != nil {
			cfg.PortsEnvErr = err
		} else {
			cfg.Ports = ports
		}
	}

	if val := os.Getenv("LFT_TARGET_HOST"); val != "" {
		cfg.TargetHost = cleanTargetHost(val)
	}

	if val := os.Getenv("LFT_CLIENT_PASSCODE"); val != "" {
		cfg.Passcode = val
	} else if val := os.Getenv("LFT_PASSCODE"); val != "" {
		cfg.Passcode = val
	}

	if val := os.Getenv("LFT_CLIENT_WHITELIST_IPS"); val != "" {
		cfg.WhitelistIPs = val
	} else if val := os.Getenv("LFT_WHITELIST_IPS"); val != "" {
		cfg.WhitelistIPs = val
	}

	if val := os.Getenv("LFT_CLIENT_REGION"); val != "" {
		cfg.Region = val
	} else if val := os.Getenv("LFT_REGION"); val != "" {
		cfg.Region = val
	}

	if val := os.Getenv("LFT_CLIENT_CUSTOM_DOMAIN"); val != "" {
		cfg.CustomDomain = val
	} else if val := os.Getenv("LFT_CUSTOM_DOMAIN"); val != "" {
		cfg.CustomDomain = val
	}

	if val := os.Getenv("LFT_CLIENT_LATENCY"); val != "" {
		if d, err := time.ParseDuration(val); err == nil {
			cfg.Latency = d
		}
	} else if val := os.Getenv("LFT_LATENCY"); val != "" {
		if d, err := time.ParseDuration(val); err == nil {
			cfg.Latency = d
		}
	}

	if val := os.Getenv("LFT_CLIENT_BANDWIDTH"); val != "" {
		cfg.Bandwidth = val
	} else if val := os.Getenv("LFT_BANDWIDTH"); val != "" {
		cfg.Bandwidth = val
	}
	// Only an explicit affirmative turns it on. An unset or unparseable value leaves the
	// config-file setting alone rather than reading as "yes": the whole point of an opt-in is
	// that ambiguity resolves to OFF.
	if val := os.Getenv("LFT_AUTO_UPGRADE"); val != "" {
		switch strings.ToLower(strings.TrimSpace(val)) {
		case "true", "1", "yes", "on":
			cfg.AutoUpgrade = true
		case "false", "0", "no", "off":
			cfg.AutoUpgrade = false
		}
	}

	return cfg, nil
}

// cleanSubdomainPrefix extracts the subdomain from a URL or hostname.
func cleanSubdomainPrefix(val string) string {
	val = strings.TrimSpace(val)
	val = strings.TrimPrefix(val, "http://")
	val = strings.TrimPrefix(val, "https://")
	if idx := strings.Index(val, "."); idx != -1 {
		val = val[:idx]
	}
	return val
}

// PortListForm is the accepted form of a local port list, for error messages.
const PortListForm = "each port must be a whole number 1-65535, separated by commas (e.g. 8080,3000)"

// ParsePortList parses a comma-separated list of local ports, as given to -ports or
// LFT_CLIENT_PORTS. source names where the value came from, for the error message.
//
// Strict on purpose (#2477). It used to keep whatever strconv.Atoi accepted and drop the
// rest, so `-ports 9999:80` parsed to an empty list, the caller fell through to discovery and
// finally to 8080, and the tunnel published whatever happened to be listening there. Any part
// that is not a port is now an error naming that part: one typo must stop the client, never
// publish a different app. Whitespace around a part is tolerated, as it always was.
func ParsePortList(source, value string) ([]int, error) {
	var ports []int
	for _, part := range strings.Split(value, ",") {
		part = strings.TrimSpace(part)
		p, err := strconv.Atoi(part)
		if !isPortNumber(part) || err != nil || p < 1 || p > 65535 {
			return nil, fmt.Errorf("invalid port %q in %s %q: %s", part, source, value, PortListForm)
		}
		ports = append(ports, p)
	}
	return ports, nil
}

// isPortNumber reports whether s is a non-empty run of ASCII digits. strconv.Atoi alone would
// also take a sign ("+8080", "-1").
func isPortNumber(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// cleanTargetHost extracts the hostname/IP from a URL (e.g. http://liferay:8080 -> liferay)
// or returns the original string if it is already a plain hostname/IP.
func cleanTargetHost(target string) string {
	if target == "" {
		return ""
	}
	// If it doesn't contain a scheme prefix, prepend a dummy scheme to allow url.Parse to work
	uStr := target
	if !strings.Contains(uStr, "://") {
		uStr = "http://" + uStr
	}
	u, err := url.Parse(uStr)
	if err == nil && u.Hostname() != "" {
		return u.Hostname()
	}
	return target
}

// parseSecretsFile reads a restricted shell script or PowerShell file line by line
// and parses LFT_CLIENT_TOKEN or LFT_TOKEN variables.
func parseSecretsFile(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close() //nolint:errcheck

	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		// Strip export syntax: export KEY=VALUE
		if strings.HasPrefix(line, "export ") {
			line = strings.TrimPrefix(line, "export ")
			line = strings.TrimSpace(line)
		}

		// Strip PowerShell environment syntax: $env:KEY=VALUE
		if strings.HasPrefix(line, "$env:") {
			line = strings.TrimPrefix(line, "$env:")
			line = strings.TrimSpace(line)
		}

		// Split on first '='
		parts := strings.SplitN(line, "=", 2)
		if len(parts) != 2 {
			continue
		}
		key := strings.TrimSpace(parts[0])
		val := strings.TrimSpace(parts[1])

		if key == "LFT_CLIENT_TOKEN" || key == "LFT_TOKEN" {
			// Strip surrounding quotes
			if (strings.HasPrefix(val, "\"") && strings.HasSuffix(val, "\"")) ||
				(strings.HasPrefix(val, "'") && strings.HasSuffix(val, "'")) {
				if len(val) >= 2 {
					val = val[1 : len(val)-1]
				}
			}
			return val, nil
		}
	}
	return "", scanner.Err()
}

// expandClientHome expands a leading ~ against the user's home directory, the way a shell
// would. token_file: and log_dir: are both paths people type by hand into YAML, where no shell
// is present to do it for them.
func expandClientHome(path string) string {
	if path != "~" && !strings.HasPrefix(path, "~/") && !strings.HasPrefix(path, `~\`) {
		return path
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return path
	}
	if path == "~" {
		return home
	}
	return filepath.Join(home, path[2:])
}

// readClientTokenFile reads the token out of an explicitly configured token_file (#1758).
//
// It accepts both shapes the client already writes and reads: a bare token on its own line, and
// the `LFT_CLIENT_TOKEN=<token>` env-file form `lfr-tunnel login` produces. Surrounding
// whitespace is stripped in both cases -- a file written with `echo`, or edited in any editor
// that terminates the last line, ends in a newline, and a token with a trailing \n fails
// authentication with no hint as to why.
//
// Every error names the path and says what the file was expected to contain. None of them
// includes the file's contents: this error reaches a terminal and, from there, a support thread.
func readClientTokenFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("token_file %s does not exist -- it must contain your "+
				"Personal Access Token, either on its own line or as LFT_CLIENT_TOKEN=<token>. "+
				"`lfr-tunnel login` writes one to ~/.lfr-tunnel/token", path)
		}
		return "", fmt.Errorf("token_file %s could not be read (%v) -- it must be readable by "+
			"you and contain your Personal Access Token", path, err)
	}

	content := string(data)
	token := strings.TrimSpace(content)
	if strings.Contains(content, "LFT_CLIENT_TOKEN") || strings.Contains(content, "LFT_TOKEN") {
		val, parseErr := parseSecretsFile(path)
		if parseErr != nil {
			return "", fmt.Errorf("token_file %s looks like an environment file but could not "+
				"be parsed (%v) -- it must contain a line reading LFT_CLIENT_TOKEN=<token>", path, parseErr)
		}
		token = val
	}

	if token == "" {
		return "", fmt.Errorf("token_file %s is empty -- it must contain your Personal Access "+
			"Token, either on its own line or as LFT_CLIENT_TOKEN=<token>", path)
	}

	// Warn rather than refuse, matching every other credential file this client reads. See
	// checkInsecurePermissions.
	checkInsecurePermissions(path, "Token")
	return token, nil
}

// checkInsecurePermissions checks if a file has insecure permissions (0077 mask check) on Unix systems.
//
// It warns; it does not refuse. Refusing would be the ~/.ssh precedent, but it is the wrong
// trade here: a token file created with a default 022 umask is 0644, so `echo $TOKEN >
// ~/.lfr-tunnel/token` would become a hard failure, and the way out of a hard failure is to put
// the token back inline in config.yaml -- whose permissions nothing checks at all. Refusing
// would also make the same file fatal when reached through token_file: and merely noisy when
// reached through LFT_TOKEN_FILE, which is not a distinction anyone could predict.
func checkInsecurePermissions(path string, label string) {
	if runtime.GOOS == "windows" {
		return
	}
	if info, err := os.Stat(path); err == nil {
		if info.Mode().Perm()&0077 != 0 {
			fmt.Fprintf(os.Stderr, "Warning: %s file %s has insecure permissions %04o. For security, run 'chmod 600 %s'\n", label, path, info.Mode().Perm(), path)
		}
	}
}

// allowUnknownKeysEnv names the escape hatch for a rollback.
//
// The hazard is real and one-directional: add a key for a new gateway, roll the BINARY back, and
// a strict decoder refuses to start -- during an incident, on the node that is a deliberate
// single point of failure. Refusing to start is worse than ignoring a key, so the operator gets
// a way out that is named and logged rather than a surprise.
const allowUnknownKeysEnv = "LFT_ALLOW_UNKNOWN_CONFIG_KEYS"

// allowUnknownConfigKeys reports whether unknown keys should be skipped rather than rejected.
func allowUnknownConfigKeys() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv(allowUnknownKeysEnv)), "true")
}

// LoginReplacesToken reports whether `lfr-tunnel login` would replace a token read from source.
// Login writes ~/.lfr-tunnel/token, which is read only when nothing above it in the loader's
// ladder supplied a token -- so it replaces the token it was read from, and LDM's credentials
// file, which is consulted only after it. Everything else outranks it. One definition, used by
// both the tunnel's 401 advice and `doctor`, so the two cannot disagree (#2593).
func LoginReplacesToken(source string) bool {
	return strings.HasPrefix(source, TokenSourceDefaultFile+" (") ||
		strings.HasPrefix(source, TokenSourceLDMFile+" (")
}
