package db

import (
	"errors"
	"time"
)

var (
	ErrNotFound = errors.New("not found")
	// ErrStateChanged means a conditional write matched no row: the record is gone, or it is
	// no longer in the state the caller believed it was (#2267). Distinct from ErrNotFound
	// because the caller usually wants to re-read and say which it was.
	ErrStateChanged = errors.New("record is not in the expected state")
	// ErrRowUnreadable means a row was FOUND but could not be scanned (#2347). Distinct from a
	// failed lookup, because the server answers those differently and must not answer one way
	// only for a record that exists.
	ErrRowUnreadable = errors.New("record exists but could not be read")
)

type AuditEntry struct {
	ID         int64     `json:"id"`
	ActorID    string    `json:"actor_id"`
	Action     string    `json:"action"`
	TargetType string    `json:"target_type"`
	TargetID   string    `json:"target_id"`
	Details    string    `json:"details"`
	IPAddress  string    `json:"ip_address"`
	CreatedAt  time.Time `json:"created_at"`
}

type TunnelMetric struct {
	ID              int64     `json:"id"`
	UserID          string    `json:"user_id"`
	SubdomainPrefix string    `json:"subdomain_prefix"`
	FullHost        string    `json:"full_host"`
	BytesIn         int64     `json:"bytes_in"`
	BytesOut        int64     `json:"bytes_out"`
	ConnectedAt     time.Time `json:"connected_at"`
	RecordedAt      time.Time `json:"recorded_at"`
	NodeID          string    `json:"node_id"`
}

type MagicLink struct {
	ID        int        `json:"id"`
	Email     string     `json:"email"`
	TokenHash string     `json:"-"`
	ClientIP  string     `json:"client_ip"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt time.Time  `json:"expires_at"`
	UsedAt    *time.Time `json:"used_at"`
}

// ActionPortalVisit records that someone loaded the portal. It is analytics rather than an
// administrative or security event, which is why the audit log hides it by default (#1208).
const ActionPortalVisit = "portal.visit"

type AuditFilter struct {
	ActorID  string
	Action   string
	TargetID string
	Limit    int
	Offset   int
	// IncludeRoutine keeps routine page-view entries in the results. Off by default: the
	// audit log is a record of administrative and security events, and dozens of near
	// identical visit rows bury the events someone opened it to find.
	IncludeRoutine bool
}

type User struct {
	ID                string     `json:"id"`
	Email             string     `json:"email"`
	FirstName         string     `json:"first_name"`
	LastName          string     `json:"last_name"`
	PreferredName     string     `json:"preferred_name"`
	Role              string     `json:"role"`
	Status            UserStatus `json:"status"`
	VerificationToken string     `json:"-"`
	ApprovalToken     string     `json:"-"`
	ClaimToken        string     `json:"-"`
	Timezone          string     `json:"timezone"`
	AuthMethod        string     `json:"auth_method"`
	PreferredDomain   string     `json:"preferred_domain"`
	ThemePreference   string     `json:"theme_preference"`
	NotificationPrefs string     `json:"notification_prefs"`
	CreatedAt         time.Time  `json:"created_at"`
	UpdatedAt         time.Time  `json:"updated_at"`
	LastLoginAt       *time.Time `json:"last_login_at"`
	LastLoginIP       string     `json:"last_login_ip"`
	LastClientVersion string     `json:"last_client_version"`
	LastClientOS      string     `json:"last_client_os"`
	TOTPSecret        string     `json:"-"`
	TOTPEnabled       bool       `json:"totp_enabled"`
	PolicyConsentAt   *time.Time `json:"policy_consent_at,omitempty"`
	// DiagnosticsConsentAt is when this user last turned diagnostic log sharing ON.
	// NULL means it is off, and NULL is the only default there is: an account that
	// predates the setting has never been asked, and "never asked" is not consent
	// (#1696). Nothing backfills this column.
	//
	// A nullable timestamp rather than a bool so the instant of the grant is part of
	// the record -- and so an explicit "declined" state could be added later without
	// a migration, should the support burden ever justify one.
	DiagnosticsConsentAt *time.Time `json:"diagnostics_consent_at,omitempty"`
	LanguagePreference   string     `json:"language_preference"`
	SubdomainStyle       string     `json:"subdomain_style"`
	RateLimit            int        `json:"rate_limit"`
	MaxReservations      *int       `json:"max_reservations,omitempty"`
	MaxCustomDomains     *int       `json:"max_custom_domains,omitempty"`
	MaxTunnels           *int       `json:"max_tunnels,omitempty"`
	// BandwidthQuotaBytes is this user's own cumulative bandwidth allowance for the
	// enforcement period, in bytes (#1959). It is the most specific of three levels --
	// per-user beats per-role beats the global default -- and is the escape hatch an
	// administrator uses to accommodate a genuine need without a deploy.
	//
	// nil means "not overridden", NOT "unlimited": resolution falls through to the role
	// setting and then to the global default. A value of 0 means unlimited for this user
	// specifically, which is how an exemption is expressed.
	BandwidthQuotaBytes *int64 `json:"bandwidth_quota_bytes,omitempty"`
	OnboardingStatus    string `json:"onboarding_status"`
	OnboardingLastStep  string `json:"onboarding_last_step"`
	OnboardingReruns    int    `json:"onboarding_reruns"`
}

// UserBandwidthUsage is one user's recorded traffic over a period, as the quota enforcer
// reads it (#1959).
//
// In and out are kept apart all the way to the caller rather than summed in SQL. The
// ENFORCED number is the total -- that is the fairness measure the issue's title asks for,
// and the one that cannot be gamed by a user who pulls heavily inbound -- but egress is
// what maps to the AWS invoice, so it has to remain separately visible wherever the quota
// is reported. Summing in the query would throw that half away at the point it is cheapest
// to keep.
type UserBandwidthUsage struct {
	UserID   string `json:"user_id"`
	BytesIn  int64  `json:"bytes_in"`
	BytesOut int64  `json:"bytes_out"`
}

// Total is the enforced measure: everything the user moved, in both directions.
func (u UserBandwidthUsage) Total() int64 { return u.BytesIn + u.BytesOut }

type SubdomainReservation struct {
	ID                 int64      `json:"id"`
	UserID             string     `json:"user_id"`
	Subdomain          string     `json:"subdomain"`
	Domain             string     `json:"domain"`
	ExpiresAt          *time.Time `json:"expires_at,omitempty"`
	ExtensionRequested bool       `json:"extension_requested"`
	Passcode           string     `json:"passcode"`
	WhitelistIPs       string     `json:"whitelist_ips"`
	AccessMode         string     `json:"access_mode"`
	// ScanRequestBodies opts this tunnel in to the WAF's request-body rules (#2691).
	ScanRequestBodies bool      `json:"scan_request_bodies"`
	ExpiryWarningSent int       `json:"expiry_warning_sent"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
}

type SubdomainACL struct {
	ID        int64      `json:"id"`
	Subdomain string     `json:"subdomain"`
	Domain    string     `json:"domain"`
	Identity  string     `json:"identity"`
	Name      string     `json:"name"`
	Email     string     `json:"email"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
}

type GuestInvitation struct {
	ID        int64      `json:"id"`
	Token     string     `json:"token"`
	Subdomain string     `json:"subdomain"`
	Domain    string     `json:"domain"`
	Name      string     `json:"name"`
	Email     string     `json:"email"`
	ExpiresAt time.Time  `json:"expires_at"`
	CreatedBy string     `json:"created_by"`
	ClaimedAt *time.Time `json:"claimed_at,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
}

type PersonalAccessToken struct {
	ID          int64      `json:"id"`
	UserID      string     `json:"user_id"`
	TokenHash   string     `json:"-"`
	TokenPrefix string     `json:"token_prefix"`
	Name        string     `json:"name"`
	ExpiresAt   *time.Time `json:"expires_at,omitempty"`
	RevokedAt   *time.Time `json:"revoked_at,omitempty"`
	LastUsedAt  *time.Time `json:"last_used_at,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	// PermanenceState is where a request to make this token never expire has got to:
	// PATPermanenceNone, Pending, Granted or Denied (#2267). Only ever set where the
	// operator's never_expires.tokens policy is "approval".
	//
	// Serialised so both portal arms can show the holder that they asked and what came of it.
	// Empty is omitted, which keeps every token created before this indistinguishable from one
	// whose holder never asked -- because that is what they are.
	PermanenceState string `json:"permanence_state,omitempty"`
}

type GatewayRun struct {
	ID        int64      `json:"id"`
	StartTime time.Time  `json:"start_time"`
	EndTime   *time.Time `json:"end_time"`
}

type BlacklistEntry struct {
	IPAddress string    `json:"ip_address"`
	Reason    string    `json:"reason"`
	CreatedAt time.Time `json:"created_at"`
	// ExpiresAt is nil for a ban that never expires -- which is what a manual ban by an admin
	// is. Automatic bans carry a real expiry (#1353).
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	// BanCount is how many times this address has been auto-banned, and drives the escalating
	// ban time. It survives expiry, so a repeat offender does not start from zero each time.
	BanCount int `json:"ban_count"`
}

// VanityDomainStatus tracks a custom/vanity domain's provisioning progress through the
// stages runVanityDomainHook and lfr-vanity-hook.sh actually go through (see issue #964).
// Each stage field is nil until that stage is reached -- the portal renders that as an
// open/grey icon, and a set timestamp as a green tick (with the timestamp itself shown in
// the hover tooltip). One row per domain: a fresh "add" attempt resets every field below
// RequestedAt rather than appending a new row, so this always reflects the current attempt,
// not a historical log of every past one.
type VanityDomainStatus struct {
	FullHost      string     `json:"full_host"`
	UserID        string     `json:"user_id"`
	RequestedAt   *time.Time `json:"requested_at"`
	NginxConfigAt *time.Time `json:"nginx_config_at"`
	CertIssuedAt  *time.Time `json:"cert_issued_at"`
	LiveAt        *time.Time `json:"live_at"`
	FailedStage   string     `json:"failed_stage,omitempty"`
	ErrorMessage  string     `json:"error_message,omitempty"`
	UpdatedAt     time.Time  `json:"updated_at"`
}

type DailyBandwidth struct {
	Date     string `json:"date"`
	BytesIn  int64  `json:"bytes_in"`
	BytesOut int64  `json:"bytes_out"`
}

type UserBandwidth struct {
	Email    string `json:"email"`
	BytesIn  int64  `json:"bytes_in"`
	BytesOut int64  `json:"bytes_out"`
}

type TunnelBandwidth struct {
	FullHost string `json:"full_host"`
	BytesIn  int64  `json:"bytes_in"`
	BytesOut int64  `json:"bytes_out"`
}

type PortalUsageStats struct {
	Version string `json:"version"`
	Count   int    `json:"count"`
}

type GlobalAnalytics struct {
	Daily            []DailyBandwidth   `json:"daily"`
	TopUsers         []UserBandwidth    `json:"top_users"`
	TopTunnels       []TunnelBandwidth  `json:"top_tunnels"`
	PortalStats      []PortalUsageStats `json:"portal_stats"`
	NodeDistribution map[string]int     `json:"node_distribution"`
	NodeDaily        []NodeDailySession `json:"node_daily"`
	NodeTotals       []NodeBandwidth    `json:"node_totals"`
	Totals           BandwidthTotals    `json:"totals"`
}

// BandwidthTotals is what the selected period adds up to, computed by the same query the
// breakdowns are (#1981).
//
// It exists because neither portal had a total at all -- only daily series and top-N charts --
// so "how much traffic last week versus this week" was a question the screen could not answer,
// and the ~54x inflation the #1970 watermark bug left in tunnel_metrics was invisible on it.
type BandwidthTotals struct {
	BytesIn  int64 `json:"bytes_in"`
	BytesOut int64 `json:"bytes_out"`
	Sessions int   `json:"sessions"`
}

// NodeBandwidth is one gateway's share of the selected period.
//
// NodeDistribution is a live snapshot of who holds a lease right now and NodeDaily is a session
// count per day; neither says how many bytes a gateway moved in the window being shown. That is
// the figure a stalled reporting path shows up in -- #1958/#1970 was exactly an edge whose bytes
// stopped being recorded, and with no period and no per-node bytes it read as a flat all-time
// number rather than as a drop (#1981).
type NodeBandwidth struct {
	NodeID   string `json:"node_id"`
	BytesIn  int64  `json:"bytes_in"`
	BytesOut int64  `json:"bytes_out"`
	Sessions int    `json:"sessions"`
}

// NodeDailySession is the number of distinct tunnel sessions a gateway carried on one
// day. NodeDistribution above is the live snapshot; this is the history beside it,
// because the signal worth seeing is an edge that has *stopped* receiving sessions, and a
// snapshot cannot show that -- a scheduled power window and a dead control channel look
// identical in one, and obviously different over time (#1150).
type NodeDailySession struct {
	Date     string `json:"date"`
	NodeID   string `json:"node_id"`
	Sessions int    `json:"sessions"`
}

type UserAnalytics struct {
	Daily   []DailyBandwidth  `json:"daily"`
	Tunnels []TunnelBandwidth `json:"tunnels"`
}

type ClientVersionStats struct {
	Version string `json:"version"`
	OS      string `json:"os"`
	Count   int    `json:"count"`
}
