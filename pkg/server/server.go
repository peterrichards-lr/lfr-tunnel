package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"embed"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"html/template"
	"log"
	"log/slog"
	mathrand "math/rand"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	texttemplate "text/template"
	"time"

	"golang.org/x/time/rate"

	"lfr-tunnel/pkg/config"
	"lfr-tunnel/pkg/db"
	"lfr-tunnel/pkg/geo"
	"lfr-tunnel/pkg/mail"
	"lfr-tunnel/pkg/nginx"
	"lfr-tunnel/pkg/provisioner"
	"lfr-tunnel/pkg/webhook"

	"github.com/gorilla/websocket"
	chserver "github.com/jpillora/chisel/server"
)

//go:embed dashboard.html
var dashboardHTML string

//go:embed static/*
var staticFS embed.FS

//go:embed templates/*
var templatesFS embed.FS

//go:embed ui-dist/*
var uiDistFS embed.FS

// RegisterRequest represents the JSON request payload for registering a tunnel.
type RegisterRequest struct {
	SubdomainPrefix string            `json:"subdomain_prefix"`
	CustomDomain    string            `json:"custom_domain,omitempty"`
	Ports           []PortMapping     `json:"ports"`
	AuthToken       string            `json:"auth_token"`
	RateLimit       int               `json:"rate_limit,omitempty"`
	BasicAuth       string            `json:"basic_auth,omitempty"`
	AddedHeaders    map[string]string `json:"added_headers,omitempty"`
	ClientVersion   string            `json:"client_version,omitempty"`
	ClientOS        string            `json:"client_os,omitempty"`
	Passcode        string            `json:"passcode,omitempty"`
	WhitelistIPs    string            `json:"whitelist_ips,omitempty"`
	// RegionProbes are the latency measurements the client took to choose a gateway (#1151).
	// Optional: an older client sends none, and a client with reporting turned off sends none.
	RegionProbes []RegionProbe `json:"region_probes,omitempty"`
	// RegionSource is how the client chose this gateway, as a regionvocab token (#1922). A
	// pinned client runs no probe, so it already sends an empty RegionProbes -- identical to
	// a client with reporting off or one too old to send any. This field is what separates
	// them. Optional; absent means unknown and must not be counted as anything.
	RegionSource string `json:"region_source,omitempty"`

	// How the client was STARTED, so the portal can say why a tunnel is where it is (#2148).
	//
	// LaunchFlags are the names of flags actually given -- never their values. -passcode,
	// -basic-auth and -token all arrive as flags, so a record carrying values would be the
	// credential leak #2135 and #2137 just closed. A name is not a secret.
	//
	// LaunchOverrides answers a different question: which flag or ENV VAR claimed each config
	// setting, which flags alone cannot say. Its values are flag and env-var names too.
	//
	// Both empty from a client that predates this, which reads as "nothing to say".
	LaunchFlags     []string          `json:"launch_flags,omitempty"`
	LaunchOverrides map[string]string `json:"launch_overrides,omitempty"`
}

// RegionProbe is one client's measurement of one advertised region (#1151).
type RegionProbe struct {
	Region      string `json:"region"`
	RTTMs       int    `json:"rtt_ms,omitempty"`
	Unreachable bool   `json:"unreachable,omitempty"`
}

// RegisterResponse represents the JSON response payload.
type RegisterResponse struct {
	Status             string   `json:"status"`
	SessionToken       string   `json:"session_token,omitempty"`
	SubdomainPrefix    string   `json:"subdomain_prefix,omitempty"`
	Remotes            []string `json:"remotes,omitempty"`
	Domains            []string `json:"domains,omitempty"`
	Error              string   `json:"error,omitempty"`
	Warning            string   `json:"warning,omitempty"`
	PortalURL          string   `json:"portal_url,omitempty"`
	LanguagePreference string   `json:"language_preference,omitempty"`
	ThemePreference    string   `json:"theme_preference,omitempty"`
	ServerVersion      string   `json:"server_version,omitempty"`
	// The serving gateway's own scheduled downtime, when it has one (#1275). Sent so a
	// client pinned with -server -- which never fails over, by design -- can be told up
	// front that this gateway will go away, rather than discovering it when the tunnel
	// drops.
	//
	// NodeStopsInSeconds is computed here rather than left to the client: working it out
	// needs time.LoadLocation, and the tz database is not reliably present on every client
	// platform. The time and zone are sent alongside purely so the message can name them.
	// PolicyConsent carries this user's standing against the current policy version
	// (#1707). It rides the registration response because the client's copy has to come
	// from an AUTHENTICATED exchange -- /api/version already advertises
	// enforce_policy_consent, but it is unauthenticated and this is per-user.
	//
	// Present on a refusal too: the 403 that stops a new tunnel carries the same block, so
	// the client can say what must be accepted and where, rather than only that it was
	// rejected.
	PolicyConsent *ConsentState `json:"policy_consent,omitempty"`
	// MinVersion carries this client's standing against this gateway's minimum version
	// (#1988). A separate block from PolicyConsent rather than a field on it: the two
	// obligations expire independently and are fixed in different places -- one in the
	// portal, one with `lfr-tunnel -upgrade` -- so folding them together would tell a user
	// the wrong remedy.
	//
	// Present on the refusal too, for the same reason consent is: a client told only that it
	// was rejected has nothing to act on.
	MinVersion *MinVersionState `json:"min_version,omitempty"`
	// TokenExpiresAt is when the token this client registered with stops working, RFC 3339,
	// and TokenExpiryWarningDays is how far ahead of that the client should start saying so
	// (#2344). Both are sent only on success, to a caller that has just proved it holds the
	// token, so neither tells anyone anything about a token they do not have. Omitted for a
	// token that never expires; an older gateway omits both.
	TokenExpiresAt         string `json:"token_expires_at,omitempty"`
	TokenExpiryWarningDays int    `json:"token_expiry_warning_days,omitempty"`
	NodeStopsInSeconds     int    `json:"node_stops_in_seconds,omitempty"`
	NodeStopTime           string `json:"node_stop_time,omitempty"`
	NodeTimezone           string `json:"node_timezone,omitempty"`
	// The reservation's access control, so the client can SHOW it (#2130).
	//
	// It could not before. The client set AccessMode to the literal "or" at startup and read
	// the passcode and whitelist out of its own config file, so the Inspector's Access Control
	// panel described the local machine and a constant -- never the tunnel. Saving from that
	// panel then posted the constant, silently rewriting a reservation set to "and" into "or"
	// and widening access for someone who only meant to change the passcode.
	//
	// Passcode is the MASK, never the stored hash. PasscodeMask already means "unchanged" on
	// the way back in, so a panel that round-trips it cannot re-hash a hash -- the defect
	// #2103 fixed on the portal side, not reintroduced here.
	AccessMode   string `json:"access_mode,omitempty"`
	WhitelistIPs string `json:"whitelist_ips,omitempty"`
	Passcode     string `json:"passcode,omitempty"`
}

// CheckSubdomainResponse represents the JSON response payload for subdomain checks.
type CheckSubdomainResponse struct {
	Available bool   `json:"available"`
	Subdomain string `json:"subdomain"`
	// Domain is the domain the answer is about, when it is about exactly one (#2562). Absent
	// from gateways older than that, which also ignored the `domain` parameter.
	Domain      string   `json:"domain,omitempty"`
	Reason      string   `json:"reason,omitempty"`
	Suggestions []string `json:"suggestions,omitempty"`
	// Reservation is what registering this available name would mean for the asker: "yours",
	// "automatic", "required" (reserve it in the portal first) or "quota" (#2615). Absent when the
	// name is unavailable, when the answer covers several domains, and from older gateways.
	Reservation string `json:"reservation,omitempty"`
}

// ipLimiter wraps a rate.Limiter and a lastSeen timestamp for stale entry cleanup.
type ipLimiter struct {
	limiter  *rate.Limiter
	lastSeen time.Time
}

// ipViolations counts how often one address has been refused by the rate limiter, and when it
// last was (#1327).
//
// It used to be a bare int that only ever went up. The limiter behind it is evicted after an
// hour idle, but the count outlived it for the life of the process, so the 50-violation
// auto-ban meant "50 violations ever" rather than "50 violations recently". An address that
// collected 49 over a period of months was banned by a single refused request today, with no
// burst and nothing abusive in between -- a shared corporate NAT egress in front of a team is
// exactly that shape.
type ipViolations struct {
	count    int
	lastSeen time.Time
}

// violationWindow is how long a violation counts towards the auto-ban threshold. Matching the
// limiter's own idle eviction keeps the two retention policies in step and makes the threshold
// read as "50 violations within an hour of each other", which is the behaviour the number was
// presumably chosen for.
//
// A package-level var rather than a constant so tests can compress it, following the other
// tunables in this package.
var violationWindow = 1 * time.Hour

type EdgeHealthStatus struct {
	Status       string `json:"status"`
	LatencyMs    int64  `json:"latency_ms"`
	LastCheckAt  int64  `json:"last_check_at"`
	ErrorMessage string `json:"error_message,omitempty"`
	// ResolvedIP is kept for backward compatibility with the V1 dashboard's
	// single IP-address column -- prefers IPv4, falls back to IPv6 if a node
	// is IPv6-only. New code should use ResolvedIPv4/ResolvedIPv6 instead,
	// which are resolved independently (see #886) rather than picking
	// whichever address family net.LookupHost happened to return first.
	ResolvedIP   string `json:"resolved_ip,omitempty"`
	ResolvedIPv4 string `json:"resolved_ipv4,omitempty"`
	ResolvedIPv6 string `json:"resolved_ipv6,omitempty"`
	Version      string `json:"version,omitempty"`
	// MetricsLastReportAt is when this node last delivered a bandwidth frame, empty
	// heartbeats included, and MetricsStalled says it has been too long (#1980). Reachability
	// alone could not distinguish an edge that had stopped reporting from a quiet one, which
	// is why #1958 needed live archaeology across five boxes to characterise.
	MetricsLastReportAt int64  `json:"metrics_last_report_at,omitempty"`
	MetricsStalled      bool   `json:"metrics_stalled,omitempty"`
	MetricsNote         string `json:"metrics_note,omitempty"`
	// OnlineSince is the unix timestamp of when this node's status last
	// transitioned to "Online" (0 when not currently online), so the portal
	// can show uptime without the client needing its own persisted history.
	OnlineSince int64 `json:"online_since,omitempty"`
	// Timezone is the node's configured schedule timezone (IANA name, e.g.
	// "Europe/Dublin"), used by the portal to show each node's current local
	// time. Empty when edge power actions aren't configured for this node or
	// it has no schedule set.
	Timezone string `json:"timezone,omitempty"`
	// ScheduleStopTime/ScheduleStartTime/ScheduleEnabled cache the node's
	// EventBridge schedule (fetched alongside Timezone) so a failed health
	// check can be classified as "Disabled" instead of "Offline" when it
	// falls inside the node's own scheduled stop window (#887) -- internal
	// bookkeeping, not exposed to the portal (which fetches the schedule
	// itself, see EdgeDetailsModal/EditSchedule).
	// Exposed since #1245. These were internal bookkeeping on the grounds that the portal
	// fetches the schedule from the provisioner itself -- but that is a different question
	// from what *central* believes, and only central's copy decides whether a node reads as
	// Disabled and whether a shutdown warning is ever sent. When the two disagreed there
	// was no way to see it: the provisioner returned one thing, central acted on another,
	// and the difference was invisible from the outside.
	ScheduleStopTime  string `json:"schedule_stop_time,omitempty"`
	ScheduleStartTime string `json:"schedule_start_time,omitempty"`
	ScheduleEnabled   bool   `json:"schedule_enabled"`
	// ScheduleFetchedAt records when this node's schedule was last read from the
	// provisioner, so a stale cache is visible rather than inferred.
	ScheduleFetchedAt int64 `json:"schedule_fetched_at,omitempty"`
	// ScheduleError carries the last provisioner failure for this node, if any. Empty
	// means the most recent fetch succeeded.
	ScheduleError string `json:"schedule_error,omitempty"`
	// AdminDisabled is set when an operator stops a node via the portal
	// (start/stop/restart/bulk actions) and cleared by a subsequent
	// start/restart, so an intentional stop shows as "Disabled" rather than
	// the alarming "Offline" (#887). Internal bookkeeping, not exposed.
	AdminDisabled bool `json:"-"`
}

type safeConn struct {
	mu   sync.Mutex
	conn *websocket.Conn
}

func (s *safeConn) WriteJSON(v interface{}) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conn.WriteJSON(v)
}

func (s *safeConn) WriteMessage(messageType int, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conn.WriteMessage(messageType, data)
}

func (s *safeConn) WriteControl(messageType int, data []byte, deadline time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conn.WriteControl(messageType, data, deadline)
}

func (s *safeConn) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conn.Close()
}

func (s *safeConn) RemoteAddr() net.Addr {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conn.RemoteAddr()
}

// Server coordinates the entire gateway operations.
type Server struct {
	cfg          *config.ServerConfig
	chiselServer *chserver.Server
	registry     *Registry
	proxyHandler *ProxyHandler
	chiselProxy  *httputil.ReverseProxy
	db           *db.DB
	// geoMu guards geo, geoDiagnosis and geoSource together (#1998).
	//
	// All three, not just the pointer: the panel renders "is it on", "which vendor" and
	// "why not" from one read, and a reload that swapped them one at a time could be caught
	// mid-swap crediting the vendor of the file it had just closed.
	//
	// The READ side is held across the whole lookup, not merely long enough to copy the
	// pointer out. Reload closes the aggregator it replaced, and closing releases the mmdb
	// handle underneath it -- so a caller holding a stale pointer would be resolving
	// addresses in a closed database. Holding the read lock is what makes "closed only once
	// no lookup can still hold it" true rather than merely likely.
	geoMu sync.RWMutex
	// geo aggregates registrations into anonymous per-country counts (#1152). nil
	// whenever no country database is configured, which is the default; every method on
	// it is nil-safe so no call site needs to check.
	//
	// Read it through withGeoAggregator, never directly: it is swapped on SIGHUP (#1998)
	// and a bare read races that swap.
	geo *geo.Aggregator
	// geoDiagnosis records WHY geo is nil (#1938). An unset path, a mistyped one and an
	// unreadable file are all nil here and were all one sentence in the admin panel, which
	// told an operator who had configured a path that they had not.
	geoDiagnosis geoDiagnosis
	// geoSource is the (path, vendor) pair that produced the state above, so a reload can
	// tell an identical config from a changed one and leave the open file alone (#1998).
	geoSource     geoSource
	portalService PortalService
	notifications *NotificationService
	ctx           context.Context
	cancel        context.CancelFunc
	// bgWG tracks long-lived goroutines that outlive a single request and read shared
	// state. Stop waits on it so a cancelled goroutine has actually returned before the
	// caller tears down what it was reading -- tests restoring package-level tunables
	// raced the edge control channel still using them (issue #1131).
	bgWG sync.WaitGroup
	// bgMu guards bgStopping and serialises it against bgWG.Add. Adding to a WaitGroup that
	// another goroutine is already waiting on, from a counter of zero, panics ("WaitGroup is
	// reused before previous Wait has returned"), so goTracked and stop must not race --
	// see goTracked in background.go.
	bgMu sync.Mutex
	// bgStopping is set by stop before it waits, after which goTracked refuses to start new
	// work rather than handing Stop a goroutine it cannot wait for.
	bgStopping bool
	// stopOnce makes Stop idempotent. Tests call it from a t.Cleanup registered by the setup
	// helper AND, in older tests, from their own `defer srv.Stop()`; a second pass would
	// RecordGatewayCleanShutdown into a closed database and log a spurious failure.
	stopOnce sync.Once

	// edgeNodesMu guards edgeNodesCurrent, which is swapped wholesale on SIGHUP so an edge
	// token can be withdrawn without restarting the control plane (#1309). Read it through
	// edgeNodes(); cfg.EdgeNodes is the startup value and goes stale the moment a reload
	// happens.
	edgeNodesMu      sync.RWMutex
	edgeNodesCurrent []config.EdgeNodeConfig

	rateLimiters map[string]*ipLimiter
	rlMutex      sync.Mutex
	// notifyFailures counts CONSECUTIVE notification-email failures per recipient address,
	// cleared the moment anything reaches that address. It is the trigger for the
	// notification.send_failing_repeatedly audit row (#1732) and nothing else reads it; the
	// durable evidence is the audit rows themselves. See notify.go.
	notifyFailuresMu sync.Mutex
	notifyFailures   map[string]int
	// trustedProxies are the hops whose forwarding headers may be believed when resolving a
	// client address (#1325). Parsed once, because it is consulted on every request.
	trustedProxies []*net.IPNet
	violations     map[string]*ipViolations
	vMutex         sync.Mutex
	blacklist      sync.Map // memory cache for db blacklist
	portalMap      sync.Map // memory cache for portal magic links and sessions
	// sessions persists portal logins so a restart does not sign everyone out (#1304).
	// Reached through sessionStore(), which builds it on first use.
	sessions     *portalSessionStore
	sessionsOnce sync.Once
	metrics      *MetricsCollector
	// edgeUplink is this edge's own live control connection to the control plane, kept so a
	// graceful stop can make one last byte report before the channel goes (#1958). Nil on
	// the control plane and while an edge is disconnected.
	edgeUplinkMu sync.RWMutex
	edgeUplink   *safeConn
	// edgeMetrics is non-nil only on an edge node, and is what makes an edge-served
	// session appear in tunnel_metrics at all (#1958). An edge has no database, so its
	// byte deltas are queued here and reported to the control plane over the existing
	// edge control channel. Nil on the control plane, where metrics go straight to the
	// database.
	edgeMetrics      *edgeMetricsReporter
	nginxManager     *nginx.MaintenanceManager
	caCert           *x509.Certificate
	caKey            *rsa.PrivateKey
	broadcastMutex   sync.RWMutex
	broadcastMessage string
	targetedMessages map[string]string
	targetedMutex    sync.RWMutex
	maintenanceMode  bool
	// pendingShutdownAt is when central last told this node it is going down, as a Unix
	// time, with the reason. Zero means none pending. Relayed to connected clients on
	// their tunnel-status heartbeat so they learn about it before it happens (#1238).
	pendingShutdownAt     int64
	pendingShutdownReason string
	// ownSchedule is this node's own stop/start window, pushed down by central over the
	// control channel (#1276). An edge cannot discover this for itself: the provisioner
	// sidecar that knows it runs only beside central, and giving every edge cloud
	// credentials to read its own schedule would be a far worse trade.
	//
	// Held in memory only. A restarted edge re-learns it on its next handshake, so there is
	// nothing to persist and nothing to go stale across a deploy. Central stays the sole
	// writer -- it owns the provisioner, so it is the only party that can change a schedule.
	ownSchedule nodeSchedule
	// upstreamNodeSet is the node-set fingerprint central last pushed down the control
	// channel (#1960). An edge holds no roster of its own, so this is the only way it can
	// say anything true about the topology -- and saying nothing, which is what it did
	// before, left an edge-served client never learning that a gateway it could elect had
	// appeared.
	//
	// Same shape and same reasoning as ownSchedule above: decided by the one node that can
	// decide it, carried on the control channel, held in memory only, re-sent on the next
	// handshake. The empty string means central has not told this node yet, and the
	// heartbeat then omits the field entirely -- an absent fingerprint is not a change to
	// any client (pkg/client's TestAnAbsentFingerprintIsNotAChange).
	upstreamNodeSet string
	// visitorSessionSecrets is central's copy of the signing keys for visitor session cookies
	// (#2181), read once from admin_settings at startup and handed to each edge on its own
	// handshake. Left empty on an edge, which owns nothing here and waits to be told.
	visitorSessionSecrets visitorSessionSecretState
	// visitorSessionAcks is what each edge last reported about the generations it holds
	// (#2195), recorded from the control channel's read pump and read by the rotation runner.
	// In memory only: it is evidence about a live connection, and a value that survived a
	// restart would be a claim about a node nobody has spoken to since.
	visitorSessionAcks visitorSessionAckState
	// visitorSessionRotationMu serialises rotations. A manual trigger landing on top of the
	// periodic one would put two runners into the same bounded key set, each gating on the
	// other's acknowledgements.
	visitorSessionRotationMu sync.Mutex
	maintTimer               *time.Timer
	maintScheduledAt         time.Time
	maintMutex               sync.RWMutex
	unsubscribeSecret        string
	translations             map[string]map[string]string
	lastPortalActivity       map[string]time.Time
	portalActivityMu         sync.RWMutex
	maintReason              string
	maintAction              string
	maintDuration            int
	maintEndTime             time.Time
	wsClients                map[*wsClient]bool
	wsMutex                  sync.RWMutex
	edgeClients              map[string]*safeConn
	edgeVersions             map[string]string // node_id -> version
	// edgeMetricsSeen records when each node last delivered a bandwidth frame, so the portal
	// can tell a quiet edge from one whose reporting has stopped (#1980).
	edgeMetricsSeen *edgeMetricsTracker
	// quotas is the cumulative bandwidth quota's view of the fleet (#1959). Central only:
	// an edge has no database to count from and is told the outcome over the control
	// channel. Nil on an edge, and every read of it tolerates that.
	quotas        *quotaTracker
	edgeIPs       map[string]string // node_id -> public IP
	edgeClientsMu sync.RWMutex
	// edgePingSentAt tracks when the control plane's own keepalive Ping was last sent to
	// each WS-connected edge, so the matching Pong's arrival can be timed for RTT (see
	// #976 -- edges are configured with no `url` in the current architecture, so the
	// separate HTTP-polling health check in server_edge.go never runs for them at all,
	// leaving LatencyMs permanently unset). Keyed by node_id, guarded by edgePingMu since
	// it's written from each connection's own ping-ticker goroutine and read from that
	// same connection's PongHandler (called from the read pump goroutine).
	edgePingSentAt map[string]time.Time
	edgePingMu     sync.Mutex
	startTime      time.Time
	edgeLeases     map[string][]EdgeLease

	// randomSubdomainSource overrides generateRandomSubdomainPrefix outright. Nil in
	// production; set by a test that needs the candidate stream to be deterministic. Read in
	// server_domain.go, which explains why the seam is there and not at the call sites.
	randomSubdomainSource func() string

	// Queued diagnostic-collection commands, keyed by user ID (#1763). In memory on purpose:
	// a request is only meaningful while the client is connected, and surviving a restart
	// would mean delivering one whose consent basis predates it -- see diagnosticsCommandTTL.
	diagCommands   map[string][]*diagnosticsCommand
	diagCommandsMu sync.Mutex
	// diagAcks carries acknowledgements off the edge control channel's read pump (#1991).
	//
	// A handoff rather than a direct call, because writing the delivery audit entry reaches
	// the database and that read pump is not counted by bgWG -- so Stop could close the
	// database underneath it (#1833). The metrics frame arriving on the same pump already
	// takes this shape, queueing rather than writing.
	diagAcks       chan diagnosticsAck
	edgeLeasesMu   sync.RWMutex
	remoteRoutes   map[string]string // fullHost -> targetURL for fast cross-node proxying (issue #1249)
	remoteRoutesMu sync.RWMutex
	// dns keeps each tunnel's public name pointed at the gateway serving it, via an
	// operator-supplied hook. No-ops unless dns_hook is configured (#1247).
	dns               *dnsPublisher
	edgeHealth        map[string]EdgeHealthStatus
	edgeHealthMu      sync.RWMutex
	outboundConnected bool
	outboundMutex     sync.RWMutex
	// edgeControlConnected is an edge's own view of its control channel to central.
	// /api/healthz reports it so a client can tell "this edge's HTTP is up" apart from
	// "this edge can actually carry a session" -- during an outage on 2026-08-21 an edge
	// answered healthz throughout while central considered it offline, and clients
	// failed back onto it repeatedly (issue #1145).
	edgeControlConnected atomic.Bool
	userCache            sync.Map // email -> *db.User cache to prevent SQLite read contention
	// httpServer and redirectSrv are assigned late in Start, from the goroutine that
	// then blocks serving, and read by Stop from another goroutine. Guarded by
	// httpServerMu: without it, publishing the *http.Server races Shutdown's writes to
	// the same struct, and Stop can observe a nil pointer and silently skip the
	// graceful shutdown, leaving the listener bound (issue #1125).
	httpServer        *http.Server
	redirectSrv       *http.Server
	httpServerMu      sync.RWMutex
	webhooks          *webhook.WebhookService
	lastTestTimes     map[string]time.Time
	testLimiterMu     sync.Mutex
	roundRobinCounter uint64
	// provisionerClient talks to the optional, AWS-specific edge-provisioner
	// sidecar (see cmd/lfr-tunnel-edge-provisioner, issue #888). Nil unless
	// cfg.EdgeProvisionerURL is set -- every handler that uses it must treat
	// nil as "feature not configured," not an error.
	provisionerClient *provisioner.Client
	// edgePowerDiagnosis records WHY provisionerClient is nil (#1956). No sidecar
	// configured, and a configured sidecar whose token file is missing, unreadable or
	// empty, were all one nil and one sentence -- so an operator's typo was reported to
	// them as a decision they had made.
	edgePowerDiagnosis edgePowerDiagnosis
}

// defaultChiselKeepAlive is how often the gateway pings each attached client over the
// tunnel's control channel, when the config file does not say.
//
// It was unset until #1946, and chisel's ping loop is gated on `> 0`
// (chisel/share/tunnel/tunnel.go:93), so as a library neither end ever pinged. Two things
// follow from the server being silent specifically. The deployed nginx `location /tunnel`
// sets no proxy_read_timeout (rendered by pkg/ops/nginx.go), so nginx's 60s default applies
// to reads FROM this upstream -- a tunnel carrying no external traffic had nothing at all
// refreshing that timer. And a client that has gone away without closing its socket is only
// noticed by the 10s orphan-lease dial (pkg/server/auth.go), never by the connection itself.
//
// 25s matches chisel's own CLI default (chisel/main.go:188,429) and the client's
// defaultChiselKeepAlive (pkg/client/client.go), and gives two pings per 60s nginx window so
// a single lost ping cannot close a healthy tunnel. It is a DEFAULT rather than a constant
// because it is paired with an nginx timeout the owner can change: `tunnel_keepalive` in the
// server config moves it without a new gateway binary, and both halves of that pairing are
// then server-side.
const defaultChiselKeepAlive = 25 * time.Second

// newChiselServerConfig builds the embedded chisel server's configuration.
//
// Split out of NewServer so the keepalive is assertable: NewServer needs a whole ServerConfig,
// a database and a listener before it will hand anything back, and chisel's Server exposes no
// accessor for the config it was built from.
func newChiselServerConfig(cfg *config.ServerConfig) *chserver.Config {
	keepAlive := defaultChiselKeepAlive
	if cfg != nil && cfg.TunnelKeepAlive > 0 {
		keepAlive = cfg.TunnelKeepAlive
	}
	return &chserver.Config{
		Reverse:   true,
		KeepAlive: keepAlive,
	}
}

// newChiselServer builds the embedded chisel server with its INFO logging switched off.
//
// The chisel username is the session token itself (Registry.AddUser in auth.go), and that
// token is a credential: /api/deregister accepts it on its own. chisel 1.12 began logging the
// username at INFO -- "Open (user=...)" and "Close (user=...)" for every tunnel session, and
// "Login failed for user ..." which 1.11 kept at Debug -- so leaving INFO on would write live
// tokens to journald on every gateway (#2356). Nothing reads chisel's own INFO lines; what it
// loses is startup chatter ("Listening on", "Fingerprint") that this server logs better itself.
//
// Switching it off on the server's logger is what silences the session lines too: chisel
// builds each session's logger with Fork, which shares the parent's Info flag by pointer but
// NOT its output, so redirecting the output through a redacting writer would have missed them.
func newChiselServer(cfg *config.ServerConfig) (*chserver.Server, error) {
	chiselSrv, err := chserver.NewServer(newChiselServerConfig(cfg))
	if err != nil {
		return nil, err
	}
	chiselSrv.Info = false
	return chiselSrv, nil
}

// NewServer initializes and returns a new Server instance.
func NewServer(cfg *config.ServerConfig) (*Server, error) {
	validateTunnelDomains(cfg)
	logNeverExpiresPolicy(cfg)

	// Before anything is constructed: an over-wide trusted_proxies entry hands the choice of
	// client address to whoever holds an address in the range (#1801). Refused rather than
	// warned about -- see trustedProxyWidthError for why that is the lighter of two outages.
	if err := trustedProxyWidthError(cfg.TrustedProxies); err != nil {
		return nil, err
	}

	// Initialize Chisel server config
	chiselSrv, err := newChiselServer(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize chisel server: %v", err)
	}

	// Reserved subdomains (#2667): central's come from this config and are pushed to every
	// edge on its handshake; an edge's own config (or the default) only covers the time before
	// that, so the list is configured on central alone.
	registry := NewRegistry(chiselSrv)
	if dropped := registry.SetReservedSubdomains(cfg.ReservedSubdomains); len(dropped) > 0 {
		slog.Warn("[Config] reserved_subdomains leaves out names reserved by default; tunnels may now claim them",
			"names", strings.Join(dropped, ","))
	}
	// An edge stamps its own identity on the leases it creates, so the portal can report
	// which gateway is actually serving a tunnel rather than assuming the control plane
	// (issue #1167). Central leaves it unset and keeps the "control" default.
	if cfg.ControlPlaneURL != "" && cfg.EdgeToken != "" {
		registry.SetNodeID(edgeNodeIDFromToken(cfg.EdgeToken))
	}
	proxyHandler := NewProxyHandler(registry, cfg)

	// Setup internal reverse proxy to Chisel server
	chiselURL, err := url.Parse("http://127.0.0.1:8081")
	if err != nil {
		return nil, err
	}
	chiselProxy := httputil.NewSingleHostReverseProxy(chiselURL)

	var database *db.DB
	if cfg.DBPath != "" {
		var err error
		database, err = db.Open(cfg.DBPath)
		if err != nil {
			return nil, fmt.Errorf("failed to open database at %s: %v", cfg.DBPath, err)
		}
	}

	var mailSender mail.Sender
	if cfg.SMTPServer.Host != "" {
		mailSender = mail.NewSMTPClient(&mail.Config{
			SMTPHost:           cfg.SMTPServer.Host,
			SMTPPort:           cfg.SMTPServer.Port,
			SMTPUsername:       cfg.SMTPServer.Username,
			SMTPPassword:       cfg.SMTPServer.Password,
			SMTPFromAddress:    cfg.SMTPServer.FromAddress,
			InsecureSkipVerify: cfg.InsecureSkipVerify,
		})
	}

	if cfg.VerificationLinkExpiry == 0 {
		cfg.VerificationLinkExpiry = 24 * time.Hour
	}
	if cfg.MagicLinkExpiry == 0 {
		cfg.MagicLinkExpiry = 15 * time.Minute
	}
	if cfg.PortalSessionDuration == 0 {
		cfg.PortalSessionDuration = 24 * time.Hour
	}

	var caCert *x509.Certificate
	var caKey *rsa.PrivateKey
	if cfg.ClientCAFile != "" && cfg.ClientCAKeyFile != "" {
		var err error
		caCert, caKey, err = LoadOrCreateCA(cfg.ClientCAFile, cfg.ClientCAKeyFile)
		if err != nil {
			slog.Info(fmt.Sprintf("[Server] Failed to load/create client CA: %v", err))
		} else {
			slog.Info(fmt.Sprintf("[Server] Loaded Client Root CA from certificate: %s", cfg.ClientCAFile))
		}
	}

	ctx, cancel := context.WithCancel(context.Background())

	srv := &Server{
		cfg:                cfg,
		chiselServer:       chiselSrv,
		registry:           registry,
		proxyHandler:       proxyHandler,
		chiselProxy:        chiselProxy,
		db:                 database,
		notifications:      NewNotificationService(mailSender, database, cfg),
		ctx:                ctx,
		cancel:             cancel,
		rateLimiters:       make(map[string]*ipLimiter),
		trustedProxies:     parseTrustedProxies(cfg.TrustedProxies),
		violations:         make(map[string]*ipViolations),
		metrics:            NewMetricsCollector(database, cfg, registry),
		edgeMetrics:        newEdgeMetricsReporterFor(cfg),
		edgeMetricsSeen:    newEdgeMetricsTracker(),
		quotas:             newQuotaTracker(),
		nginxManager:       nginx.NewMaintenanceManager(cfg.MaintenanceTriggerPath),
		targetedMessages:   make(map[string]string),
		lastPortalActivity: make(map[string]time.Time),
		wsClients:          make(map[*wsClient]bool),
		edgeClients:        make(map[string]*safeConn),
		edgeVersions:       make(map[string]string),
		edgePingSentAt:     make(map[string]time.Time),
		edgeIPs:            make(map[string]string),
		startTime:          time.Now(),
		caCert:             caCert,
		caKey:              caKey,
		edgeLeases:         make(map[string][]EdgeLease),
		diagAcks:           make(chan diagnosticsAck, diagnosticsAckBuffer),
		remoteRoutes:       make(map[string]string),
		dns:                newDNSPublisher(cfg.DNSHook, cfg.DNSWithdrawGrace),
		edgeHealth:         make(map[string]EdgeHealthStatus),
		outboundConnected:  true,
		lastTestTimes:      make(map[string]time.Time),
	}

	srv.proxyHandler.db = database
	srv.proxyHandler.caCert = caCert
	srv.proxyHandler.SetRemoteRouteResolver(srv.resolveRemoteRouteForHost)
	// The control plane owns the visitor session-cookie signing keys and persists them, so a
	// visitor's session survives a failover, a failback and a restart of any gateway including
	// this one (#2181). A node with no database is an edge: it is told these over the control
	// channel instead.
	srv.initVisitorSessionSecrets(database)
	// And the schedule that CHANGES them (#2195). Anchored here rather than started here: the
	// first rotation is an interval away, not at startup, because a rotation on every start
	// would fire on every deploy and central deploys constantly.
	srv.initVisitorSessionRotation(database)
	srv.webhooks = webhook.NewWebhookService(cfg.Webhooks, database)
	srv.portalService = NewPortalService(srv.db, srv.cfg, srv.sendAdminAlert, &srv.portalMap, caCert, caKey)
	// Optional and absent by default: no geo-IP database is shipped by any vendor's
	// licence, and without one this stays nil and every geo call becomes a no-op (#1152).
	// The path has two accepted spellings, resolved in one place (#1921).
	geoPath, geoBothPathsSet := cfg.CountryDatabasePath()
	srv.geo, srv.geoDiagnosis = newGeoAggregator(geoPath, cfg.CountryDBProvider, geoBothPathsSet, database)
	// Recorded so a later SIGHUP can tell an unchanged config from a changed one and leave a
	// working database open rather than reopening it (#1998).
	srv.geoSource = geoSource{Path: geoPath, Provider: cfg.CountryDBProvider}

	// Reject an unusable statically-declared schedule once, at startup, rather than acting on
	// it every health cycle (#1282). Dropped rather than fatal: a bad schedule should stop
	// the node being treated as scheduled, not stop the gateway serving traffic.
	//
	// Same rules as the provisioner API path (#1250), reusing that validation rather than
	// restating it -- edge-sa was once configured to stop at 16:00 and start at 15:45, up
	// for fifteen minutes a day, and nothing rejected it.
	normaliseEdgeSchedules(cfg.EdgeNodes)
	srv.edgeNodesCurrent = cfg.EdgeNodes

	// Edge power actions (start/stop/restart, schedule editing) are entirely
	// optional and AWS-specific -- absent unless both the sidecar URL and its
	// token file are configured. A missing/unreadable token file still disables
	// the feature rather than failing startup, since the sidecar (which owns the
	// token) may simply not have started yet -- but it is no longer the SAME
	// state as having no sidecar at all: newProvisionerClient returns why, and
	// the admin surfaces say which (#1956).
	srv.provisionerClient, srv.edgePowerDiagnosis = newProvisionerClient(cfg)

	// Initialize i18n dynamic engine
	if err := srv.initI18n(); err != nil {
		return nil, err
	}

	srv.registry.OnLeaseCleanup = func(lease *TunnelLease, still LeaseStillServed) {
		// CleanLease holds the registry write lock across this callback, which is what makes
		// touching the watermarks here safe -- and TakeByteDeltas unsafe to call from it.
		bytesIn := atomic.LoadUint64(&lease.BytesIn)
		bytesOut := atomic.LoadUint64(&lease.BytesOut)
		diffIn := int64(bytesIn - lease.LastBytesIn)
		diffOut := int64(bytesOut - lease.LastBytesOut)
		// Advance the watermark even though the lease is going away (#1958). A lease can
		// outlive this callback -- CleanLease keeps a host whose newer lease belongs to a
		// re-registered session (#1147) -- and a watermark left behind would re-report the
		// same bytes on the next periodic collection.
		lease.LastBytesIn = bytesIn
		lease.LastBytesOut = bytesOut

		if diffIn > 0 || diffOut > 0 {
			if srv.edgeMetrics != nil {
				// On an edge there is no database to queue into. The final delta of a
				// session goes to the control-channel reporter, which is the only route
				// an edge's bytes have to tunnel_metrics (#1958).
				srv.edgeMetrics.Add(EdgeByteDelta{
					UserID:      lease.UserID,
					Subdomain:   lease.SubdomainPrefix,
					FullHost:    lease.FullHost,
					BytesIn:     diffIn,
					BytesOut:    diffOut,
					ConnectedAt: lease.CreatedAt,
					RecordedAt:  time.Now().UTC(),
				})
			} else {
				m := &db.TunnelMetric{
					UserID:          lease.UserID,
					SubdomainPrefix: lease.SubdomainPrefix,
					FullHost:        lease.FullHost,
					BytesIn:         diffIn,
					BytesOut:        diffOut,
					ConnectedAt:     lease.CreatedAt,
					RecordedAt:      time.Now().UTC(),
				}
				srv.metrics.Queue(m)
			}
		}
		// A client that re-registered on this gateway before this session was cleaned up still
		// holds what is listed in still: releasing it on this session's behalf dropped the live
		// tunnel from central, withdrew its DNS and removed its route fleet-wide -- for 6h48m on
		// 2026-12-16 (#2729). The bytes above are this session's and are always recorded.
		if srv.proxyHandler != nil && !still.Host {
			srv.proxyHandler.RemoveRateLimiter(lease.FullHost)
		}
		// Deliberately NOT firing the vanity domain hook's "remove" action here (#1010):
		// this callback also fires on an ordinary/transient disconnect -- including the
		// background dead-tunnel sweep's periodic TCP dial check -- not just an explicit
		// unreserve. "remove" deletes the domain's nginx vhost AND calls `certbot delete`,
		// actually revoking the certificate; reconnecting then re-issues a brand-new one from
		// scratch. Tying that to mere lease cleanup meant any network blip (laptop sleep,
		// wifi hiccup) fully tore down and reissued a custom domain's certificate, risking
		// exhausting Let's Encrypt's 5-duplicate-certs-per-7-days limit from ordinary
		// reconnect churn alone. "remove" now only fires on an explicit action: the admin
		// "Remove" button (handleAdminRemoveVanityDomain) or the user releasing their own
		// custom domain reservation (handleDeleteReservation) -- the tunnel disconnecting
		// doesn't mean the domain is being given up; the external DNS/CNAME still points here
		// regardless, and reconnecting should just resume using what's already provisioned.
		if srv.cfg.ControlPlaneURL != "" && !still.Subdomain {
			go srv.notifyControlPlaneDeregister(lease.UserID, lease.SubdomainPrefix)
		}
		// Unlike the vanity hook above, withdrawing DNS on a transient disconnect is safe to
		// start here: it only schedules a delete, which abandons itself if the name is
		// claimed again within the grace period. Reconnecting or moving gateways therefore
		// costs nothing, while a tunnel that really has gone stops advertising a dead node.
		if !still.Host {
			srv.withdrawTunnelDNS(lease.FullHost, srv.dnsTargetForCentral())
		}
		srv.BroadcastTelemetry()
	}

	// Load DB blacklist and unsubscribe secret into cache
	if srv.db != nil {
		// ListBlacklistedIPs returns only bans still in force, so an expired one is not
		// resurrected by a restart -- its row survives for the sake of escalation, not to
		// keep blocking (#1353).
		if list, err := srv.db.ListBlacklistedIPs(); err == nil {
			for _, entry := range list {
				srv.cacheBan(entry.IPAddress, entry.ExpiresAt)
			}
		}

		// Initialize or load unsubscribe secret
		unsubSecret := ""
		val, err := srv.db.GetAdminSetting("unsubscribe_secret")
		if err == nil && val != "" {
			unsubSecret = val
		} else {
			// Generate secure 32-byte secret
			bytes := make([]byte, 32)
			_, _ = rand.Read(bytes) //nolint:errcheck
			unsubSecret = hex.EncodeToString(bytes)
			_ = srv.db.SetAdminSetting("unsubscribe_secret", unsubSecret) //nolint:errcheck
		}
		srv.unsubscribeSecret = unsubSecret

		if cfg.Owner.UserID != "" {
			ownerUser, err := srv.db.GetUserByEmail(cfg.Owner.UserID)
			if err != nil {
				parts := strings.SplitN(cfg.Owner.Name, " ", 2)
				first := parts[0]
				last := ""
				if len(parts) > 1 {
					last = parts[1]
				}
				_ = srv.db.CreateUser(&db.User{ //nolint:errcheck
					ID:        cfg.Owner.UserID,
					Email:     cfg.Owner.UserID,
					FirstName: first,
					LastName:  last,
					Role:      "owner",
					Status:    db.UserStatusApproved,
				})
			} else if ownerUser.Role != "owner" {
				ownerUser.Role = "owner"
				_ = srv.db.UpdateUser(ownerUser) //nolint:errcheck
			}
		}

		// Accounts split by case before email lookups ignored it (#2466). Sign-ins now resolve to
		// the oldest of each; the rest are named so the operator can merge or remove them -- not
		// done automatically, because tokens, reservations and audit history hang off the id.
		if dups, err := srv.db.EmailCaseDuplicates(); err != nil {
			slog.Warn(fmt.Sprintf("[Users] Could not check for accounts that differ only by email case: %v", err))
		} else if len(dups) > 0 {
			slog.Warn(fmt.Sprintf("[Users] %d email address(es) belong to more than one account, differing only in case: %s. "+
				"Sign-ins use the oldest account for each. Merge or remove the others in SQL, BY ID -- not through the admin UI, "+
				"which addresses users by email and so now acts on the oldest account (#2466).",
				len(dups), strings.Join(dups, ", ")))
		}
	}

	if srv.db != nil && !srv.cfg.DisableBackupScheduler {
		srv.startDatabaseBackupScheduler()
	}

	// Both of these write to the database on every tick -- RecordTunnelMetric here,
	// DequeueWebhookMessages in the consumer -- and both return on ctx.Done, which Stop
	// cancels before it waits. Untracked, a tick landing on Stop was still inside SQLite when
	// the handle closed (#1833).
	srv.goTracked(func() { srv.metrics.Start(ctx) })
	// Detects an edge that stops reporting bandwidth (#1980). The event is an ABSENCE, so it
	// needs a sweep -- there is no arrival to hang a check off, which is exactly why this
	// failure mode was invisible.
	srv.goTracked(func() { srv.watchEdgeMetricsDelivery(ctx) })
	// Enforces the cumulative per-user bandwidth quota (#1959). A sweep rather than a check
	// at the point bytes are recorded, because raising a user's allowance has to lift their
	// throttle without waiting for them to send another byte.
	srv.goTracked(func() { srv.watchBandwidthQuotas(ctx) })
	// Retires collection requests nobody picked up (#1991). Also an ABSENCE, and also
	// unreachable from any arriving request: a request forwarded to an edge is held here
	// while that user's heartbeats go to the edge, so nothing else would ever expire it.
	srv.goTracked(func() { srv.watchDiagnosticsExpiry(ctx) })
	// The periodic session-key rotation, and the retirement sweep that finally invalidates an
	// old generation (#2195). Tracked, because both write to the database -- the audit entry on
	// a rotation is the only record that one was attempted, and #1833 is what happens when an
	// untracked goroutine is still inside SQLite as Stop closes the handle.
	//
	// Handed the LOCAL `database`, and gated on it. Only the control plane owns and persists the
	// visitor session keys; an edge has no database and is told them over the control channel, so
	// whether this node rotates is settled here, once. The watcher and everything it calls take
	// the handle as a parameter and read no Server field to decide it -- reading srv.db from a
	// background goroutine races the tests that null it to stage a "database not configured"
	// case, which is what CI's Race Detector caught on #2199.
	if database != nil {
		srv.goTracked(func() { srv.watchVisitorSessionRotation(ctx, database) })
	}

	if srv.webhooks != nil {
		interval := 10 * time.Second
		if srv.cfg.Webhooks.BatchIntervalSeconds > 0 {
			interval = time.Duration(srv.cfg.Webhooks.BatchIntervalSeconds) * time.Second
		}
		srv.goTracked(func() { srv.webhooks.StartQueueConsumer(ctx, interval) })
	}

	srv.startRateLimiterCleaner(ctx)

	if srv.db != nil {
		_ = srv.db.RecordGatewayStart(srv.startTime) //nolint:errcheck
	}

	if srv.cfg.ControlPlaneURL != "" && srv.cfg.EdgeToken != "" {
		srv.bgWG.Add(1)
		go func() {
			defer srv.bgWG.Done()
			srv.runEdgeControlChannel()
		}()
	}

	return srv, nil
}

// ServeHTTP multiplexes control plane (registration & chisel WebSocket) and data plane (tunnel routing).
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// 1. IP Blacklist Defense (Config + DB Cache)
	ip := s.clientIP(r)
	for _, blockedIP := range s.cfg.IPBlacklist {
		if ip == blockedIP {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
	}
	if s.isBlacklisted(ip) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}

	// Drain control, ahead of all host-based routing (#1303). A deploy curls this over
	// loopback on the box itself, so the request arrives with Host: 127.0.0.1:<port> and
	// matches none of the configured domains -- gating it behind those would 404 exactly the
	// caller it exists for. handleLocalDrain enforces that the connection really is local.
	if r.URL.Path == "/api/local/drain" && (r.Method == http.MethodPost || r.Method == http.MethodGet) {
		s.handleLocalDrain(w, r)
		return
	}

	// Keep a live session's cookie in step with the session itself (#1655). Before any
	// routing, so it applies to every authenticated path rather than only the admin one, and
	// harmless on the rest -- it returns immediately when there is no session cookie.
	s.slidePortalSession(w, r)

	// 2. Rate Limiting and Auto-Ban for API routes
	if strings.HasPrefix(r.URL.Path, "/api/") && !s.cfg.DisableAPIRateLimit {
		limiter := s.getRateLimiter(ip)
		if !limiter.Allow() {
			vCount := s.recordViolation(ip)

			if vCount >= 50 {
				// Auto-ban. The threshold means 50 violations within violationWindow of each
				// other, rather than 50 accumulated over the life of the process (#1327), and
				// the ban itself expires and escalates for repeat offenders (#1353).
				reason := "Auto-banned by Rate Limiter for DDOS"
				expiresAt, banned := s.applyAutoBan(ip, reason)
				if banned {
					slog.Info(fmt.Sprintf("[Defense] Auto-banning IP %s after %d violations within %v, %s",
						ip, vCount, violationWindow, describeBanDuration(expiresAt)))
					s.BroadcastBlacklistUpdate("add", ip, expiresAt)
					if s.db != nil {
						s.writeAudit("system", "ip.blacklisted", "ip", ip, reason, r)
						body, _err := s.renderNotificationTemplate("en", "admin_ip_autobanned.txt", map[string]interface{}{"IP": ip})
						_ = _err //nolint:errcheck
						s.sendAdminAlert("alert_notify_blacklist", "LFR Tunnel Alert: IP Auto-Banned", body)
					}

					http.Error(w, "Forbidden", http.StatusForbidden)
					return
				}
			}

			http.Error(w, "Too Many Requests", http.StatusTooManyRequests)
			return
		}
	}

	// Extract hostname (strip port)
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.ToLower(host)

	// Identify if host is a control domain
	isControl := false
	controlDomains := []string{
		"localhost",
		"127.0.0.1",
	}
	for _, d := range s.cfg.Domains {
		controlDomains = append(controlDomains, strings.ToLower(d))
	}

	for _, d := range controlDomains {
		if d == "" {
			continue
		}
		if host == d || host == "tunnel."+d || host == "portal."+d || host == "api."+d {
			isControl = true
			break
		}
	}

	if !isControl {
		for _, edge := range s.edgeNodes() {
			if edge.URL != "" {
				if u, err := url.Parse(edge.URL); err == nil && u.Host != "" {
					h := u.Host
					if hostOnly, _, err := net.SplitHostPort(h); err == nil {
						h = hostOnly
					}
					if strings.EqualFold(host, h) {
						isControl = true
						break
					}
				}
			}
		}
	}

	if isControl {
		// One portal host (#2476): a page load on another control name goes to the canonical one.
		if target := s.canonicalPortalRedirect(r, host); target != "" {
			http.Redirect(w, r, target, http.StatusFound)
			return
		}

		// Respond to capability-discovery OPTIONS requests on the root routing
		// chain directly, rather than letting them fall through to the data-plane
		// ProxyHandler (which has no lease for a control-domain host and would
		// return 502). Unlike HEAD, OPTIONS does not share GET's response body
		// contract, so it gets its own empty-body reply instead of reusing the
		// GET/HEAD branches below.
		if r.Method == http.MethodOptions {
			p := r.URL.Path
			isRootChainPath := p == "/" || p == "/admin" || p == "/portal" ||
				p == "/favicon.ico" || p == "/robots.txt" ||
				p == "/portal/" || p == "/admin/" || p == "/setup/" || p == "/privacy/" || p == "/cookies/" ||
				strings.HasPrefix(p, "/portalv2") || strings.HasPrefix(p, PortalV2Base+"/") ||
				strings.HasPrefix(p, "/admin/") || s.isClassicPortalPath(p)
			if isRootChainPath {
				w.Header().Set("Allow", "GET, HEAD, OPTIONS")
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}

		// Normalize trailing slashes on public control plane pages
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			p := r.URL.Path
			if p == "/portal/" || p == "/admin/" || p == "/setup/" || p == "/privacy/" || p == "/cookies/" {
				target := strings.TrimSuffix(p, "/")
				if r.URL.RawQuery != "" {
					target += "?" + r.URL.RawQuery
				}
				http.Redirect(w, r, target, http.StatusMovedPermanently)
				return
			}
		}

		// A session previewing another role may not change anything (#1225). Enforced
		// here, at the boundary, rather than by disabling controls in two separate
		// portals and hoping none is ever missed.
		if s.enforceViewAsReadOnly(w, r) {
			return
		}

		// Route control plane requests
		if s.cfg.ForceMFA && strings.HasPrefix(r.URL.Path, "/api/") {
			bypass := false
			switch r.URL.Path {
			case "/api/me", "/api/me/onboarding", "/api/mfa/setup", "/api/mfa/enable", "/api/auth/logout", "/api/version", "/api/i18n", "/api/complete-setup":
				bypass = true
			}
			if strings.HasPrefix(r.URL.Path, "/api/auth/") && r.URL.Path != "/api/auth/login" {
				bypass = true
			}
			// A session from an SSO provider that performs MFA itself has met the requirement
			// (#2482). Per session: the same account signing in by magic link is not exempt.
			if !bypass && s.sessionSatisfiesMFA(r) {
				bypass = true
			}
			if !bypass {
				if user, err := s.getCurrentUser(r); err == nil && user != nil {
					if !user.TOTPEnabled {
						respondJSON(w, http.StatusForbidden, map[string]interface{}{
							"error":        "MFA setup required",
							"mfa_required": true,
						})
						return
					}
				}
			}
		}
		// Once a user's grace window for an updated policy has run out, the portal is
		// blocked until they accept (#1707). Sits beside the ForceMFA gate above and works
		// the same way, at the boundary rather than in each of two portals.
		if s.enforcePolicyConsentGate(w, r) {
			return
		}

		if r.Method == http.MethodPost && r.URL.Path == "/api/me/policy-consent" {
			s.handlePolicyConsentAccept(w, r)
			return
		}

		if r.Method == http.MethodPost && r.URL.Path == "/api/me/policy-consent/remind-later" {
			s.handlePolicyConsentRemindLater(w, r)
			return
		}

		// Diagnostics consent (#1696). Beside the policy consent routes because it is the
		// same shape -- a consent event, POSTed on its own rather than carried on a
		// profile update -- but a separate decision: policy acceptance is a condition of
		// using the service and this is optional.
		if r.Method == http.MethodPost && r.URL.Path == "/api/me/diagnostics-consent" {
			s.handleDiagnosticsConsent(w, r)
			return
		}

		if r.Method == http.MethodPost && r.URL.Path == "/api/register" {
			s.handleRegister(w, r)
			return
		}

		if r.Method == http.MethodPost && r.URL.Path == "/api/internal/edge-register" {
			s.handleEdgeRegister(w, r)
			return
		}

		if r.Method == http.MethodPost && r.URL.Path == "/api/internal/edge-metrics" {
			s.handleEdgeMetrics(w, r)
			return
		}

		if r.Method == http.MethodPost && r.URL.Path == "/api/internal/edge-kick" {
			s.handleEdgeKick(w, r)
			return
		}

		if r.Method == http.MethodPost && r.URL.Path == "/api/internal/edge-deregister" {
			s.handleEdgeDeregister(w, r)
			return
		}

		if r.Method == http.MethodPost && r.URL.Path == "/api/internal/edge-audit-log" {
			s.handleEdgeAuditLog(w, r)
			return
		}

		if r.URL.Path == "/api/internal/edge-control-ws" {
			s.handleEdgeControlWS(w, r)
			return
		}

		// A diagnostic bundle an edge is relaying for one of its clients (#1991). Beside the
		// other /api/internal/* endpoints because it is the same thing they are: something
		// an edge holds and only the control plane can store, authenticated by the edge
		// token. It is NOT on the control channel -- a bundle is up to 6 MB against a
		// 128 KB frame limit, and an oversized frame closes the connection that also carries
		// kicks, schedules and blacklist pushes.
		if r.Method == http.MethodPost && r.URL.Path == "/api/internal/edge-diagnostics" {
			s.handleEdgeDiagnosticsUpload(w, r)
			return
		}

		// The client's diagnostic upload (#1894). A client endpoint, not an admin one:
		// registering it under handleAdminEndpoints made it unreachable, and the client
		// would have POSTed into a 404 with nothing reporting a problem.
		//
		// Authorised by the collection command the body carries, not by who is calling, so
		// it needs no admin session -- and must not be behind one.
		if r.URL.Path == "/api/client/diagnostics/upload" {
			s.handleDiagnosticsUpload(w, r)
			return
		}

		// `lfr-tunnel login` checking the token it is about to save (#2458). Authenticated by
		// the token under test, so it must not sit behind a session either.
		if r.Method == http.MethodGet && r.URL.Path == "/api/client/token-check" {
			s.handleClientTokenCheck(w, r)
			return
		}

		if r.Method == http.MethodPost && r.URL.Path == "/api/tunnel-status" {
			s.handleTunnelStatus(w, r)
			return
		}

		if r.Method == http.MethodPost && r.URL.Path == "/api/deregister" {
			s.handleDeregister(w, r)
			return
		}

		if r.Method == http.MethodGet && r.URL.Path == "/api/domains" {
			s.handleDomains(w, r)
			return
		}

		if r.Method == http.MethodPost && r.URL.Path == "/api/local/broadcast" {
			s.handleLocalBroadcast(w, r)
			return
		}

		if r.Method == http.MethodGet && r.URL.Path == "/api/version" {
			privacyURL := s.cfg.PrivacyPolicyURL
			if privacyURL == "" {
				privacyURL = "/privacy"
			}
			cookieURL := s.cfg.CookiePolicyURL
			if cookieURL == "" {
				cookieURL = "/cookies"
			}

			s.maintMutex.RLock()
			isMaint := s.maintenanceMode
			maintScheduled := s.maintScheduledAt
			s.maintMutex.RUnlock()

			maintStr := "false"
			if isMaint {
				maintStr = "true"
			} else if !maintScheduled.IsZero() && time.Now().Before(maintScheduled) {
				maintStr = "pending"
			}

			consentStr := "false"
			if s.cfg.EnforcePolicyConsent {
				consentStr = "true"
			}

			// nil rather than a zero-valued object when no credit is owed, so a portal can
			// test presence. An empty object would render an anchor to nowhere.
			var geoAttributionPayload any
			if attr, owed := s.geoAttribution(); owed {
				geoAttributionPayload = attr
			}

			// Apply default InstallDir fallbacks if not configured
			effectivePlatforms := make(map[string]config.PlatformConfig)
			for k, v := range s.cfg.ClientPlatforms {
				effectivePlatforms[k] = v
			}
			fallbacks := map[string]string{
				"macos_arm64": "~/liferay/lfr-tunnel",
				"macos_amd64": "~/liferay/lfr-tunnel",
				"linux_amd64": "~/liferay/lfr-tunnel",
				// Backslashes for Windows. The EDR exclusion is matched literally after the username
				// -- C:\Users\*\liferay\lfr-tunnel\lfr-tunnel.exe -- so handing the PowerShell
				// installer a POSIX path would make it normalise separators itself, which is logic
				// that cannot be exercised anywhere but Windows (#1591, #2507).
				"windows_amd64": `~\liferay\lfr-tunnel`,
			}
			for key, fallback := range fallbacks {
				if p, ok := effectivePlatforms[key]; ok {
					if p.InstallDir == "" {
						p.InstallDir = fallback
						effectivePlatforms[key] = p
					}
				}
			}

			dockerImg := s.cfg.DockerImage

			latestClientVer := s.cfg.LatestClientVersion
			if latestClientVer == "" {
				latestClientVer = config.Version
			}

			// Built in one place so the node-set fingerprint on the heartbeat (#1937) is a
			// hash of exactly what is advertised here, and the two cannot drift.
			regions, regionsUnavailable := s.advertisedRegions()

			respondJSON(w, http.StatusOK, map[string]interface{}{
				"latest_version": latestClientVer,
				"min_version":    s.cfg.MinClientVersion,
				// Whether THIS gateway refuses a too-old client itself, rather than relying on
				// the client to refuse itself (#1988). A client that sees this defers the
				// decision to registration, where a per-user grace window applies; a client
				// talking to a gateway that predates this sees nothing and keeps its own hard
				// stop, so enforcement is never weaker than it was.
				"min_version_server_enforced": true,
				"server_version":              config.Version,
				"domain_allocation_rule":      s.getDomainAllocationRule(),
				"documentation_url":           s.cfg.DocumentationURL,
				"repository_url":              s.cfg.RepositoryURL,
				"secure_token_guide_url":      s.cfg.SecureTokenGuideURL,
				"docker_hub_url":              s.cfg.DockerHubURL,
				"status_page_url":             s.cfg.StatusPageURL,
				"privacy_policy_url":          privacyURL,
				"cookie_policy_url":           cookieURL,
				"maintenance_mode":            maintStr,
				"enforce_policy_consent":      consentStr,
				"docker_image":                dockerImg,
				"docker_bypass_url":           s.cfg.DockerBypassURL,
				"client_platforms":            effectivePlatforms,
				// The geo vendor's credit, when one is owed (#2044). Public on purpose: the
				// login screen has no session and cannot call the admin-only locations route,
				// and every supported vendor's licence obliges a VISIBLE credit -- so the one
				// surface every visitor sees has to be able to render it.
				"geo_attribution":          geoAttributionPayload,
				"regions":                  regions,
				"regions_unavailable":      regionsUnavailable,
				"disable_client_downloads": s.cfg.DisableClientDownloads,
				"disable_brew":             s.cfg.DisableBrew,
				"disable_scoop":            s.cfg.DisableScoop,
				"start_time":               s.startTime.Format(time.RFC3339),
				"uptime_seconds":           int(time.Since(s.startTime).Seconds()),
				"force_mfa":                s.cfg.ForceMFA,
				// Which resources this gateway will let be permanent, and on whose say-so
				// (#2264). Advertised, not enforced: both portal arms and the client render
				// the option from this, and the server refuses independently at every create
				// and grant path. The role gate these replace lived only in the two portals,
				// which is how one arm could disagree with the other for months (#2259).
				"never_expires": map[string]string{
					"tokens":         s.cfg.NeverExpiresTokens().String(),
					"subdomains":     s.cfg.NeverExpiresSubdomains().String(),
					"custom_domains": s.cfg.NeverExpiresCustomDomains().String(),
				},
				"enable_onboarding": s.cfg.EnableOnboarding,
				// No owner_email here (#2297). This route takes no credentials, and the
				// owner's address is personal data that is public by none of the routes the
				// rest of this payload is public by -- supported_domains and regions are in
				// DNS and in Certificate Transparency, an email address is in neither. Its
				// only consumer hid a Delete button that api.go refuses independently, so
				// publishing it to the internet bought a cosmetic saving. The admin-only
				// handleAdminSettings still carries it, and that is what a portal reads.
				"supported_domains": s.tunnelDomains(),
				// How long a client should keep trying to reattach to this gateway before
				// handing control back to its own region failover (#1946). Advertised so the
				// number can be corrected without a client release; omitted when unset, in
				// which case the client keeps its compiled-in default. See
				// pkg/client/client.go's reconnect window for the bounds a client will accept
				// -- a client clamps this rather than trusting it, because a mistyped value
				// here would otherwise either undo the fix or starve failover fleet-wide.
				"client_reconnect_seconds": int(s.cfg.ClientReconnectWindow.Seconds()),
				// The general settings block (#1948). Tuning values go here from now on, so
				// the next several decisions cost no client release. Kept ALONGSIDE the
				// top-level client_reconnect_seconds rather than replacing it: clients
				// shipped before the block read only the old field, and dropping it would
				// silently return them to their compiled-in default.
				//
				// Only non-zero values are sent, so "this gateway has no opinion" stays
				// expressible and a client falls back to its own default rather than to a
				// zero it would have to special-case.
				"client_settings": s.advertisedClientSettings(),
			})
			return
		}

		if r.Method == http.MethodGet && r.URL.Path == "/api/check-subdomain" {
			s.handleCheckSubdomain(w, r)
			return
		}

		// An Edge cannot answer a control-plane question, and must say THAT rather than
		// refusing the credential (#2123).
		//
		// Reservations, users and audit live in central's database. An Edge has none, so
		// validatePAT returns false on `s.db == nil` before it reads the token at all, and
		// every one of these routes answered `401 Unauthorized` about a credential that was
		// perfectly good -- the same PAT that had registered the tunnel through that very
		// node seconds earlier, because registration is the one path taught to forward.
		//
		// "Unauthorized" sends whoever reads it to check tokens, permissions, expiry and
		// revocation, none of which is wrong. It cost a live debugging session with a broken
		// tunnel to find, when the status code could have answered it immediately.
		//
		// It is reachable precisely because an Edge's nginx sends every /api/ path straight
		// here -- only `location /` redirects browsers to the control plane.
		//
		// NOT fixed by forwarding: that would have Edges relaying users' personal access
		// tokens on paths with no need to see them. See .agents/skills/edge-sync/SKILL.md.
		if s.holdsNoControlPlaneData() && isControlPlanePath(r.URL.Path) {
			s.respondMisdirected(w, r)
			return
		}

		if r.Method == http.MethodGet && r.URL.Path == "/api/portal/telemetry/ws" {
			s.handleTelemetryWS(w, r)
			return
		}

		if r.Method == http.MethodPost && r.URL.Path == "/api/register-request" {
			s.handleRegisterRequest(w, r)
			return
		}

		if r.Method == http.MethodGet && r.URL.Path == "/api/unsubscribe" {
			s.handleUnsubscribe(w, r)
			return
		}

		if r.Method == http.MethodGet && r.URL.Path == "/api/i18n" {
			s.handleGetI18n(w, r)
			return
		}

		if (r.Method == http.MethodGet || r.Method == http.MethodPost) && r.URL.Path == "/api/admin/approve" {
			s.handleApproveUser(w, r)
			return
		}

		// Same GET-describes / POST-performs split as the approve route above, and for the same
		// reason (#1143): the link is emailed into a Slack channel where previews and crawlers
		// follow URLs (#1830).
		if (r.Method == http.MethodGet || r.Method == http.MethodPost) && r.URL.Path == "/api/admin/reject" {
			s.handleRejectUser(w, r)
			return
		}

		if r.Method == http.MethodGet && r.URL.Path == "/api/claim" {
			s.handleClaimToken(w, r)
			return
		}

		if r.Method == http.MethodGet && r.URL.Path == "/setup" {
			s.handleSetupPage(w, r)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/api/complete-setup" {
			s.handleCompleteSetup(w, r)
			return
		}

		if r.Method == http.MethodGet && r.URL.Path == "/api/verify-email" {
			s.handleVerifyEmail(w, r)
			return
		}

		if r.Method == http.MethodPost && r.URL.Path == "/api/auth/magic-link" {
			s.handleAdminMagicLink(w, r)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/api/auth/report" {
			s.handleAuthReport(w, r)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/api/auth/report-registration" {
			s.handleReportRegistration(w, r)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/api/auth/decline" {
			s.handleAuthDecline(w, r)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/api/auth/verify" {
			s.handleAdminVerify(w, r)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/api/auth/mfa-verify" {
			s.handleMFAVerify(w, r)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/api/auth/logout" {
			s.handleAdminLogout(w, r)
			return
		}

		if r.Method == http.MethodGet && r.URL.Path == "/api/auth/providers" {
			s.handleAuthProviders(w, r)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/api/auth/login" {
			s.handleSSOLogin(w, r)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/api/auth/callback" {
			s.handleSSOCallback(w, r)
			return
		}
		if (r.Method == http.MethodGet || r.Method == http.MethodPost) && r.URL.Path == ssoConfirmPath {
			s.handleSSOConfirm(w, r)
			return
		}

		if r.Method == http.MethodGet && r.URL.Path == "/api/integrations/slack/callback" {
			s.handleSlackOAuthCallback(w, r)
			return
		}

		if r.Method == http.MethodGet && r.URL.Path == "/api/me" {
			s.handleGetMe(w, r)
			return
		}

		if r.Method == http.MethodPut && r.URL.Path == "/api/me" {
			s.handleUpdateMe(w, r)
			return
		}

		if r.Method == http.MethodPost && r.URL.Path == "/api/me/view-as" {
			s.handleViewAs(w, r)
			return
		}

		if r.Method == http.MethodPost && r.URL.Path == "/api/me/delete-account" {
			s.handleSelfDeleteAccount(w, r)
			return
		}

		if r.Method == http.MethodPost && r.URL.Path == "/api/me/onboarding" {
			s.handleUpdateOnboarding(w, r)
			return
		}

		if r.Method == http.MethodGet && r.URL.Path == "/api/portal/edge-health" {
			s.handleEdgeHealth(w, r)
			return
		}

		if r.Method == http.MethodPost && r.URL.Path == "/api/portal/edge-action" {
			s.handleEdgeAction(w, r)
			return
		}

		if r.Method == http.MethodGet && r.URL.Path == "/api/portal/reservations" {
			s.handleListReservations(w, r)
			return
		}

		if r.Method == http.MethodGet && r.URL.Path == "/api/portal/vanity-domain-status" {
			s.handleListVanityDomainStatus(w, r)
			return
		}

		if r.Method == http.MethodPost && r.URL.Path == "/api/portal/reservations" {
			s.handleCreateReservation(w, r)
			return
		}

		// Its own route rather than a mode of POST /reservations: the two validate opposite
		// things (a subdomain on a served domain, versus a domain this gateway does NOT serve)
		// and differ on expiry, quota and what a conflict means (#2222).
		if r.Method == http.MethodPost && r.URL.Path == "/api/portal/custom-domains" {
			s.handleCreateCustomDomain(w, r)
			return
		}

		if r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/portal/reservations/") {
			s.handleDeleteReservation(w, r)
			return
		}

		if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/portal/reservations/") && strings.HasSuffix(r.URL.Path, "/request-extension") {
			s.handleRequestExtension(w, r)
			return
		}

		if r.Method == http.MethodPost && r.URL.Path == "/api/portal/reservations/promote" {
			s.handlePromoteReservation(w, r)
			return
		}

		if r.Method == http.MethodPost && r.URL.Path == "/api/portal/reservations/access-control" {
			s.handleUpdateReservationAccessControl(w, r)
			return
		}

		if r.Method == http.MethodPost && r.URL.Path == "/api/portal/reservations/headers" {
			s.handleUpdateReservationHeaders(w, r)
			return
		}

		if r.Method == http.MethodGet && r.URL.Path == "/api/portal/generate-subdomain" {
			s.handleGenerateSubdomain(w, r)
			return
		}

		if r.Method == http.MethodGet && r.URL.Path == "/api/portal/invitations" {
			s.handleListInvitations(w, r)
			return
		}

		if r.Method == http.MethodPost && r.URL.Path == "/api/portal/invitations" {
			s.handleCreateInvitation(w, r)
			return
		}

		if r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/portal/invitations/") {
			s.handleDeleteInvitation(w, r)
			return
		}

		if r.Method == http.MethodGet && r.URL.Path == "/api/portal/invitations/claim" {
			s.handleClaimInvitation(w, r)
			return
		}

		if r.Method == http.MethodPost && r.URL.Path == "/api/portal/csr/sign" {
			s.handleCSRSignInvitation(w, r)
			return
		}

		if r.Method == http.MethodGet && r.URL.Path == "/api/mfa/setup" {
			s.handleMFASetup(w, r)
			return
		}

		if r.Method == http.MethodPost && r.URL.Path == "/api/mfa/enable" {
			s.handleMFAEnable(w, r)
			return
		}

		if r.Method == http.MethodPost && r.URL.Path == "/api/mfa/disable" {
			s.handleMFADisable(w, r)
			return
		}

		if r.Method == http.MethodPost && r.URL.Path == "/api/me/dismiss-message" {
			s.handleDismissMessage(w, r)
			return
		}

		if r.Method == http.MethodGet && r.URL.Path == "/api/analytics" {
			s.handleGetAnalytics(w, r)
			return
		}

		if r.Method == http.MethodGet && r.URL.Path == "/api/analytics/ping" {
			s.handleAnalyticsPing(w, r)
			return
		}

		if r.Method == http.MethodGet && r.URL.Path == "/api/tokens/export" {
			s.handleExportTokensCSV(w, r)
			return
		}

		if r.Method == http.MethodGet && r.URL.Path == "/api/tokens" {
			s.handleListTokens(w, r)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/api/tokens" {
			s.handleCreateToken(w, r)
			return
		}
		// Ordered BEFORE the DELETE prefix match below is irrelevant (different methods), but
		// it must come before any future POST prefix on /api/tokens/ for the same reason the
		// admin block orders /extend ahead of the bare prefix (#2267).
		if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/tokens/") && strings.HasSuffix(r.URL.Path, "/request-permanence") {
			s.handleRequestTokenPermanence(w, r)
			return
		}
		if r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/tokens/") {
			s.handleDeleteToken(w, r)
			return
		}

		if strings.HasPrefix(r.URL.Path, "/api/admin/") && r.URL.Path != "/api/admin/approve" {
			s.handleAdminEndpoints(w, r)
			return
		}

		// Route Chisel WebSocket handshake/tunnel request
		isUpgrade := strings.ToLower(r.Header.Get("Upgrade")) == "websocket"
		if isUpgrade || strings.HasPrefix(r.URL.Path, "/tunnel") {
			s.maintMutex.RLock()
			isMaint := s.maintenanceMode
			s.maintMutex.RUnlock()
			if isMaint {
				http.Error(w, "Service Unavailable - Gateway is currently undergoing maintenance.", http.StatusServiceUnavailable)
				return
			}
			r.URL.Path = "/"
			s.chiselProxy.ServeHTTP(w, r)
			return
		}

		if r.Method == http.MethodGet && r.URL.Path == "/privacy" {
			s.handlePrivacyFallback(w, r)
			return
		}

		if r.Method == http.MethodGet && r.URL.Path == "/cookies" {
			s.handleCookiesFallback(w, r)
			return
		}

		if r.Method == http.MethodGet && (r.URL.Path == "/install" || r.URL.Path == "/install.sh") {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			scriptBytes, err := staticFS.ReadFile("static/install.sh")
			if err != nil {
				http.Error(w, "Failed to read install script", http.StatusInternalServerError)
				return
			}

			scriptStr := string(scriptBytes)
			scriptStr = strings.ReplaceAll(scriptStr, "{{SERVER_URL}}", s.getPublicServerURL(r))

			getInstallDir := func(platform string, fallback string) string {
				if p, ok := s.cfg.ClientPlatforms[platform]; ok && p.InstallDir != "" {
					return p.InstallDir
				}
				return fallback
			}

			scriptStr = strings.ReplaceAll(scriptStr, "{{LFR_TUNNEL_MACOS_AMD64_INSTALL_DIR}}", getInstallDir("macos_amd64", "~/liferay/lfr-tunnel"))
			scriptStr = strings.ReplaceAll(scriptStr, "{{LFR_TUNNEL_MACOS_ARM64_INSTALL_DIR}}", getInstallDir("macos_arm64", "~/liferay/lfr-tunnel"))
			scriptStr = strings.ReplaceAll(scriptStr, "{{LFR_TUNNEL_LINUX_AMD64_INSTALL_DIR}}", getInstallDir("linux_amd64", "~/liferay/lfr-tunnel"))
			// Backward compatibility fallback for legacy non-prefixed placeholders
			scriptStr = strings.ReplaceAll(scriptStr, "{{MACOS_AMD64_INSTALL_DIR}}", getInstallDir("macos_amd64", "~/liferay/lfr-tunnel"))
			scriptStr = strings.ReplaceAll(scriptStr, "{{MACOS_ARM64_INSTALL_DIR}}", getInstallDir("macos_arm64", "~/liferay/lfr-tunnel"))
			scriptStr = strings.ReplaceAll(scriptStr, "{{LINUX_AMD64_INSTALL_DIR}}", getInstallDir("linux_amd64", "~/liferay/lfr-tunnel"))

			if _, err := w.Write([]byte(scriptStr)); err != nil {
				log.Printf("[Warning] Failed to write response: %v", err)
			}
			return
		}

		if r.Method == http.MethodGet && r.URL.Path == "/install.ps1" {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			scriptBytes, err := staticFS.ReadFile("static/install.ps1")
			if err != nil {
				http.Error(w, "Failed to read install script", http.StatusInternalServerError)
				return
			}

			scriptStr := string(scriptBytes)
			scriptStr = strings.ReplaceAll(scriptStr, "{{SERVER_URL}}", s.getPublicServerURL(r))

			getInstallDir := func(platform string, fallback string) string {
				if p, ok := s.cfg.ClientPlatforms[platform]; ok && p.InstallDir != "" {
					return p.InstallDir
				}
				return fallback
			}

			scriptStr = strings.ReplaceAll(scriptStr, "{{LFR_TUNNEL_WINDOWS_AMD64_INSTALL_DIR}}", getInstallDir("windows_amd64", `~\liferay\lfr-tunnel`))
			scriptStr = strings.ReplaceAll(scriptStr, "{{WINDOWS_AMD64_INSTALL_DIR}}", getInstallDir("windows_amd64", `~\liferay\lfr-tunnel`))

			if _, err := w.Write([]byte(scriptStr)); err != nil {
				log.Printf("[Warning] Failed to write response: %v", err)
			}
			return
		}

		if r.Method == http.MethodGet && r.URL.Path == "/api/healthz" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			if _, err := w.Write(s.healthzPayload()); err != nil {
				log.Printf("[Warning] Failed to write response: %v", err)
			}
			return
		}

		if strings.HasPrefix(r.URL.Path, "/static/") {
			http.FileServer(http.FS(staticFS)).ServeHTTP(w, r)
			return
		}

		if (r.Method == http.MethodGet || r.Method == http.MethodHead) && r.URL.Path == "/favicon.ico" {
			r.URL.Path = "/static/favicon.ico"
			http.FileServer(http.FS(staticFS)).ServeHTTP(w, r)
			return
		}

		if (r.Method == http.MethodGet || r.Method == http.MethodHead) && r.URL.Path == "/robots.txt" {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			if _, err := w.Write([]byte("User-agent: *\nDisallow: /\n")); err != nil {
				log.Printf("[Warning] Failed to write response: %v", err)
			}
			return
		}

		// Every portal page: V2 at /portal, V1 for admins at classic_portal_path, and the
		// redirects from every older entry point (#2528).
		if s.routePortalPage(w, r) {
			return
		}
	}

	// Data plane requests -> Route to ProxyHandler
	s.maintMutex.RLock()
	isMaint := s.maintenanceMode
	s.maintMutex.RUnlock()
	if isMaint {
		s.handleVisitorMaintenancePage(w, r)
		return
	}

	if inQuarantine, qHost, qRelease := s.checkQuarantineStatus(host); inQuarantine {
		s.handleVisitorGonePage(w, r, qHost, qRelease)
		return
	}

	s.proxyHandler.ServeHTTP(w, r)
}

// handleRegister parses registration request and responds with leases.
// serveDashboardHTML writes the Portal V1 document.
//
// Extracted for #1513: V1 is now served at /, /admin, /portal AND at every path beneath
// /portal/ and /admin/, so the cache-busting rewrite could no longer sit inline at one of
// those call sites. Two copies of it would drift, and the failure mode is a stale
// dashboard.js served to everyone after a release.
//
// It takes the request for #2271: the shell's root element is rewritten to declare the locale
// this request resolves to, so the document is not English-until-the-bundle-runs. dashboard.js
// remains the authority once it does run -- it alone can see the `lfr_lang` preference, and it
// handles a switch with no reload -- so the server value only has to be right for the first paint.
func (s *Server) serveDashboardHTML(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// The document now depends on a request HEADER, so it is no longer cacheable by URL alone
	// (#2271). Without this a shared cache is free to hand the first visitor's locale to the next
	// -- the `?lang=` form is already part of the cache key, Accept-Language is not.
	w.Header().Set("Vary", "Accept-Language")
	w.WriteHeader(http.StatusOK)
	htmlContent := strings.ReplaceAll(dashboardHTML, "/static/dashboard.js", "/static/dashboard.js?v="+config.Version)
	htmlContent = strings.ReplaceAll(htmlContent, "/static/dashboard.css", "/static/dashboard.css?v="+config.Version)
	lang := s.ResolveLocale(r)
	htmlContent = withDocumentLocale(htmlContent, lang, GetDirection(lang))
	if _, err := w.Write([]byte(htmlContent)); err != nil {
		log.Printf("[Warning] Failed to write response: %v", err)
	}
}

func (s *Server) canUserAutoReserve(userRec *db.User) bool {
	if userRec != nil && s.cfg.RoleSettings != nil {
		if rs, ok := s.cfg.RoleSettings[userRec.Role]; ok && rs.AllowAutoReservation != nil {
			return *rs.AllowAutoReservation
		}
	}
	return s.cfg.AllowClientAutoReservation
}

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	// Turn new sessions away while this gateway empties. Announcing a drain and then accepting
	// registrations means a client can land on a node that is seconds from restarting, and be
	// moved again immediately -- a drain that moves the same client twice (#1238).
	//
	// healthz already advertises "draining", and a client that probes will not elect this
	// gateway at all. This is for the ones that do not: a -server pinned client, an older
	// build, or a registration already in flight when the drain was announced.
	//
	// 503 with Retry-After, because the condition is temporary and the client should come back
	// rather than treat the gateway as broken. Answering 200 and then dying is worse than a
	// clear refusal.
	if s.isDraining() {
		w.Header().Set("Retry-After", strconv.Itoa(drainRetryAfterSeconds))
		s.respondRegisterResponse(w, http.StatusServiceUnavailable, r, RegisterResponse{
			Status: "error",
			Error:  "this gateway is restarting shortly; retry in a moment or elect another region",
		})
		return
	}

	var req RegisterRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.respondRegisterResponse(w, http.StatusBadRequest, r, RegisterResponse{Status: "error", Error: "invalid JSON payload"})
		return
	}

	if s.cfg.ControlPlaneURL != "" {
		s.handleEdgeRegisterProxy(w, r, req)
		return
	}

	// Validate auth token. The refusal is FINAL for the client (#2342); an unavailable token
	// store is not a refusal, and is answered 503 so the client retries instead (#2347).
	user, pat, verdict := s.authenticateToken(req.AuthToken)
	switch verdict {
	case tokenRefused:
		s.respondRegisterResponse(w, http.StatusUnauthorized, r, RegisterResponse{Status: "error", Error: "unauthorized"})
		return
	case tokenStoreUnavailable:
		w.Header().Set("Retry-After", strconv.Itoa(tokenStoreUnavailableRetrySeconds))
		s.respondRegisterResponse(w, http.StatusServiceUnavailable, r, RegisterResponse{Status: "error", Error: tokenStoreUnavailableMessage})
		return
	}

	// Fetch database user record if available to enforce user-level quota and preferences
	var userRec *db.User
	if s.db != nil {
		userRec, _ = s.db.GetUser(user.ID) //nolint:errcheck
	}

	// Outstanding policy consent (#1707). This is where the client first sees the new
	// version, so it is recorded here -- a CLI-only user's grace window starts when they
	// run a tunnel, not only if they happen to open the portal.
	//
	// Placed on NEW tunnel establishment and nowhere else. Deliberately NOT on the
	// reverse-proxy request path and NOT on the edge control-plane connection: an
	// established tunnel keeps running until it disconnects naturally. This is a service
	// used for live customer demos, and no tunnel survives a restart, so refusing the next
	// one enforces the policy just as completely as cutting the current one -- without the
	// single worst outcome the five-day warning exists to prevent.
	consent := s.policyConsentState(userRec, true)
	if consent.Blocking() {
		c := consent
		s.respondRegisterResponse(w, http.StatusForbidden, r, RegisterResponse{
			Status:        "error",
			Error:         policyConsentRefusalMessage(consent),
			PolicyConsent: &c,
		})
		return
	}

	// The minimum client version, enforced HERE rather than only advertised (#1988).
	//
	// The client has checked itself against /api/version since the floor existed, and that
	// reaches exactly the clients new enough to contain the check -- never the ones the floor
	// exists for. This is the half that does not depend on the client's goodwill.
	//
	// Same placement and the same reasoning as the consent gate above: on NEW tunnel
	// establishment and nowhere else. An established tunnel keeps running, because no tunnel
	// survives a restart and refusing the next one enforces the floor just as completely
	// without ending a live demo mid-sentence.
	minVersion := s.minVersionState(userRec, req.ClientVersion, true)
	if minVersion.Blocking() {
		m := minVersion
		s.respondRegisterResponse(w, http.StatusForbidden, r, RegisterResponse{
			Status:     "error",
			Error:      minVersionRefusalMessage(minVersion),
			MinVersion: &m,
		})
		return
	}

	// Determine active domains to register dynamically based on rules and request Host
	activeDomains := topRankedDomain(s.getActiveDomainsForRequest(r, userRec))

	// Validate custom domain format if provided
	if req.CustomDomain != "" && !isValidCustomDomain(req.CustomDomain) {
		s.respondRegisterResponse(w, http.StatusBadRequest, r, RegisterResponse{Status: "error", Error: "invalid custom domain format"})
		return
	}

	if req.CustomDomain != "" {
		activeDomains = []string{req.CustomDomain}
		req.SubdomainPrefix = ""
	}

	// Enforce subdomain/custom domain reservation checks and handle random generation
	if req.CustomDomain != "" {
		// Custom domain requested
		// 1. Verify availability in registry (in-memory leases)
		if _, exists := s.registry.GetLease(req.CustomDomain); exists {
			s.respondRegisterResponse(w, http.StatusConflict, r, RegisterResponse{Status: "error", Error: "Domain is already taken"})
			return
		}

		// 2. Verify reservation and quarantine rules in DB.
		//
		// NOT applySubdomainReservationPolicy, deliberately (#2018). This branch looks like the
		// subdomain one and is a different policy: it keys reservations on Subdomain == "", it
		// is bounded by the smaller getUserMaxCustomDomains quota rather than
		// getUserMaxReservations (#1004), it creates PERMANENT reservations rather than
		// role-expiring ones (#1009), and it says "Domain" where the other says "Subdomain".
		// Only the quarantine-cutoff test is genuinely shared, so only that is shared --
		// forcing the rest through one function would have changed behaviour on five axes.
		if s.db != nil {
			var domainsToReserve []string
			d := req.CustomDomain
			existing, err := s.db.GetSubdomainReservationByName("", d)
			if err == nil && existing != nil {
				switch s.standingOf(existing) {
				case reservationQuarantined:
					if existing.UserID != user.ID {
						s.respondRegisterResponse(w, http.StatusConflict, r, RegisterResponse{Status: "error", Error: "Domain is currently in quarantine"})
						return
					}
					// Quarantined but belongs to this user. We need to extend/re-reserve it.
					domainsToReserve = append(domainsToReserve, d)
				case reservationLapsed:
					// Past quarantine, delete expired reservation and re-reserve
					if err := s.db.DeleteSubdomainReservation(existing.ID); err != nil {
						slog.Info(fmt.Sprintf("[Server] Failed to delete lapsed custom-domain reservation for %s: %v", d, err))
					}
					domainsToReserve = append(domainsToReserve, d)
				case reservationLive:
					if existing.UserID != user.ID {
						s.respondRegisterResponse(w, http.StatusConflict, r, RegisterResponse{Status: "error", Error: "Domain is reserved by another user"})
						return
					}
				}
			} else {
				// No reservation exists
				if s.canUserAutoReserve(userRec) {
					domainsToReserve = append(domainsToReserve, d)
				} else {
					s.respondRegisterResponse(w, http.StatusForbidden, r, RegisterResponse{Status: "error", Error: "this custom domain is not registered to you -- register it in the portal, beside your subdomain reservations, then connect again"})
					return
				}
			}

			// If we have domains to auto-reserve, verify quota limit first. Custom domains
			// are tracked against their own, smaller getUserMaxCustomDomains quota, not the
			// plain subdomain one -- see the config.ServerConfig.DefaultMaxCustomDomains
			// comment (#1004).
			if len(domainsToReserve) > 0 {
				limit := s.cfg.DefaultMaxCustomDomains
				if userRec != nil {
					limit = s.getUserMaxCustomDomains(userRec)
				}

				list, err := s.db.ListSubdomainReservationsByUserID(user.ID)
				activeCount := 0
				if err == nil {
					for _, res := range list {
						if res.Subdomain != "" {
							continue
						}
						if res.ExpiresAt == nil || res.ExpiresAt.After(time.Now()) {
							activeCount++
						}
					}
				}

				needed := len(domainsToReserve)
				if limit >= 0 && activeCount+needed > limit {
					s.respondRegisterResponse(w, http.StatusForbidden, r, RegisterResponse{Status: "error", Error: "Custom domain reservation quota limit reached"})
					return
				}

				// Create the reservations
				for _, d := range domainsToReserve {
					// Delete any existing quarantined or expired reservation for this user first
					if existing, err := s.db.GetSubdomainReservationByName("", d); err == nil && existing != nil {
						_ = s.db.DeleteSubdomainReservation(existing.ID) //nolint:errcheck
					}
					res := &db.SubdomainReservation{
						UserID:    user.ID,
						Subdomain: "",
						Domain:    d,
						// Permanent where never_expires.custom_domains says so (#2264).
						//
						// This is the CLIENT's door: `lfr-tunnel -domain x.example.com`
						// with auto-reservation lands here, not in the portal service, and
						// writes the row itself. A policy applied only at the two portal
						// entry points would have left a client able to obtain exactly what
						// the portals refuse -- which is the shape of the bug this whole
						// setting replaces, one layer down.
						//
						// The reasoning for the old unconditional nil still holds and is
						// why an operator may well choose "allowed": the expiry+quarantine+
						// extension model exists to reclaim a shared, contested namespace,
						// and nobody else can ever claim this exact domain because it
						// belongs to the requesting user externally through DNS.
						// reservationExpiry with the CUSTOM DOMAIN kind, not the
						// subdomain expiry passed in as a fallback. That was the same
						// misattribution the portal path had -- a custom domain taking
						// its lifetime, and its permanence, from subdomain settings --
						// left behind here because the two paths had separate copies of
						// the logic (#2264).
						ExpiresAt: reservationExpiry(s.cfg, resourceKindCustomDomain, user, time.Now()),
					}
					if err := s.db.CreateSubdomainReservation(res); err != nil {
						slog.Info(fmt.Sprintf("[Server] Failed to auto-create reservation for custom domain %s: %v", d, err))
					}
				}
			}
		}
	} else {
		requestedRandom := req.SubdomainPrefix == "" || req.SubdomainPrefix == "random"
		if requestedRandom {
			// Shared with handleEdgeRegister (#2020), which used to check strictly less --
			// see grantRandomSubdomain for what that cost once tunnel_domains made both
			// gateways issue the same hostname.
			granted, ok := s.grantRandomSubdomain(activeDomains, userRec)
			if !ok {
				s.respondRegisterResponse(w, http.StatusInternalServerError, r, RegisterResponse{Status: "error", Error: randomSubdomainRefusal})
				return
			}
			req.SubdomainPrefix = granted
		} else {
			// 1. Verify availability in registry (in-memory leases)
			var available bool
			var reason string
			var pickedDomain string

			for _, d := range activeDomains {
				avail, rsn := s.registry.CheckSubdomainForUser(req.SubdomainPrefix, []string{d}, user.ID)
				if avail {
					available = true
					pickedDomain = d
					break
				}
				reason = rsn
			}

			if !available {
				s.respondRegisterResponse(w, http.StatusConflict, r, RegisterResponse{Status: "error", Error: "Subdomain is already taken: " + reason})
				return
			}

			activeDomains = []string{pickedDomain}

			// 2. Verify reservation and quarantine rules in DB.
			//
			// The policy itself lives in registration_policy.go and is shared with
			// handleEdgeRegister (#2018) -- the two used to hold byte-identical copies of it,
			// and only the wire format of a refusal differs. This path answers with a
			// RegisterResponse the client parses.
			if s.db != nil {
				if refusal := s.applySubdomainReservationPolicy(req.SubdomainPrefix, activeDomains, user, userRec); refusal != nil {
					s.respondRegisterResponse(w, refusal.Status, r, RegisterResponse{Status: "error", Error: refusal.Message})
					return
				}
			}
		}
	}

	// Update reservation with registration passcode & whitelist_ips if specified, and keep what
	// each domain's lease must enforce: the proxy reads access control from the lease rather than
	// querying per request (#1329).
	//
	// Shared with handleEdgeRegister (#2032), which held a copy that had already diverged on how
	// it handled a failed write. See resolveAccessControls.
	accessByDomain := s.resolveAccessControls(req.SubdomainPrefix, activeDomains, user.ID, req.Passcode, req.WhitelistIPs)

	effectiveLimit := s.effectiveTunnelRateLimit(req.RateLimit, userRec)

	clientIP := s.clientIP(r)
	// Shared with handleEdgeRegister (#2020): the same five lines lived in both handlers.
	s.recordClientVersionAndOS(userRec, req.ClientVersion, req.ClientOS)

	s.recordRegionProbes(userRec, req.RegionProbes)
	s.recordRegionSource(userRec, req.RegionSource)

	// Resolve the country in memory and drop the address (#1152). Nothing downstream of
	// this sees the pair, and a failure here cannot fail the registration.
	//
	// userRec, not the `user` this branch originally referenced: that identifier does not
	// exist at this point on master, and observeGeoLocation is nil-safe on an empty ID, so
	// an anonymous registration simply is not counted rather than panicking.
	if userRec != nil {
		s.observeGeoLocation(userRec.ID, clientIP)
	}

	// Enforce active tunnels limit
	if s.registry != nil {
		leases := s.registry.ListLeases()
		uniqueSubs := make(map[string]bool)
		for _, l := range leases {
			if l.UserID == user.ID {
				uniqueSubs[l.SubdomainPrefix] = true
			}
		}
		userTunnelsCount := len(uniqueSubs)

		// The limit itself is resolved in one place for both registration paths (#2018).
		// Only the COUNT above stays here: a directly-registering client has no edge leases
		// to add, and the edge path does, so the counting legitimately differs.
		maxTunnels := s.maxActiveTunnelsFor(user, userRec)

		isReconnecting := uniqueSubs[req.SubdomainPrefix]

		if maxTunnels > 0 && userTunnelsCount >= maxTunnels && !isReconnecting {
			s.respondRegisterResponse(w, http.StatusForbidden, r, RegisterResponse{
				Status: "error",
				Error:  activeTunnelLimitRefusal(maxTunnels),
			})
			return
		}
	}

	// The hard stage of the bandwidth quota (#1959). A terminated tunnel that can
	// immediately re-register is not enforcement, so the refusal stands until the period
	// resets or an administrator raises this user's allowance.
	if refusal := s.quotaRegistrationRefusal(user.ID); refusal != "" {
		s.respondRegisterResponse(w, http.StatusForbidden, r, RegisterResponse{Status: "error", Error: refusal})
		return
	}

	// Register in registry
	sessionToken, remotes, err := s.registry.Register(user.ID, req.SubdomainPrefix, req.Ports, activeDomains, effectiveLimit, clientIP, req.BasicAuth, req.AddedHeaders)
	if err != nil {
		s.respondRegisterResponse(w, http.StatusConflict, r, RegisterResponse{Status: "error", Error: err.Error()})
		return
	}

	// How this client was launched, onto the leases it just created (#2150). Set here and at
	// the edge's own Register below, because a client reaching an edge never executes this
	// function -- the same duplication that made #2130 land on central and nowhere else.
	s.registry.SetLaunchContextForSession(sessionToken, req.LaunchFlags, req.LaunchOverrides)

	// A throttled user must not be able to shed the throttle by reconnecting.
	s.applyQuotaToNewLeases(user.ID)

	// Stamp the access-control rules onto the leases just created, so the proxy can read them
	// without a query per request (#1329).
	applyAccessControlsToLeases(s.registry, req.SubdomainPrefix, activeDomains, accessByDomain)

	// Trigger vanity domain hook for custom domains. Deliberately no enabled/path gate here --
	// runVanityDomainHook resolves that itself via getVanityDomainHookConfig() (DB setting
	// takes priority over the static config, see its docstring) and no-ops cleanly if
	// disabled. Gating here on s.cfg.VanityDomainHook directly (the pre-DB-override static
	// value only) meant this never fired when the hook was enabled via the dashboard rather
	// than server-config.yaml -- the "remove" trigger elsewhere in this file never had this
	// gate and was always correct; this "add" trigger is now consistent with it.
	leases := s.registry.GetSessionLeases(sessionToken)
	centralTarget := s.dnsTargetForCentral()
	for _, lease := range leases {
		if s.isCustomDomain(lease.FullHost) {
			s.goTracked(func() { s.runVanityDomainHook("add", lease.FullHost, lease.UserID) })
			continue
		}
		// Published rather than merely left to the wildcard, because this is also the
		// landing side of a planned move: writing the record now replaces the edge's
		// immediately, instead of waiting on that edge's withdrawal to arrive (#1247).
		s.publishTunnelDNS(lease.FullHost, centralTarget)
		centralURL := s.cfg.CentralURL // the only answer when no domain is configured
		if len(s.cfg.Domains) > 0 {
			centralURL = s.advertisedCentralURL()
		}
		s.BroadcastRouteUpdate("add", lease.FullHost, centralURL, "control")
	}

	var warning string
	if req.ClientVersion != "" && req.ClientVersion != config.Version {
		warning = fmt.Sprintf("Version mismatch! Server is running %s but client is %s. Please consider upgrading using 'lfr-tunnel -upgrade'", config.Version, req.ClientVersion)
	}

	s.goTracked(s.BroadcastTelemetry)

	var langPref string
	var themePref string
	if userRec != nil {
		langPref = userRec.LanguagePreference
		themePref = userRec.ThemePreference
	}

	// Per-session client provenance (#2001). Everything in the suffix is already in hand at
	// this point and was previously discarded; see session_context_audit.go for why the user
	// record's last_client_version cannot answer the question this one does.
	auditDetails := fmt.Sprintf("Started tunnel for subdomain %s (domains: %v, remotes: %v) %s",
		req.SubdomainPrefix, activeDomains, remotes,
		sessionContextDetail(req.ClientVersion, req.ClientOS, s.registry.localNodeID(), req.RegionSource)+
			launchContextDetail(req.LaunchFlags, req.LaunchOverrides))
	s.writeAudit(user.Email, "tunnel.start", "subdomain", req.SubdomainPrefix, auditDetails, r)

	// Attached even when nothing is outstanding: the client uses the absence of a phase to
	// stay quiet, and sending the block unconditionally means a user who accepted between
	// two tunnel starts stops being warned without needing a special "cleared" signal.
	consentForResp := consent
	minVersionForResp := minVersion

	// What this reservation's access control actually is, so the client can show it rather
	// than describing its own config file and a hardcoded "or" (#2130). The passcode is
	// reduced to PasscodeMask on the way out -- the stored value is a bcrypt hash and nothing
	// outside this process needs it.
	var acMode, acWhitelist, acPasscode string
	if len(activeDomains) > 0 {
		if stored, ok := s.reservationAccessControls(req.SubdomainPrefix, activeDomains[0]); ok {
			acPasscode = MaskPasscode(stored.Passcode)
			acWhitelist = stored.WhitelistIPs
			acMode = stored.AccessMode
		}
	}

	s.respondRegisterResponse(w, http.StatusOK, r, RegisterResponse{
		Status:                 "success",
		SessionToken:           sessionToken,
		SubdomainPrefix:        req.SubdomainPrefix,
		Remotes:                remotes,
		Domains:                activeDomains,
		Warning:                warning,
		LanguagePreference:     langPref,
		ThemePreference:        themePref,
		ServerVersion:          config.Version,
		PolicyConsent:          &consentForResp,
		MinVersion:             &minVersionForResp,
		AccessMode:             acMode,
		WhitelistIPs:           acWhitelist,
		Passcode:               acPasscode,
		TokenExpiresAt:         tokenExpiresAt(pat),
		TokenExpiryWarningDays: s.tokenExpiryWarningDays(),
	})
}

// respondRegisterResponse sends a RegisterResponse with automated PortalURL enrichment.
func (s *Server) respondRegisterResponse(w http.ResponseWriter, status int, r *http.Request, resp RegisterResponse) {
	if resp.PortalURL == "" {
		portalURL := s.cfg.PortalURL
		if portalURL == "" {
			portalURL = s.getPortalBaseURL(r) + PortalV2Base
		}
		resp.PortalURL = portalURL
	}
	resp.ServerVersion = config.Version

	// Attach this gateway's own scheduled downtime, so a client learns about it at
	// registration rather than when the tunnel drops (#1275). Enriched here rather than at
	// each call site because both success paths -- registering directly against this
	// gateway, and registering via the edge proxy -- come through here.
	//
	// s.OwnSchedule() is what central told this node about itself (#1276). Central's own
	// copy is always empty, which is correct: it is deliberately never scheduled, so
	// nothing is disclosed for a client registering against it.
	if resp.Status == "success" {
		if sched := s.OwnSchedule(); sched.Enabled {
			if secs, ok := secondsUntilScheduledStop(time.Now(), sched.StopTime, sched.Timezone); ok && secs > 0 {
				resp.NodeStopsInSeconds = secs
				resp.NodeStopTime = sched.StopTime
				resp.NodeTimezone = sched.Timezone
			}
		}
	}

	respondJSON(w, status, resp)
}

// handleDeregister lets a client proactively tell the gateway it's disconnecting, so its
// lease (and any vanity domain hook "remove" cleanup, via Registry.OnLeaseCleanup) happens
// immediately rather than waiting for the next periodic orphan-lease sweep (up to 10s, see
// StartCleanupRoutine) -- that gap otherwise means a client that stops and immediately
// restarts (e.g. Ctrl+C then re-running the same command) can hit a spurious "domain
// already taken" 409 for its own not-yet-cleaned-up previous session. Idempotent: CleanLease
// itself no-ops if the session is already gone, so it's safe to call even if the periodic
// sweep beat this request to it, or if called twice.
func (s *Server) handleDeregister(w http.ResponseWriter, r *http.Request) {
	var req struct {
		SessionToken string `json:"session_token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.SessionToken == "" {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	leases := s.registry.GetSessionLeases(req.SessionToken)
	if len(leases) > 0 {
		subdomain := leases[0].SubdomainPrefix
		actor := leases[0].UserID
		if s.db != nil {
			if u, err := s.db.GetUser(actor); err == nil && u != nil {
				actor = u.Email
			}
		}
		s.writeAudit(actor, "tunnel.stop", "subdomain", subdomain, "Deregistered tunnel session", r)
	}
	s.registry.CleanLease(req.SessionToken)
	w.WriteHeader(http.StatusOK)
}

// handleTunnelStatus updates the maintenance/health status of a client's tunnel.
func (s *Server) handleTunnelStatus(w http.ResponseWriter, r *http.Request) {
	var req struct {
		SessionToken string `json:"session_token"`
		Region       string `json:"region"`
		Status       string `json:"status"`
		// Ack carries the ids of diagnostic commands the client has received (#1763). The
		// ack is what proves a command arrived; writing one to a socket does not.
		Ack []string `json:"ack,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}

	if req.Region != "" && s.isRegionOffline(req.Region) {
		http.Error(w, "region offline", http.StatusServiceUnavailable)
		return
	}

	leases := s.registry.GetSessionLeases(req.SessionToken)
	for _, l := range leases {
		if l.NodeID != "" && s.isRegionOffline(l.NodeID) {
			http.Error(w, "region offline", http.StatusServiceUnavailable)
			return
		}
	}

	// A session this gateway itself reaped is definitively gone, and saying so lets the
	// client re-register within a tick instead of heartbeating against nothing forever.
	// Scoped to sessions *we* cleaned: the client reports to both its connected gateway
	// and central, and central holds no lease for any edge-hosted session, so answering
	// on "no lease" alone would fail over every edge client on every tick (issue #1146).
	if s.registry.SessionWasCleaned(req.SessionToken) {
		http.Error(w, "session no longer registered", http.StatusGone)
		return
	}

	if len(req.Ack) > 0 {
		s.recordDiagnosticsAcks(leases, req.Ack, r)
	}

	known, alertAction := s.registry.NoteHeartbeat(req.SessionToken, req.Status, time.Now())
	if known {
		// The whole decision is NoteHeartbeat's, deliberately: see tunnel_offline.go for why
		// the transition, the traffic check and the bound on it are one thing and not three
		// (#2270).
		switch alertAction {
		case offlineAlertSend:
			s.sendTunnelOfflineAlert()
		case offlineAlertHeld:
			s.logTunnelOfflineAlertHeld(req.SessionToken)
		case offlineAlertNone:
		}
		// The body distinguishes this path from the no-lease one below: the client's
		// gatewayHasNoLease treats {"status":"ok"} as "this gateway holds nothing for
		// me". Answering that here would make a successful heartbeat look like a lost
		// lease and re-register the tunnel every few seconds, so this path must never
		// carry a status field -- only a pending shutdown, when there is one.
		// One body carries both, because there is only one body. The shutdown warning keeps
		// its exact shape -- ParseNodeShutdownWarning matches on `type` -- and the commands
		// ride beside it under their own key, so a client that knows about neither, either or
		// both reads what it understands and ignores the rest. Neither may introduce a
		// top-level `status` field; see the comment above.
		body := s.pendingShutdownWarning()
		if cmds := s.diagnosticsCommandsForSession(leases, r); len(cmds) > 0 {
			if body == nil {
				body = map[string]interface{}{}
			}
			body["commands"] = cmds
		}
		// The roster fingerprint rides the same body, under its own key, for the same reason
		// the two above do: it is state the client already listens for, on the only channel a
		// NATed client can be reached on (#1937). Declarative -- it says what this gateway's
		// node set hashes to and nothing about what to do with that. Empty on a gateway with no
		// roster, which is every edge, so this adds nothing to those bodies.
		if fp := s.nodeSetFingerprint(); fp != "" {
			if body == nil {
				body = map[string]interface{}{}
			}
			body[nodeSetFingerprintField] = fp
		}
		if body != nil {
			respondJSON(w, http.StatusOK, body)
		} else {
			w.WriteHeader(http.StatusOK)
		}
	} else {
		// Central Gateway response for regional edge lease heartbeat: OK if region is online
		respondJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	}
}

// pendingShutdownWarning is the body of a successful tunnel-status heartbeat when central
// has warned this node that it is going down, or nil when it has not.
//
// Normally just an acknowledgement. When central has warned this node that it is going
// down, the pending shutdown rides along -- shaped so the client's existing
// ParseNodeShutdownWarning matches it, since that parser was written for this message and
// has never had a channel to arrive on (#1238).
//
// The heartbeat is the right carrier: it is the one gateway-to-client channel the client
// already listens to and already acts on, so nothing new has to be opened or polled.
func (s *Server) pendingShutdownWarning() map[string]interface{} {
	s.maintMutex.RLock()
	at, reason := s.pendingShutdownAt, s.pendingShutdownReason
	s.maintMutex.RUnlock()
	if at == 0 {
		return nil
	}

	remaining := at - time.Now().Unix()
	if remaining <= 0 {
		// The moment has passed; there is nothing useful left to warn about, and a
		// negative countdown would read as nonsense to whoever saw it.
		return nil
	}

	// Deliberately no "status" field -- see the caller.
	//
	// node_id names the gateway that is going down, and that is ALWAYS this one: both writers
	// of pendingShutdownAt set it about this node and no other -- handleLocalDrain, which a
	// deploy calls on the box itself, and the node_shutdown_warning frame central addresses to
	// this node down the edge control channel. So it is read from this node's own identity
	// rather than carried on the announcement: the drain path is never told an id by anybody,
	// and an id that only arrives on one of the two paths is the empty string on the other.
	//
	// The registry is where that identity is resolved once for the whole gateway (#1167
	// extracted edgeNodeIDFromToken precisely so the control channel and the lease registry
	// cannot disagree about who this node is), so this is the same value central addressed the
	// frame to and the same value the client's own lease is stamped with. "control" on the
	// control plane; the node id on an edge.
	//
	// Without it LFT_NODE_ID reaches every warning_received hook empty (#2187), which is
	// documented behaviour the client has decoded since #1708 and the server has never sent.
	warning := map[string]interface{}{
		"type":              "node_shutdown_warning",
		"node_id":           s.registry.localNodeID(),
		"action":            "shutdown_warning",
		"seconds_remaining": int(remaining),
		"shutdown_at":       at,
	}
	if reason != "" {
		warning["reason"] = reason
	}
	return warning
}

// handleDomains responds with the supported root domains.
func (s *Server) handleDomains(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	// The issuable domains, not every domain served: this list is what a caller picks a
	// domain to reserve or register on, and offering one no tunnel can be issued on just
	// produces a reservation nothing will ever match (#1285).
	issuable := s.tunnelDomains()
	domains := make([]string, len(issuable))
	copy(domains, issuable)
	if len(domains) == 0 {
		domains = append(domains, "localhost")
	}
	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(domains); err != nil {
		slog.Info(fmt.Sprintf("[Server] Failed to encode domains response: %v", err))
	}
}

// handleCheckSubdomain verifies if a subdomain prefix is available and generates suggestions if not.
func (s *Server) handleCheckSubdomain(w http.ResponseWriter, r *http.Request) {
	// A node with no control-plane data cannot check a token, fleet-wide leases or reservations,
	// and must say so rather than answer 401 about a credential it never examined (#2123). The
	// route is dispatched before ServeHTTP's own misdirect guard, so it is checked here (#2562).
	if s.holdsNoControlPlaneData() {
		s.respondMisdirected(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")

	// Validate auth token
	token := r.URL.Query().Get("token")
	if token == "" {
		token = r.URL.Query().Get("auth_token")
	}
	if token == "" {
		token = r.Header.Get("X-Auth-Token")
	}
	if token == "" {
		if authHeader := r.Header.Get("Authorization"); strings.HasPrefix(strings.ToLower(authHeader), "bearer ") {
			token = authHeader[7:]
		}
	}

	user, ok := s.isValidToken(token)
	if !ok || user == nil {
		w.WriteHeader(http.StatusUnauthorized)
		if err := json.NewEncoder(w).Encode(map[string]string{"error": "unauthorized"}); err != nil {
			slog.Info(fmt.Sprintf("[Server] Failed to encode unauthorized response: %v", err))
		}
		return
	}

	subdomain := r.URL.Query().Get("subdomain")
	if subdomain == "" {
		w.WriteHeader(http.StatusBadRequest)
		if err := json.NewEncoder(w).Encode(map[string]string{"error": "missing subdomain parameter"}); err != nil {
			slog.Info(fmt.Sprintf("[Server] Failed to encode missing subdomain response: %v", err))
		}
		return
	}

	var userRec *db.User
	if s.db != nil {
		userRec, _ = s.db.GetUser(user.ID) //nolint:errcheck
	}

	// Determine active domains to check dynamically based on request Host, unless the caller
	// named one (#2562). A named domain must be one this gateway issues tunnels on: answering
	// for any other would be a guess about a name nothing here can hand out.
	activeDomains := s.getActiveDomainsForRequest(r, userRec)
	if requested := r.URL.Query().Get("domain"); requested != "" {
		served, ok := s.servedTunnelDomain(requested)
		if !ok {
			w.WriteHeader(http.StatusBadRequest)
			if err := json.NewEncoder(w).Encode(map[string]string{"error": "this gateway does not issue tunnels on domain " + strings.TrimSpace(requested)}); err != nil {
				slog.Info(fmt.Sprintf("[Server] Failed to encode unknown domain response: %v", err))
			}
			return
		}
		activeDomains = []string{served}
	}

	var available bool
	var reason string
	var pickedDomain string

	for _, d := range activeDomains {
		avail, rsn, err := s.subdomainAvailability(subdomain, d, user.ID)
		if err != nil {
			// Unknown is not absent: a name whose reservations could not be read is not free.
			slog.Error(fmt.Sprintf("[Server] Subdomain check could not read reservations: %v", err))
			w.WriteHeader(http.StatusServiceUnavailable)
			if encErr := json.NewEncoder(w).Encode(map[string]string{"error": errReservationsUnreadable.Error()}); encErr != nil {
				slog.Info(fmt.Sprintf("[Server] Failed to encode reservations-unreadable response: %v", encErr))
			}
			return
		}
		if avail {
			available = true
			pickedDomain = d
			break
		}
		reason = rsn
	}

	if available {
		activeDomains = []string{pickedDomain}
	}
	resp := CheckSubdomainResponse{
		Available: available,
		Subdomain: subdomain,
		Reason:    reason,
	}
	// Echoed only when the answer is about exactly one domain, so a caller can tell an answer
	// for the domain it asked about from an older gateway's answer for whichever one it chose.
	if len(activeDomains) == 1 {
		resp.Domain = activeDomains[0]
		if available {
			standing, err := s.askerReservation(subdomain, activeDomains[0], user, userRec)
			if err != nil {
				// Unknown is not absent: leave the field out rather than guess.
				slog.Error(fmt.Sprintf("[Server] Subdomain check could not decide the asker's reservation: %v", err))
			} else {
				resp.Reservation = standing
			}
		}
	}

	if !available {
		resp.Suggestions = s.availableSuggestions(s.registry.GenerateSuggestions(subdomain, activeDomains), activeDomains, user.ID)
	}

	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		slog.Info(fmt.Sprintf("[Server] Failed to encode check subdomain response: %v", err))
	}
}

// Start kicks off the background processes and listens for gateway traffic.
func (s *Server) Start() error {
	// Start telemetry WebSocket tick loop
	s.StartTelemetryTicker()

	go s.monitorEdgeHealth()

	// Periodic task: Prune and check expiring reservations every hour. Tracked, because a tick
	// that lands on Stop is a run of database writes Stop would otherwise close the handle
	// underneath (#1833); it returns on s.ctx.Done, which Stop cancels before it waits.
	s.goTracked(func() {
		ticker := time.NewTicker(s.cfg.PruneInterval)
		defer ticker.Stop()
		// Once at startup, before the first tick. A gateway that was just restarted by the
		// watchdog is exactly the case this exists for, and PruneInterval is an hour -- an
		// hour is too long to sit on "this box went down and came back" (#1875).
		if s.db != nil {
			s.forwardWatchdogEvents()
		}
		for {
			select {
			case <-s.ctx.Done():
				return
			case <-ticker.C:
				if s.db != nil {
					// On this timer rather than its own: an nginx-only restart never
					// restarts the daemon, so forwarding at startup alone would leave it
					// unreported until something unrelated bounced the gateway (#1875).
					s.forwardWatchdogEvents()
					// The retention period PRIVACY.md states is only true because this
					// runs (#1894).
					s.pruneDiagnosticsBundles()
					_ = s.db.PruneExpiredMagicLinks()                          //nolint:errcheck
					_ = s.db.PruneExpiredOrRevokedPATs(s.cfg.PATRetentionDays) //nolint:errcheck
					// Expired sessions are read as absent, so this is housekeeping rather
					// than a correctness requirement -- on the existing timer instead of a
					// new one (#1304).
					_, _ = s.db.PrunePortalSessions() //nolint:errcheck
					// Expired bans stop blocking the moment they lapse; this only clears the
					// rows once their history is no longer needed for escalation (#1353).
					_, _ = s.db.PruneBlacklist(s.cfg.AutoBan.HistoryRetention) //nolint:errcheck
					// Writes the running per-country cardinalities and rolls the ISO week
					// over when the clock passes it. On this timer rather than a new one,
					// for the same reason as the portal sessions above (#1152) -- and
					// because without it a quiet server would never notice the boundary,
					// there being no registrations to notice it on.
					//
					// Through the accessor because the aggregator is swappable on SIGHUP
					// (#1998): a bare read here races a reload, and the race detector job
					// would be the one to find it.
					s.withGeoAggregator(func(a *geo.Aggregator) {
						if err := a.Flush(); err != nil {
							slog.Warn("[Geo] Periodic location stats flush failed", "error", err)
						}
					})
					s.checkExpiringReservations()
					// The same for Personal Access Tokens, which used to expire with no notice
					// at all (#2344).
					s.checkExpiringTokens()
					// Warns users entering the policy-consent warning window, and (only
					// when configured to) drops the tunnels of those past their deadline
					// (#1707). On this timer for the same reason as the geo flush above: a
					// quiet gateway would otherwise never notice the boundary. Passed no
					// request because there is none -- getPortalBaseURL falls back to the
					// configured portal_url.
					s.runPolicyConsentSweep(nil)
					// Emails users whose client's min_client_version warning window has
					// opened (#2522), once per floor.
					s.warnUsersEnteringMinVersionWindow()
				}
			}
		}
	})

	// 1. Start Chisel Server on localhost:8081
	go func() {
		slog.Info("[Server] Starting internal Chisel tunnel engine on 127.0.0.1:8081...")
		if err := s.chiselServer.StartContext(s.ctx, "127.0.0.1", "8081"); err != nil {
			log.Fatalf("[Server] Internal Chisel server crashed: %v", err)
		}
	}()

	// 2. Start registry cleanup routine
	s.registry.StartCleanupRoutine(10 * time.Second)

	// 3. Start HTTPS / HTTP Gateway listener
	if s.cfg.SSLCertFile != "" && s.cfg.SSLKeyFile != "" {
		// Serving TLS directly means nothing sits in front to overwrite the forwarding headers,
		// so anything reaching a trusted peer address can name its own client address. That is
		// only safe while the trusted set stays at loopback, where a request cannot originate
		// from off-box. Warn rather than refuse: it is a legitimate configuration, and the
		// operator may have a proxy this code cannot see (#1325).
		if s.trustsNonLoopbackProxies() {
			slog.Warn("[Server] TLS is served directly and trusted_proxies includes non-loopback ranges. " +
				"Forwarding headers from those ranges are believed with nothing in front to sanitise them, " +
				"which lets a caller inside them choose its own client address -- and that address drives " +
				"the per-tunnel IP whitelist, the rate limiter and the audit log.")
		}

		// HTTP redirect server
		go func() {
			slog.Info(fmt.Sprintf("[Server] Loaded config: Bind=%s, HTTPBind=%s, Domains=%v, DB=%s",
				s.cfg.BindAddr, s.cfg.HTTPBindAddr, s.cfg.Domains, s.cfg.DBPath))
			redirectSrv := &http.Server{
				Addr:              s.cfg.HTTPBindAddr,
				ReadHeaderTimeout: readHeaderTimeout,
				Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					target := "https://" + r.Host + r.URL.Path
					if r.URL.RawQuery != "" {
						target += "?" + r.URL.RawQuery
					}
					http.Redirect(w, r, target, http.StatusMovedPermanently)
				}),
			}
			s.setRedirectServer(redirectSrv)
			if err := redirectSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				log.Fatalf("[Server] HTTP redirect server failed: %v", err)
			}
		}()

		slog.Info(fmt.Sprintf("[Server] Starting HTTPS gateway on %s (TLS offloaded)...", s.cfg.BindAddr))
		srv := &http.Server{
			Addr:              s.cfg.BindAddr,
			Handler:           s,
			ReadHeaderTimeout: readHeaderTimeout,
		}
		s.setHTTPServer(srv)
		return srv.ListenAndServeTLS(s.cfg.SSLCertFile, s.cfg.SSLKeyFile)
	}

	// HTTP-only mode
	slog.Info(fmt.Sprintf("[Server] Starting HTTP gateway on %s (TLS disabled)...", s.cfg.HTTPBindAddr))
	srv := &http.Server{
		Addr:              s.cfg.HTTPBindAddr,
		Handler:           s,
		ReadHeaderTimeout: readHeaderTimeout,
	}
	s.setHTTPServer(srv)
	return srv.ListenAndServe()
}

// readHeaderTimeout bounds how long a client may take to send its request headers (#1372).
//
// Only this timeout is set, deliberately. ReadTimeout and WriteTimeout would apply to the whole
// request and response, and this process proxies tunnel traffic and upgrades connections to
// WebSockets -- a blanket write timeout would sever a working tunnel mid-transfer. Header
// reading, by contrast, is bounded work no legitimate client needs long for, and leaving it
// unbounded is the Slowloris exposure: each half-sent header set holds a goroutine open
// indefinitely. nginx fronts 443 but does not protect these listeners when they are bound
// directly, which is the case in TLS-offloaded and HTTP-only modes.
const readHeaderTimeout = 10 * time.Second

// setHTTPServer publishes the gateway listener for Stop to shut down.
func (s *Server) setHTTPServer(srv *http.Server) {
	s.httpServerMu.Lock()
	defer s.httpServerMu.Unlock()
	s.httpServer = srv
}

// setRedirectServer publishes the HTTP-to-HTTPS redirect listener for Stop.
func (s *Server) setRedirectServer(srv *http.Server) {
	s.httpServerMu.Lock()
	defer s.httpServerMu.Unlock()
	s.redirectSrv = srv
}

// httpServers returns the listeners to shut down. Either may be nil when Stop races a
// Start that has not reached its assignment yet, or when the server was never started.
func (s *Server) httpServers() (gateway, redirect *http.Server) {
	s.httpServerMu.RLock()
	defer s.httpServerMu.RUnlock()
	return s.httpServer, s.redirectSrv
}

// RegisterRequestPayload represents the payload to request developer registration.
type RegisterRequestPayload struct {
	Email         string `json:"email"`
	FirstName     string `json:"first_name"`
	LastName      string `json:"last_name"`
	PreferredName string `json:"preferred_name"`
}

func generateSecureToken() (string, error) {
	bytes := make([]byte, 16)
	if _, err := rand.Read(bytes); err != nil {
		return "", err
	}
	return hex.EncodeToString(bytes), nil
}

// handleRegisterRequest creates a pending user registration request.
func (s *Server) handleRegisterRequest(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	if s.cfg.DisableEmailLogin {
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "Registration via email is disabled. Please use SSO."}) //nolint:errcheck
		return
	}

	if s.cfg.DisableNewRegistrations {
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "New registrations are currently closed."}) //nolint:errcheck
		return
	}

	if s.db == nil {
		w.WriteHeader(http.StatusNotImplemented)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "database storage not enabled"}) //nolint:errcheck
		return
	}

	var req RegisterRequestPayload
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid JSON payload"}) //nolint:errcheck
		return
	}

	req.Email = config.NormalizeEmail(req.Email)
	if req.Email == "" || !strings.Contains(req.Email, "@") {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid email address"}) //nolint:errcheck
		return
	}

	if len(s.cfg.AllowedEmailDomains) > 0 {
		parts := strings.Split(req.Email, "@")
		if len(parts) == 2 {
			domain := parts[1]
			allowed := false
			for _, d := range s.cfg.AllowedEmailDomains {
				if domain == d {
					allowed = true
					break
				}
			}
			if !allowed {
				if s.db != nil {
					s.writeAudit(req.Email, "auth.registration_blocked", "ip", s.clientIP(r), "Registration blocked by email domain whitelist", r)
				}
				w.WriteHeader(http.StatusForbidden)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "email domain not allowed by server configuration"}) //nolint:errcheck
				return
			}
		}
	}

	// Check if user already exists
	if existingUser, err := s.db.GetUserByEmail(req.Email); err == nil { // any case (#2466): GetUser matched the id exactly, so a mixed-case row was missed and duplicated
		// Log the attempt to the audit log to keep visibility for admins.
		//
		// A rejected row gets its own action and detail. This is the cost of blocking rather than
		// deleting on rejection (#1830): re-registration is refused, and refused the same silent
		// way an existing account is, so the only place the attempt can surface is here. An
		// administrator filtering the audit log on this action sees a colleague trying again --
		// which is the signal to reverse the decision if it was wrong, and to ignore it if it
		// was not.
		action := "auth.registration_attempt_existing"
		details := "Attempted to register but account already exists"
		if existingUser.Status == statusRejected {
			action = "auth.registration_attempt_rejected"
			details = "Attempted to register again after an administrator rejected this registration"
		}
		s.writeAudit(req.Email, action, "user", existingUser.Email, details, r)

		// Mimic a successful registration to prevent email enumeration
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]string{ //nolint:errcheck
			"status":  "success",
			"message": "registration request submitted. Please check your email to verify your account.",
		})
		return
	}

	approvalToken, err := generateSecureToken()
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "failed to generate approval token"}) //nolint:errcheck
		return
	}

	verificationToken, err := generateSecureToken()
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "failed to generate verification token"}) //nolint:errcheck
		return
	}

	user := &db.User{
		ID:                req.Email,
		Email:             req.Email,
		FirstName:         req.FirstName,
		LastName:          req.LastName,
		PreferredName:     req.PreferredName,
		Role:              "user",
		Status:            db.UserStatusUnverified,
		ApprovalToken:     approvalToken,
		VerificationToken: verificationToken,
		AuthMethod:        "registration",
	}

	if err := s.db.CreateUser(user); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "failed to save registration request"}) //nolint:errcheck
		return
	}

	s.writeAudit(user.Email, "user.registered", "user", user.Email, "", r)

	// Send verification email to the user
	if s.notifications != nil && s.notifications.Sender() != nil {
		scheme := "https"
		if r.TLS == nil && r.Header.Get("X-Forwarded-Proto") != "https" {
			scheme = "http"
		}
		verifyURL := fmt.Sprintf("%s://%s/setup?token=%s", scheme, r.Host, verificationToken)
		subject := "[Liferay Tunnel] Complete Your Registration"

		greetingName := "there"

		clientIP := s.clientIP(r)
		reportLink := fmt.Sprintf("%s://%s/api/auth/report-registration?token=%s", scheme, r.Host, verificationToken)

		body := fmt.Sprintf(`Hi %s,

Thank you for starting your registration! Because your email domain is pre-approved by your organization, you are just one step away from accessing your account.

Click the link below to verify your email and complete your profile setup:

This link will expire in 24 hours and can only be used once. If the link doesn't work, copy and paste this URL into your browser: %s

Once you finish filling in your details, an administrator will review and approve your account.

🛡️ Didn’t request this email?
This registration request originated from the IP address: %s.

If you did not attempt to register an account with us, please let our security team know by clicking below:

👉 %s

Note: Clicking this report link will instantly deactivate this registration token, preventing anyone from completing the sign-up process with your email address.

Best regards,

Liferay Tunnel Team`, html.EscapeString(greetingName), verifyURL, clientIP, reportLink)

		plainBody := fmt.Sprintf("Hi %s,\n\nPlease complete your registration by visiting: %s\n\nIf you did not request this, you can report it at: %s", greetingName, verifyURL, reportLink)
		s.sendNotificationAsync(notifyRegistrationVerification, user.Email, subject, body, plainBody)
	}

	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "success", "message": "registration request submitted. Please check your email to verify your account."}) //nolint:errcheck
}

// handleSetupPage serves the setup page to complete registration
func (s *Server) handleSetupPage(w http.ResponseWriter, r *http.Request) {
	data, err := staticFS.ReadFile("static/setup.html")
	if err != nil {
		slog.Info(fmt.Sprintf("[Server] Failed to read setup.html from embedded FS: %v", err))
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	// This page is the one of the three in #2302 the SERVER can answer for: it is served
	// per-request and its own script defers to the server's negotiation via /api/i18n, so
	// rewriting the root tag here makes the document agree with the bundle it is about to
	// fetch -- and with no pre-script window at all, unlike the client-side fix the other two
	// need. Same helper the portal shells use (#2271).
	lang := s.ResolveLocale(r)
	html := withDocumentLocale(string(data), lang, GetDirection(lang))

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// Accept-Language is now part of what varies the response body, and was not before.
	w.Header().Set("Vary", "Accept-Language")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write([]byte(html)); err != nil {
		log.Printf("[Warning] Failed to write response: %v", err)
	}
}

// handleCompleteSetup processes the profile completion form.
func (s *Server) handleCompleteSetup(w http.ResponseWriter, r *http.Request) {
	if s.db == nil {
		http.Error(w, `{"error":"Database storage not enabled"}`, http.StatusNotImplemented)
		return
	}

	var req struct {
		Token         string `json:"token"`
		FirstName     string `json:"first_name"`
		LastName      string `json:"last_name"`
		PreferredName string `json:"preferred_name"`
		PolicyConsent bool   `json:"policy_consent"`
		// DiagnosticsConsent is a SEPARATE, optional opt-in (#1696), not part of
		// PolicyConsent above. Bundling the two would make this one meaningless: policy
		// acceptance is a condition of using the service, so a combined checkbox cannot
		// be refused without refusing the service, and a consent that cannot be refused
		// is not consent. Absent (the JSON zero value) means not granted, which is what
		// an unticked box sends and what an older client that does not know the field
		// sends.
		DiagnosticsConsent bool `json:"diagnostics_consent"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"Invalid payload"}`, http.StatusBadRequest)
		return
	}

	if s.cfg.EnforcePolicyConsent && !req.PolicyConsent {
		http.Error(w, `{"error":"You must acknowledge and agree to the Privacy Policy and Cookie Disclosures to complete your setup."}`, http.StatusBadRequest)
		return
	}

	user, err := s.db.GetUserByVerificationToken(req.Token)
	if err != nil || user.Status != db.UserStatusUnverified {
		http.Error(w, `{"error":"Invalid or expired token"}`, http.StatusBadRequest)
		return
	}
	if time.Now().UTC().After(user.CreatedAt.Add(s.cfg.VerificationLinkExpiry)) {
		http.Error(w, `{"error":"Verification link has expired. Please register again."}`, http.StatusBadRequest)
		return
	}

	user.FirstName = req.FirstName
	user.LastName = req.LastName
	user.PreferredName = req.PreferredName
	if user.PreferredName == "" {
		user.PreferredName = req.FirstName
	}

	if req.PolicyConsent {
		now := time.Now().UTC()
		user.PolicyConsentAt = &now
	}

	// Only ever stamped when the box was actually ticked. There is no branch that turns
	// this on by default, and none that infers it from PolicyConsent (#1696).
	if req.DiagnosticsConsent {
		now := time.Now().UTC()
		user.DiagnosticsConsentAt = &now
	}

	// Registration must be approved by admin
	user.Status = db.UserStatusPending
	user.VerificationToken = ""
	// Keep user.ApprovalToken so the admin can approve!

	if err := s.db.UpdateUser(user); err != nil {
		http.Error(w, `{"error":"Failed to update user"}`, http.StatusInternalServerError)
		return
	}

	s.writeAudit(user.Email, "user.verified", "user", user.Email, "User completed setup and is pending approval", r)
	if req.DiagnosticsConsent {
		s.auditDiagnostics(user.Email, diagnosticsAuditGranted, "user", user.ID,
			"Granted consent for administrators to collect this client's diagnostic logs, at registration", r)
	}
	body, err := s.renderNotificationTemplate("en", "admin_registration_request.txt", map[string]interface{}{
		"FirstName": user.FirstName,
		"LastName":  user.LastName,
		"Email":     user.Email,
	})
	_ = err //nolint:errcheck
	s.sendAdminAlert("alert_notify_registration", "LFR Tunnel Alert: New User Registration", body)

	// Send approval email to admin.
	//
	// Transactional: this mail carries the only approve link there is, so suppressing it
	// does not spare the admin noise -- it strands the applicant with no route to
	// approval and no indication anything is wrong. An admin who unsubscribed (including
	// via the one-click footer, which sets NotificationPrefs to "disabled") silently
	// broke registration for every subsequent user. The sibling path in handleVerifyEmail
	// always sent it; this one did not (issue #1135). The routine "new registration"
	// alert above stays a notification and still honours the preference.
	if s.notifications != nil && s.notifications.Sender() != nil && s.cfg.AdminNotificationEmail != "" {
		adminLang := "en"
		var adminUser *db.User
		if s.db != nil {
			if u, err := s.db.GetUserByEmail(s.cfg.AdminNotificationEmail); err == nil && u != nil {
				adminUser = u
				adminLang = u.LanguagePreference
			}
		}

		if shouldSendTo(adminUser, emailTransactional) {
			subject := s.GetTranslation(adminLang, "registration_pending_subject")
			scheme := "http"
			if s.cfg.SSLCertFile != "" {
				scheme = "https"
			}
			approveURL := fmt.Sprintf("%s://%s/api/admin/approve?email=%s&token=%s", scheme, r.Host, url.QueryEscape(user.Email), user.ApprovalToken)
			// The decline half of the decision, carried by the same mail as the approve link.
			// Without it there is no rejection flow an admin can actually reach: the endpoint
			// authenticates on the approval token alone and nothing else ever shows it (#1830).
			rejectURL := rejectionURL(scheme, r.Host, user.Email, user.ApprovalToken)

			body, err := s.renderEmailTemplate("en", "admin_registration_request.html", map[string]interface{}{
				"FirstName":  user.FirstName,
				"LastName":   user.LastName,
				"Email":      user.Email,
				"ApproveURL": approveURL,
				"RejectURL":  rejectURL,
				"Status":     "Email Verified & Setup Complete",
			})
			if err != nil {
				slog.Info(fmt.Sprintf("[Server] Failed to render admin_registration_request template: %v", err))
				body = fmt.Sprintf("<p>New registration request (Email Verified & Setup Complete):</p><ul><li>Name: %s %s</li><li>Email: %s</li></ul><p><a href=\"%s\">Click here to approve this request</a></p><p><a href=\"%s\">Or reject it</a></p>", user.FirstName, user.LastName, user.Email, approveURL, rejectURL)
			}

			plainBody := fmt.Sprintf("New user registered: %s. Approve here: %s\nReject here: %s", user.Email, approveURL, rejectURL)

			// This is the mail that tells the owner there is somebody to approve. Its error used
			// to be discarded outright -- `go func() { _ = ...Send(...) }()` -- so if it never
			// arrived, nothing anywhere recorded that: not a log line, not an audit row. The
			// registration then sat at "pending" indefinitely while the developer waited for an
			// approval nobody knew to give. That is the likeliest reason five production
			// registrations were never approved through this path (#1824).
			//
			// Still asynchronous: an SMTP timeout must not block the registration response. What
			// changes is that the outcome is now recorded either way.
			s.sendNotificationAsync(notifyAdminRegistrationNotice, s.cfg.AdminNotificationEmail, subject, body, plainBody)
		}
	}

	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"}) //nolint:errcheck
}

// handleVerifyEmail processes the email verification link clicked by the user.
func (s *Server) handleVerifyEmail(w http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get("token")
	if token == "" {
		http.Error(w, "missing token", http.StatusBadRequest)
		return
	}

	if s.db == nil {
		http.Error(w, "database storage not enabled", http.StatusNotImplemented)
		return
	}

	user, err := s.db.GetUserByVerificationToken(token)
	if err != nil || user.Status != db.UserStatusUnverified {
		http.Error(w, "invalid or expired token", http.StatusBadRequest)
		return
	}
	if time.Now().UTC().After(user.CreatedAt.Add(s.cfg.VerificationLinkExpiry)) {
		http.Error(w, "Verification link has expired. Please register again.", http.StatusBadRequest)
		return
	}

	user.Status = db.UserStatusPending
	user.VerificationToken = "" // Clear it
	if err := s.db.UpdateUser(user); err != nil {
		http.Error(w, "failed to update user", http.StatusInternalServerError)
		return
	}

	s.writeAudit(user.Email, "user.verified", "user", user.Email, "", r)
	body, err := s.renderNotificationTemplate("en", "admin_registration_request.txt", map[string]interface{}{
		"Email": user.Email,
	})
	_ = err //nolint:errcheck
	s.sendAdminAlert("alert_notify_registration", "LFR Tunnel Alert: New User Registration", body)

	// Also send the original admin approval email now
	if s.notifications != nil && s.notifications.Sender() != nil && s.cfg.AdminNotificationEmail != "" {
		adminLang := "en"
		if s.db != nil {
			if adminUser, err := s.db.GetUserByEmail(s.cfg.AdminNotificationEmail); err == nil && adminUser != nil {
				adminLang = adminUser.LanguagePreference
			}
		}
		subject := s.GetTranslation(adminLang, "registration_pending_subject")
		scheme := "http"
		if s.cfg.SSLCertFile != "" {
			scheme = "https"
		}
		host := r.Host
		approveURL := fmt.Sprintf("%s://%s/api/admin/approve?email=%s&token=%s", scheme, host, url.QueryEscape(user.Email), user.ApprovalToken)
		rejectURL := rejectionURL(scheme, host, user.Email, user.ApprovalToken)
		body, err := s.renderEmailTemplate("en", "admin_registration_request.html", map[string]interface{}{
			"FirstName":  user.FirstName,
			"LastName":   user.LastName,
			"Email":      user.Email,
			"ApproveURL": approveURL,
			"RejectURL":  rejectURL,
			"Status":     "Email Verified",
		})
		if err != nil {
			slog.Info(fmt.Sprintf("[Server] Failed to render admin_registration_request template: %v", err))
			body = fmt.Sprintf("<p>New registration request (Email Verified):</p><ul><li>Name: %s %s</li><li>Email: %s</li></ul><p><a href=\"%s\">Click here to approve this request</a></p><p><a href=\"%s\">Or reject it</a></p>", user.FirstName, user.LastName, user.Email, approveURL, rejectURL)
		}

		plainBody := fmt.Sprintf("A new user (%s) requires approval. Approve here: %s\nReject here: %s", user.Email, approveURL, rejectURL)
		s.sendNotificationAsync(notifyAdminRegistrationNotice, s.cfg.AdminNotificationEmail, subject, body, plainBody)
	}

	w.Header().Set("Content-Type", "text/html")
	htmlBytes, err := staticFS.ReadFile("static/email_verified.html")
	if err != nil {
		if _, err := w.Write([]byte(`<html><head><title>Email Verified</title><style>body{font-family:sans-serif;text-align:center;padding:50px;color:#333;background:#f8fafc;}h1{color:#10b981;}</style></head><body><h1>Email Verified! ✅</h1><p>Your email has been verified successfully. An administrator has been notified to review and approve your account.</p></body></html>`)); err != nil {
			log.Printf("[Warning] Failed to write response: %v", err)
		}
		return
	}
	if _, err := w.Write(htmlBytes); err != nil {
		log.Printf("[Warning] Failed to write response: %v", err)
	}
}

// renderApprovalConfirmation shows what a click would do and asks for a deliberate
// submission. The token stays in a hidden field rather than the form action, so it is not
// re-sent in a URL the browser will keep in history or leak in a Referer.
//
// Everything is escaped: the name and email come from an unverified registration.
func (s *Server) renderApprovalConfirmation(w http.ResponseWriter, user *db.User, email, token string) {
	name := strings.TrimSpace(user.FirstName + " " + user.LastName)
	if name == "" {
		name = email
	}

	page := fmt.Sprintf(`<!doctype html>
<html lang="en"><head><meta charset="utf-8">
<meta name="robots" content="noindex,nofollow">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>Approve registration</title>
<style>
body{font-family:system-ui,-apple-system,"Segoe UI",sans-serif;background:#f5f6f8;margin:0;padding:2rem;color:#1f2933}
.card{max-width:32rem;margin:3rem auto;background:#fff;border-radius:8px;padding:2rem;box-shadow:0 1px 3px rgba(0,0,0,.12)}
h1{font-size:1.25rem;margin:0 0 1rem}
dl{margin:0 0 1.5rem}dt{font-size:.75rem;text-transform:uppercase;color:#616e7c;margin-top:.75rem}
dd{margin:.15rem 0 0;font-weight:600}
button{background:#0b5fff;color:#fff;border:0;border-radius:6px;padding:.65rem 1.25rem;font-size:1rem;cursor:pointer}
p.note{color:#616e7c;font-size:.8rem;margin-top:1.25rem}
</style></head>
<body><div class="card">
<h1>Approve this registration?</h1>
<dl>
<dt>Name</dt><dd>%s</dd>
<dt>Email</dt><dd>%s</dd>
</dl>
<form method="POST" action="/api/admin/approve">
<input type="hidden" name="email" value="%s">
<input type="hidden" name="token" value="%s">
<button type="submit">Approve</button>
</form>
<p class="note">Approving grants this person access and issues them a personal access token. Close this page to do nothing.</p>
</div></body></html>`,
		html.EscapeString(name),
		html.EscapeString(email),
		html.EscapeString(email),
		html.EscapeString(token),
	)

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if _, err := w.Write([]byte(page)); err != nil {
		slog.Info(fmt.Sprintf("[Server] Failed to write approval confirmation: %v", err))
	}
}

// handleApproveUser handles admin clicks on approval links.
func (s *Server) handleApproveUser(w http.ResponseWriter, r *http.Request) {
	if s.db == nil {
		http.Error(w, "Database storage not enabled", http.StatusNotImplemented)
		return
	}

	email := r.URL.Query().Get("email")
	token := r.URL.Query().Get("token")
	if r.Method == http.MethodPost {
		// The confirmation form submits these as hidden fields, keeping the token out
		// of a URL that the browser would retain in history.
		if err := r.ParseForm(); err == nil {
			if v := r.PostFormValue("email"); v != "" {
				email = v
			}
			if v := r.PostFormValue("token"); v != "" {
				token = v
			}
		}
	}

	if email == "" || token == "" {
		http.Error(w, "Missing email or token parameters", http.StatusBadRequest)
		return
	}

	user, err := s.db.GetUser(email)
	if err != nil {
		http.Error(w, "User request not found", http.StatusNotFound)
		return
	}

	if user.Status != db.UserStatusPending || user.ApprovalToken != token {
		http.Error(w, "Invalid approval link or request already processed", http.StatusGone)
		return
	}

	// Approving on GET meant anything that merely *fetched* the URL approved the user:
	// no session is required here by design, so the token in the query string is the
	// entire credential. That link is emailed to admin_notification_email, which on this
	// deployment is a Slack email-to-channel bridge -- so it lands in a chat channel where
	// link previews, crawlers and prefetchers all follow URLs, and anyone with channel
	// history can replay it. A GET must not change state (issue #1143).
	//
	// The GET now only describes what would happen; the POST performs it. That is enough
	// to defeat any automated fetch, since none of them submit forms.
	if r.Method != http.MethodPost {
		s.renderApprovalConfirmation(w, user, email, token)
		return
	}

	claimToken, err := generateSecureToken()
	if err != nil {
		http.Error(w, "Failed to generate claim token", http.StatusInternalServerError)
		return
	}

	// Generate PAT
	patBytes := make([]byte, 16)
	if _, err := rand.Read(patBytes); err != nil {
		http.Error(w, "Failed to generate personal access token", http.StatusInternalServerError)
		return
	}
	pat := "lfr_pat_" + hex.EncodeToString(patBytes)
	hashBytes := sha256.Sum256([]byte(pat))
	tokenHash := hex.EncodeToString(hashBytes[:])

	// Create PAT entry
	tokenPrefix := pat[:12]
	patModel := &db.PersonalAccessToken{
		UserID:      user.ID,
		TokenHash:   tokenHash,
		TokenPrefix: tokenPrefix,
		Name:        "Default CLI Token",
	}

	if err := s.db.CreatePAT(patModel); err != nil {
		http.Error(w, "Failed to create PAT", http.StatusInternalServerError)
		return
	}

	user.Status = db.UserStatusApproved
	user.ApprovalToken = ""
	user.ClaimToken = claimToken + ":" + pat

	if err := s.db.UpdateUser(user); err != nil {
		http.Error(w, "Failed to update user status", http.StatusInternalServerError)
		return
	}
	s.invalidateUserCache(user.Email)

	// Written before the send and regardless of it, exactly like the rejection half. This row did
	// not exist until #1830: the SSO path has audited its auto-approval since #1824 -- "pending to
	// approved is the most security-relevant transition a user can undergo and it left no trace
	// naming what did it" -- and that was equally true here, on the path most registrations
	// actually take.
	s.writeAudit(actorApprovalLink, ActionUserApproved, "user", user.Email,
		"Registration approved via the emailed admin link", r)

	// Send approval email to developer with claim link. emailErr carries the outcome to the
	// response below, so the admin is told the truth rather than a fixed string (#1824).
	var emailErr error
	if s.notifications != nil && s.notifications.Sender() != nil {
		subject := "[Liferay Tunnel] Registration Approved!"
		scheme := "http"
		if s.cfg.SSLCertFile != "" {
			scheme = "https"
		}
		host := r.Host
		claimURL := fmt.Sprintf("%s://%s/api/claim?token=%s", scheme, host, claimToken)
		body := fmt.Sprintf("<p>Your registration request has been approved!</p><p><a href=\"%s\">Click here to claim your personal access token</a></p><p>Note: this link can only be used once.</p>", claimURL)
		plainBody := fmt.Sprintf("Your registration has been approved. Claim your token here: %s", claimURL)
		// Synchronous, unlike most of them: emailErr decides what the approval page tells the
		// admin, and a page cannot report an outcome that has not happened yet. sendNotification
		// has already logged at ERROR and written the audit row by the time it returns.
		emailErr = s.sendNotification(notifyRegistrationApproved, user.Email, subject, body, plainBody)
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)

	// Tell the admin what actually happened. This page used to claim "an email has been sent"
	// unconditionally, outside the error branch -- so when a send failed, the approver was told
	// it had succeeded and the developer was left waiting for a mail nobody knew had not gone
	// (#1824). The approval itself IS done either way; only the notification is in doubt, and
	// saying so is what lets the admin pass the claim link on by hand.
	page := "<h1>Approval Successful</h1><p>The user has been approved, and an email has been " +
		"sent to them with instructions to claim their token.</p>"
	if emailErr != nil {
		page = "<h1>Approval Successful &mdash; but the email did NOT send</h1>" +
			"<p>The user <strong>has been approved</strong> and can sign in. However the " +
			"notification email failed, so <strong>they have not been told</strong>, and they " +
			"have not received their one-time claim link.</p>" +
			"<p>Contact them directly, or ask them to request a magic link from the portal " +
			"&mdash; approved users can sign in without the claim link.</p>" +
			"<p>The failure has been recorded in the audit log.</p>"
	}
	if _, err := w.Write([]byte(page)); err != nil {
		log.Printf("[Warning] Failed to write response: %v", err)
	}
}

// handleClaimToken allows developers to claim their generated PAT.
func (s *Server) handleClaimToken(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	if s.db == nil {
		w.WriteHeader(http.StatusNotImplemented)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "database storage not enabled"}) //nolint:errcheck
		return
	}

	token := r.URL.Query().Get("token")
	if token == "" {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "missing claim token"}) //nolint:errcheck
		return
	}

	// Find user by claim token prefix
	users, err := s.db.ListUsers()
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "failed to list users"}) //nolint:errcheck
		return
	}

	var targetUser *db.User
	var plaintextPat string

	for _, u := range users {
		if u.ClaimToken != "" && strings.HasPrefix(u.ClaimToken, token+":") {
			targetUser = u
			plaintextPat = strings.TrimPrefix(u.ClaimToken, token+":")
			break
		}
	}

	if targetUser == nil {
		w.WriteHeader(http.StatusGone)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid or expired claim token"}) //nolint:errcheck
		return
	}

	// Clear claim token so it can never be claimed again
	targetUser.ClaimToken = ""
	if err := s.db.UpdateUser(targetUser); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "failed to update user"}) //nolint:errcheck
		return
	}

	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]string{ //nolint:errcheck
		"status":                "success",
		"personal_access_token": plaintextPat,
	})

	if s.db != nil {
		s.writeAudit(targetUser.Email, "token.claimed", "user", targetUser.Email, "", r)
	}
}

// Stop shuts down the server.
// Stop shuts the gateway down and closes the database. Safe to call more than once.
func (s *Server) Stop() {
	s.stopOnce.Do(s.stop)
}

func (s *Server) stop() {
	// Before the context is cancelled, because cancelling it is what stops the reporter
	// that would otherwise send this (#1958). An edge has no database to spool unreported
	// bytes into, so anything still queued when the process exits is gone -- and edge-us
	// and edge-apac stop on a schedule every night, which would make that a daily loss
	// that reads as reduced usage rather than as lost measurement.
	s.flushEdgeMetrics()

	s.cancel()
	// Before anything else: no new tracked background work from here on, so bgWG's counter
	// can only fall and the Wait below cannot race an Add (see goTracked).
	s.beginStopping()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	gateway, redirect := s.httpServers()
	if gateway != nil {
		_ = gateway.Shutdown(ctx) //nolint:errcheck
	}
	if redirect != nil {
		_ = redirect.Shutdown(ctx) //nolint:errcheck
	}

	s.chiselServer.Close() //nolint:errcheck

	// Wait for the cancelled background goroutines to actually return before closing the
	// database out from under them. Bounded, because Stop must not hang on a goroutine
	// stuck in a syscall -- the timeout is the same 5s budget the shutdowns above use.
	waited := make(chan struct{})
	go func() {
		s.bgWG.Wait()
		close(waited)
	}()
	select {
	case <-waited:
	case <-ctx.Done():
		slog.Warn("[Server] Background goroutines did not stop within the shutdown timeout.")
	}

	// Before the database closes: writes the current period's cardinalities and releases
	// the MaxMind handle. The in-memory user sets are simply dropped with the process --
	// they have no persistent form to be written to (#1152).
	if err := s.closeGeo(); err != nil {
		// Shutdown continues regardless -- there is nothing to retry with the database
		// about to close -- but a final flush failing loses the current period silently.
		slog.Warn("[Geo] Final location stats flush failed during shutdown", "error", err)
	}

	if s.db != nil {
		_ = s.db.RecordGatewayCleanShutdown() //nolint:errcheck
		s.db.Close()                          //nolint:errcheck
	}
}

// topRankedDomain narrows the candidate list from getActiveDomainsForRequest to the one
// domain a registration should actually use.
//
// That function returns candidates *in preference order* -- `hashing`, `round-robin`,
// `random`, `least-connections` and `preference` all return the full list and differ only
// in how they sort it. Registration consumed the whole slice and created a lease, and for
// users with auto-reservation a reservation, on every configured domain. The ranking was
// computed and then thrown away, and a user who never asked for a domain ended up holding
// all of them (issue #1153).
//
// handleCheckSubdomain already treats the list correctly, walking it to pick one; this
// makes the registration paths agree. Registering on several domains at once, if it is
// ever wanted, should be an explicit request rather than a side effect of ranking.
func topRankedDomain(candidates []string) []string {
	if len(candidates) <= 1 {
		return candidates
	}
	return candidates[:1]
}

// validateTunnelDomains drops any tunnel_domains entry this gateway does not serve, since a
// lease issued on it would produce a host no vhost matches -- a tunnel that reports success
// and then 404s for every visitor. Dropping rather than failing to start keeps a typo from
// taking a gateway down; the log says exactly what was ignored, and an empty result falls back
// to the full domains list, which is the pre-#1285 behaviour.
func validateTunnelDomains(cfg *config.ServerConfig) {
	if len(cfg.TunnelDomains) == 0 {
		return
	}
	served := make(map[string]bool, len(cfg.Domains))
	for _, d := range cfg.Domains {
		served[strings.ToLower(strings.TrimSpace(d))] = true
	}
	kept := make([]string, 0, len(cfg.TunnelDomains))
	for _, d := range cfg.TunnelDomains {
		clean := strings.ToLower(strings.TrimSpace(d))
		if clean == "" {
			continue
		}
		if !served[clean] {
			slog.Info(fmt.Sprintf("[Server] Ignoring tunnel_domains entry %q: this gateway does not serve it (its domains are %v)", d, cfg.Domains))
			continue
		}
		kept = append(kept, clean)
	}
	cfg.TunnelDomains = kept
	if len(kept) > 0 {
		slog.Info(fmt.Sprintf("[Server] Tunnels will be issued on %v (of the %d domains served)", kept, len(cfg.Domains)))
	}
}

// tunnelDomains returns the domains a lease may be issued on, which is not necessarily every
// domain this gateway answers on. See config.ServerConfig.TunnelDomains (#1285). Entries that
// aren't served here are dropped at startup, so this is already filtered.
func (s *Server) tunnelDomains() []string {
	if len(s.cfg.TunnelDomains) > 0 {
		return s.cfg.TunnelDomains
	}
	return s.cfg.Domains
}

// getActiveDomainsForRequest evaluates the configured DomainAllocationRule to return a sorted slice of candidate domains.
// It falls back to contextual or preference rules as necessary.
//
// The candidates are the *issuable* domains, not everything this gateway serves: an edge
// answers on its regional names but must still issue apex-level hosts, or the serving node
// ends up in the visitor's URL and a planned move changes it (#1285).
func (s *Server) getActiveDomainsForRequest(r *http.Request, user *db.User) []string {
	eligible := s.tunnelDomains()
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.ToLower(host)

	rule := s.cfg.DomainAllocationRule
	if s.db != nil {
		if dbRule, err := s.db.GetAdminSetting("domain_allocation_rule"); err == nil && dbRule != "" {
			rule = dbRule
		}
	}
	if rule == "" {
		rule = "contextual"
	}

	if rule == "user-preference" {
		if user != nil && user.PreferredDomain != "" {
			for _, d := range eligible {
				if d == user.PreferredDomain {
					return []string{d}
				}
			}
		}
		// Fallback if no user pref or invalid pref
		rule = "contextual"
	}

	if rule == "contextual" {
		for _, d := range eligible {
			if strings.Contains(host, strings.ToLower(d)) || host == strings.ToLower(d) {
				return []string{d}
			}
		}
		// Fallback to default domain if configured
		defaultDom := s.cfg.DefaultDomain
		if s.db != nil {
			if dbDef, err := s.db.GetAdminSetting("default_domain"); err == nil && dbDef != "" {
				defaultDom = dbDef
			}
		}
		if defaultDom != "" {
			for _, d := range eligible {
				if d == defaultDom {
					return []string{d}
				}
			}
		}
		// Fallback to preference
		rule = "preference"
	}

	if rule == "hashing" {
		if len(eligible) > 0 {
			var hashStr string
			if user != nil {
				hashStr = user.ID
			} else {
				hashStr = s.clientIP(r)
			}
			h := sha256.New()
			h.Write([]byte(hashStr))
			hashBytes := h.Sum(nil)
			var idx uint64
			for i := 0; i < 8; i++ {
				idx = (idx << 8) | uint64(hashBytes[i])
			}
			startIdx := int(idx % uint64(len(eligible)))
			var ordered []string
			for i := 0; i < len(eligible); i++ {
				ordered = append(ordered, eligible[(startIdx+i)%len(eligible)])
			}
			return ordered
		}
	}

	if rule == "least-connections" {
		if len(eligible) > 0 {
			counts := make(map[string]int)
			for _, d := range eligible {
				counts[d] = 0
			}

			s.registry.RLock()
			for host := range s.registry.leases {
				for _, d := range eligible {
					if strings.HasSuffix(host, "."+d) {
						counts[d]++
						break
					}
				}
			}
			s.registry.RUnlock()

			activeDomains := make([]string, len(eligible))
			copy(activeDomains, eligible)
			sort.SliceStable(activeDomains, func(i, j int) bool {
				return counts[activeDomains[i]] < counts[activeDomains[j]]
			})
			return activeDomains
		}
	}

	if rule == "round-robin" {
		idx := atomic.AddUint64(&s.roundRobinCounter, 1)
		if len(eligible) > 0 {
			startIdx := int(idx) % len(eligible)
			var ordered []string
			for i := 0; i < len(eligible); i++ {
				ordered = append(ordered, eligible[(startIdx+i)%len(eligible)])
			}
			return ordered
		}
	}

	if rule == "random" {
		if len(eligible) > 0 {
			activeDomains := make([]string, len(eligible))
			copy(activeDomains, eligible)
			mathrand.Shuffle(len(activeDomains), func(i, j int) {
				activeDomains[i], activeDomains[j] = activeDomains[j], activeDomains[i]
			})
			return activeDomains
		}
	}

	if rule == "preference" {
		if len(eligible) > 0 {
			activeDomains := make([]string, len(eligible))
			copy(activeDomains, eligible)
			return activeDomains
		}
	}

	return []string{"localhost"}
}

func (s *Server) handleAdminEndpoints(w http.ResponseWriter, r *http.Request) {
	actor, role, ok := s.requireAdmin(w, r)
	if !ok {
		return
	}

	w.Header().Set("Content-Type", "application/json")

	// Where should the next edge go (#1151). Served alongside the other admin analytics rather
	// than on its own route, so it inherits the same admin check.
	if r.URL.Path == "/api/admin/diagnostics/bundles" {
		s.handleAdminDiagnosticsBundles(w, r)
		return
	}

	if r.URL.Path == "/api/admin/analytics/node-placement" {
		s.handleNodePlacement(w, r)
		return
	}

	if r.URL.Path == "/api/admin/analytics/region-latency" {
		s.handleRegionLatency(w, r)
		return
	}

	if r.Method == http.MethodGet && r.URL.Path == "/api/admin/analytics/clients" {
		stats, err := s.db.GetClientVersionStats()
		if err != nil {
			http.Error(w, `{"error":"Failed to get client stats"}`, http.StatusInternalServerError)
			return
		}
		respondJSON(w, http.StatusOK, stats)
		return
	}

	// Anonymous geographic distribution (#1152). Here rather than under /api/analytics
	// because everything dispatched from this function is already behind requireAdmin,
	// and it sits beside the client-version stats it is a sibling of.
	if r.URL.Path == "/api/admin/analytics/locations" {
		s.handleGetLocationAnalytics(w, r)
		return
	}

	if r.Method == http.MethodGet && r.URL.Path == "/api/admin/uptime-history" {
		s.handleAdminGetUptimeHistory(w, r, actor)
		return
	}

	// Ask a user's client for its diagnostic logs (#1696). Behind requireAdmin like
	// everything else dispatched here, and it re-checks the role itself as well.
	if r.Method == http.MethodPost && r.URL.Path == "/api/admin/diagnostics/collect" {
		s.handleAdminDiagnosticsCollect(w, r)
		return
	}

	// Visitor session-key rotation (#2195). The GET is the read-back a portal needs so an
	// aborted rotation is visible; the POST is the manual trigger. The portal UI that calls
	// them is #2196.
	if r.Method == http.MethodGet && r.URL.Path == "/api/admin/session-secrets" {
		s.handleAdminVisitorSessionRotationStatus(w, r)
		return
	}

	if r.Method == http.MethodPost && r.URL.Path == "/api/admin/session-secrets/rotate" {
		s.handleAdminVisitorSessionRotate(w, r)
		return
	}

	if r.Method == http.MethodGet && r.URL.Path == "/api/admin/users" {

		s.handleAdminListUsers(w, r, actor)
		return
	}

	if r.Method == http.MethodPost && r.URL.Path == "/api/admin/broadcast" {
		s.handleAdminBroadcast(w, r, actor)
		return
	}

	if r.Method == http.MethodPost && r.URL.Path == "/api/admin/maintenance" {
		s.handleAdminMaintenance(w, r, actor)
		return
	}

	if r.Method == http.MethodGet && r.URL.Path == "/api/admin/maintenance" {
		s.maintMutex.RLock()
		isMaint := s.maintenanceMode
		maintScheduled := s.maintScheduledAt
		maintAction := s.maintAction
		maintReason := s.maintReason
		maintDuration := s.maintDuration
		maintEndTime := s.maintEndTime
		s.maintMutex.RUnlock()

		var maintStartTime time.Time
		if isMaint {
			maintStartTime = maintEndTime.Add(-time.Duration(maintDuration) * time.Minute)
		} else if !maintScheduled.IsZero() {
			maintStartTime = maintScheduled
		}

		maintStr := "false"
		if isMaint {
			maintStr = "true"
		} else if !maintScheduled.IsZero() && time.Now().Before(maintScheduled) {
			maintStr = "pending"
		}

		ironCurtain := false
		triggerPath := s.cfg.MaintenanceTriggerPath
		if triggerPath == "" {
			triggerPath = "/var/lib/lfr-tunneld/maintenance.enable"
		}
		if _, err := os.Stat(triggerPath); err == nil {
			ironCurtain = true
		}

		// Where a test alert -- and every real one -- goes right now (#2435).
		testTarget := "Email: " + s.cfg.AdminNotificationEmail
		slackMethod, _ := s.effectiveSlackMethod()
		testTarget += " · Slack: " + slackMethodLabel(slackMethod)

		respondJSON(w, http.StatusOK, map[string]interface{}{
			"status":           maintStr,
			"maintenance_mode": maintStr,
			"iron_curtain":     ironCurtain,
			"action":           maintAction,
			"reason":           maintReason,
			"start_time":       maintStartTime,
			"duration":         maintDuration,
			"test_target":      testTarget,
		})
		return
	}

	if r.Method == http.MethodPost && r.URL.Path == "/api/admin/targeted-message" {
		s.handleAdminTargetedMessage(w, r, actor)
		return
	}

	if r.Method == http.MethodPost && r.URL.Path == "/api/admin/invite" {
		s.handleAdminInviteUser(w, r, actor)
		return
	}

	if r.Method == http.MethodGet && r.URL.Path == "/api/admin/reservations/extensions" {
		s.handleAdminListExtensions(w, r, actor)
		return
	}

	if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/admin/reservations/") && strings.HasSuffix(r.URL.Path, "/approve-extension") {
		s.handleAdminApproveExtension(w, r, actor)
		return
	}

	if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/admin/reservations/") && strings.HasSuffix(r.URL.Path, "/demote") {
		s.handleAdminDemoteReservation(w, r, actor)
		return
	}

	if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/admin/users/") && strings.HasSuffix(r.URL.Path, "/limit") {
		s.handleAdminOverrideLimit(w, r, actor)
		return
	}

	if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/admin/users/") && (strings.HasSuffix(r.URL.Path, "/tunnels-limit") || strings.HasSuffix(r.URL.Path, "/tunnels_limit")) {
		s.handleAdminOverrideTunnelsLimit(w, r, actor)
		return
	}

	if r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/admin/users/") && strings.HasSuffix(r.URL.Path, "/preferred-domain") {
		s.handleAdminOverridePreferredDomain(w, r, actor)
		return
	}

	if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/admin/users/") {
		s.handleAdminGetUser(w, r, actor)
		return
	}

	if r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/api/admin/users/") {
		s.handleAdminPatchUser(w, r, actor, role)
		return
	}

	if r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/admin/users/") {
		s.handleAdminDeleteUser(w, r, actor)
		return
	}

	// Edge power actions (#883/#884/#885) -- proxy to the optional, AWS-specific
	// edge-provisioner sidecar (see requireProvisioner, issue #888). All of
	// these no-op with 501 if edge_provisioner_url isn't configured.
	if r.Method == http.MethodPost && r.URL.Path == "/api/admin/edge/bulk" {
		s.handleAdminEdgeBulkAction(w, r, actor)
		return
	}
	if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/admin/edge/") && strings.HasSuffix(r.URL.Path, "/start") {
		s.handleAdminEdgeStart(w, r, actor)
		return
	}
	if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/admin/edge/") && strings.HasSuffix(r.URL.Path, "/stop") {
		s.handleAdminEdgeStop(w, r, actor)
		return
	}
	if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/admin/edge/") && strings.HasSuffix(r.URL.Path, "/restart") {
		s.handleAdminEdgeRestart(w, r, actor)
		return
	}
	if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/admin/edge/") && strings.HasSuffix(r.URL.Path, "/schedule") {
		s.handleAdminEdgeGetSchedule(w, r, actor)
		return
	}
	if r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/admin/edge/") && strings.HasSuffix(r.URL.Path, "/schedule") {
		s.handleAdminEdgeSetSchedule(w, r, actor)
		return
	}

	if r.Method == http.MethodGet && r.URL.Path == "/api/admin/system-settings" {
		s.handleAdminGetSystemSettings(w, r, actor)
		return
	}

	if r.Method == http.MethodPut && r.URL.Path == "/api/admin/system-settings" {
		s.handleAdminUpdateSystemSettings(w, r, actor, role)
		return
	}

	if r.Method == http.MethodGet && r.URL.Path == "/api/admin/tokens" {
		s.handleAdminListTokens(w, r, actor)
		return
	}

	if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/admin/tokens/") && strings.HasSuffix(r.URL.Path, "/extend") {
		s.handleAdminExtendToken(w, r, actor)
		return
	}

	// Both ahead of the bare /api/admin/tokens/ DELETE prefix below, and the listing ahead of
	// the decision so "permanence-requests" is never mistaken for a token id (#2267).
	if r.Method == http.MethodGet && r.URL.Path == "/api/admin/tokens/permanence-requests" {
		s.handleAdminListTokenPermanenceRequests(w, r, actor)
		return
	}

	if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/admin/tokens/") && strings.HasSuffix(r.URL.Path, "/permanence") {
		s.handleAdminDecideTokenPermanence(w, r, actor)
		return
	}

	if r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/admin/tokens/") {
		s.handleAdminDeleteToken(w, r, actor)
		return
	}

	if r.Method == http.MethodGet && r.URL.Path == "/api/admin/leases/export" {
		s.handleAdminExportLeases(w, r, actor)
		return
	}

	if r.Method == http.MethodGet && r.URL.Path == "/api/admin/leases" {
		s.handleAdminListLeases(w, r, actor)
		return
	}

	if r.Method == http.MethodGet && r.URL.Path == "/api/admin/subdomains" {
		s.handleAdminListSubdomains(w, r, actor)
		return
	}

	if r.Method == http.MethodGet && r.URL.Path == "/api/admin/vanity-domain-status" {
		s.handleAdminListVanityDomainStatus(w, r, actor)
		return
	}

	if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/admin/vanity-domain-status/") && strings.HasSuffix(r.URL.Path, "/retry") {
		s.handleAdminRetryVanityDomain(w, r, actor)
		return
	}

	if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/admin/vanity-domain-status/") && strings.HasSuffix(r.URL.Path, "/remove") {
		s.handleAdminRemoveVanityDomain(w, r, actor)
		return
	}

	if (r.Method == http.MethodPost || r.Method == http.MethodPut) && r.URL.Path == "/api/admin/leases/rate-limit" {
		s.handleAdminOverrideRateLimit(w, r, actor)
		return
	}

	if r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/admin/leases/") {
		s.handleAdminKickLease(w, r, actor)
		return
	}

	if r.Method == http.MethodGet && r.URL.Path == "/api/admin/audit" {
		s.handleAdminAuditLog(w, r, actor)
		return
	}

	if r.Method == http.MethodGet && r.URL.Path == "/api/admin/audit/export" {
		s.handleAdminAuditExport(w, r, actor)
		return
	}

	if r.Method == http.MethodGet && r.URL.Path == "/api/admin/audit/export/preview" {
		s.handleAdminAuditExportPreview(w, r, actor)
		return
	}

	if r.URL.Path == "/api/admin/backups" {
		if r.Method == http.MethodGet {
			s.handleAdminListBackups(w, r, actor)
			return
		}
		if r.Method == http.MethodPost {
			s.handleAdminTriggerBackup(w, r, actor)
			return
		}
	}

	if strings.HasPrefix(r.URL.Path, "/api/admin/backups/download/") && r.Method == http.MethodGet {
		s.handleAdminDownloadBackup(w, r, actor)
		return
	}

	if strings.HasPrefix(r.URL.Path, "/api/admin/blacklist") {
		s.handleAdminBlacklist(w, r, actor)
		return
	}

	if strings.HasPrefix(r.URL.Path, "/api/admin/settings") {
		s.handleAdminSettings(w, r, actor)
		return
	}

	if r.Method == http.MethodPost && r.URL.Path == "/api/admin/test-webhook" {
		s.handleAdminTestWebhook(w, r, actor)
		return
	}

	if r.Method == http.MethodGet && r.URL.Path == "/api/admin/config-view" {
		s.handleAdminConfigView(w, r, actor, role)
		return
	}

	// The reserved subdomain list and where each name comes from (#2669). Any admin may see
	// it: unlike config-view it holds nothing sensitive, and an admin deciding whether a
	// subdomain is claimable needs it.
	if r.Method == http.MethodGet && r.URL.Path == "/api/admin/reserved-subdomains" {
		s.handleAdminReservedSubdomains(w, r)
		return
	}

	if r.Method == http.MethodGet && r.URL.Path == "/api/admin/magic-links" {
		s.handleAdminListMagicLinks(w, r)
		return
	}

	if r.URL.Path == "/api/admin/auth/magic-link" && r.Method == http.MethodPost {
		s.handleAdminMagicLink(w, r)
		return
	}

	if r.URL.Path == "/api/admin/auth/verify" && r.Method == http.MethodPost {
		s.handleAdminVerify(w, r)
		return
	}

	if r.URL.Path == "/api/admin/auth/logout" && r.Method == http.MethodPost {
		s.handleAdminLogout(w, r)
		return
	}

	http.NotFound(w, r)
}

func (s *Server) handleAdminGetUptimeHistory(w http.ResponseWriter, r *http.Request, actor string) {
	if s.db == nil {
		http.Error(w, `{"error":"Database not configured"}`, http.StatusNotImplemented)
		return
	}
	runs, err := s.db.GetGatewayRuns(50)
	if err != nil {
		http.Error(w, `{"error":"Failed to retrieve uptime history"}`, http.StatusInternalServerError)
		return
	}
	respondJSON(w, http.StatusOK, runs)
}

func (s *Server) handleAdminMagicLink(w http.ResponseWriter, r *http.Request) {
	if s.cfg.DisableEmailLogin {
		respondJSON(w, http.StatusForbidden, map[string]string{"error": "Email login is disabled. Please use SSO."})
		return
	}

	var req struct {
		Email string `json:"email"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid request"})
		return
	}

	req.Email = config.NormalizeEmail(req.Email)

	isOwner := s.cfg.Owner.UserID != "" && strings.EqualFold(req.Email, s.cfg.Owner.UserID)

	// Enforce domain whitelist if configured (bypass for owner)
	if len(s.cfg.AllowedEmailDomains) > 0 && !isOwner {
		allowed := false
		for _, d := range s.cfg.AllowedEmailDomains {
			if strings.HasSuffix(req.Email, "@"+d) {
				allowed = true
				break
			}
		}
		if !allowed {
			// Fail silently to prevent domain-enumeration or email-enumeration attacks
			respondJSON(w, http.StatusOK, map[string]string{"status": "ok"})
			return
		}
	}
	var isApproved bool
	greetingName := "there"

	if s.db != nil {
		user, err := s.db.GetUserByEmail(req.Email)
		if err == nil {
			if user.Status == db.UserStatusApproved {
				isApproved = true
			}
			if user.PreferredName != "" {
				greetingName = user.PreferredName
			}
		}
	}

	if isOwner {
		isApproved = true
	}

	if !isApproved {
		// Do not leak existence
		respondJSON(w, http.StatusOK, map[string]string{"status": "ok"})
		return
	}

	magicToken, _err := generateSecureToken()
	_ = _err //nolint:errcheck
	clientIP := s.clientIP(r)

	expiresAt := time.Now().Add(s.cfg.MagicLinkExpiry)
	if s.db != nil {
		h := sha256.Sum256([]byte(magicToken))
		tokenHash := hex.EncodeToString(h[:])

		// 🛡️ Security hardening: instantly invalidate any older unused magic links for this email!
		_ = s.db.InvalidateOtherMagicLinks(req.Email, -1) //nolint:errcheck

		_ = s.db.CreateMagicLink(req.Email, tokenHash, clientIP, expiresAt) //nolint:errcheck
	} else {
		sessionData := PortalSessionData{
			Email:     req.Email,
			ExpiresAt: expiresAt,
			ClientIP:  clientIP,
		}
		s.portalMap.Store("admin_magic_"+magicToken, sessionData)
	}

	s.writeAudit(req.Email, "auth.magic_link_requested", "system", "auth", "Requested portal login link", r)

	if s.notifications != nil && s.notifications.Sender() != nil {
		// Determine target locale for the email subject (welcome page explicit override takes precedence)
		lang := r.URL.Query().Get("lang")
		if lang == "" {
			if s.db != nil {
				if u, err := s.db.GetUserByEmail(req.Email); err == nil && u != nil {
					lang = u.LanguagePreference
				}
			}
		}
		if lang == "" {
			lang = s.ResolveLocale(r)
		}

		host := r.Host
		scheme := "https"
		if r.TLS == nil && r.Header.Get("X-Forwarded-Proto") != "https" {
			scheme = "http"
		}
		// V2's sign-in page, whichever page asked: V1 is admin-only and is reached from V2 once
		// signed in (#2528).
		link := fmt.Sprintf("%s://%s%s/login?token=%s&lang=%s", scheme, host, PortalV2Base, magicToken, lang)
		// A sign-in started by `lfr-tunnel login` keeps its marker through the email, so the portal
		// can still ask for a token once the link signs the user in (#2459). A fixed value, never
		// anything the request supplied.
		if r.URL.Query().Get("cli_login") == "1" {
			link += "&cli_login=1"
		}
		reportLink := fmt.Sprintf("%s://%s/api/auth/report?token=%s", scheme, host, magicToken)

		// Render localized dynamic HTML template from properties / external folder
		body, err := s.renderEmailTemplate(lang, "magic_link.html", map[string]interface{}{
			"Name":       greetingName,
			"Link":       link,
			"ReportLink": reportLink,
		})
		if err != nil {
			slog.Info(fmt.Sprintf("[Server] Failed to render magic link email template: %v", err))
			// Hardcoded fallback
			body = fmt.Sprintf("<p>Hi %s,</p>"+
				"<p>You requested a magic link to log into the Liferay Tunnel Portal.</p>"+
				"<p><strong>IP Address:</strong> %s</p>"+
				"<p>This link expires in 15 minutes.</p>"+
				"<p><a href=\"%s\">Login to Portal</a></p>", html.EscapeString(greetingName), clientIP, link)
		}

		plainBody := fmt.Sprintf("Hi %s,\n\nUse this link to log in (expires in 15 minutes):\n%s\n\nReport abuse here:\n%s", greetingName, link, reportLink)
		subject := s.GetTranslation(lang, "magic_link_subject")

		// The magic link is the primary way anyone signs into the portal, so a lost one is a
		// lockout. This used to be a bare `go ...Send(...)` -- the error was not even assigned
		// to _ -- so a failure left no log line, no audit row, and the endpoint had already
		// answered {"status":"ok"}. The user saw "check your email", waited, and no evidence
		// existed anywhere that anything had gone wrong (#1832).
		//
		// The RESPONSE deliberately does not change. handleAdminMagicLink answers identically
		// for an unknown address, an out-of-domain address and a real one, which is what stops
		// it enumerating accounts; reporting a send failure to an anonymous caller would undo
		// that. The audit log is the right place for this. That is the asymmetry with #1824,
		// where telling the ADMIN the truth was the fix -- there the caller is a trusted actor
		// who had just acted, here they are anonymous.
		//
		// Still asynchronous, for the same reason: a blocking send would turn SMTP latency into
		// a timing oracle for whether an address exists.
		s.sendNotificationAsync(notifyMagicLink, req.Email, subject, body, plainBody)
	} else {
		slog.Info(fmt.Sprintf("[Admin] Magic Link for %s: /admin?token=%s", req.Email, magicToken))
	}

	respondJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleAdminVerify(w http.ResponseWriter, r *http.Request) {
	// SSO-only means no emailed link signs anyone in: not an invite, not one requested before the
	// switch, not the owner's (#2449). The link is left as it is, so it simply expires.
	if s.cfg.DisableEmailLogin {
		respondJSON(w, http.StatusForbidden, map[string]string{"error": "Email login is disabled. Please use SSO."})
		return
	}

	var req struct {
		Token string `json:"token"`
		Lang  string `json:"lang"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid request"})
		return
	}

	var email string

	if s.db != nil {
		h := sha256.Sum256([]byte(req.Token))
		tokenHash := hex.EncodeToString(h[:])
		link, err := s.db.GetMagicLink(tokenHash)
		if err != nil || link == nil || link.UsedAt != nil {
			respondJSON(w, http.StatusUnauthorized, map[string]string{"error": "Invalid or already used token"})
			return
		}
		if time.Now().After(link.ExpiresAt) {
			respondJSON(w, http.StatusUnauthorized, map[string]string{"error": "Token has expired"})
			return
		}
		_ = s.db.MarkMagicLinkUsed(link.ID)                     //nolint:errcheck
		_ = s.db.InvalidateOtherMagicLinks(link.Email, link.ID) //nolint:errcheck
		email = link.Email
	} else {
		val, ok := s.portalMap.LoadAndDelete("admin_magic_" + req.Token)
		if !ok {
			respondJSON(w, http.StatusUnauthorized, map[string]string{"error": "Invalid or expired token"})
			return
		}

		sessionData := val.(PortalSessionData)
		if time.Now().After(sessionData.ExpiresAt) {
			respondJSON(w, http.StatusUnauthorized, map[string]string{"error": "Token has expired"})
			return
		}
		email = sessionData.Email
	}
	sessionToken, _err := generateSecureToken()
	_ = _err //nolint:errcheck
	clientIP := s.clientIP(r)

	var previousLoginAt *time.Time
	var user *db.User
	if s.db != nil {
		u, err := s.db.GetUserByEmail(email)
		if (err != nil || u == nil) && s.cfg.Owner.UserID != "" && strings.EqualFold(email, s.cfg.Owner.UserID) {
			// Auto-create owner in DB
			u = &db.User{
				ID:        s.cfg.Owner.UserID,
				Email:     email,
				FirstName: s.cfg.Owner.Name,
				Role:      "owner",
				Status:    db.UserStatusApproved,
			}
			_ = s.db.CreateUser(u) //nolint:errcheck
		}
		user = u
		if u != nil {
			// Update the user's language preference dynamically on login if passed
			if req.Lang != "" && req.Lang != u.LanguagePreference {
				u.LanguagePreference = req.Lang
				_ = s.db.UpdateUser(u) //nolint:errcheck
			}

			if u.LastLoginAt != nil {
				// Capture a copy of the previous login time
				prev := *u.LastLoginAt
				previousLoginAt = &prev
			}
			// The link reached this mailbox, so an SSO provider that does not verify addresses
			// need not have the gateway confirm it again (#2472).
			if err := s.db.RecordEmailConfirmed(u.ID, emailConfirmedByMagicLink); err != nil {
				slog.Warn(fmt.Sprintf("[Auth] Could not record the confirmed address for %s: %v", u.Email, err))
			}
		}
	}

	// Maintenance Mode Block for standard users: Allow only admins and owners.
	s.maintMutex.RLock()
	isMaint := s.maintenanceMode
	s.maintMutex.RUnlock()
	if isMaint {
		isAdmin := false
		if user != nil {
			if user.Role == "admin" || user.Role == "owner" {
				isAdmin = true
			}
		}
		if !isAdmin && s.cfg.Owner.UserID != "" && strings.EqualFold(email, s.cfg.Owner.UserID) {
			isAdmin = true
		}
		if !isAdmin {
			respondJSON(w, http.StatusServiceUnavailable, map[string]string{
				"error": "The portal is currently undergoing administrative maintenance. Please try again later.",
			})
			return
		}
	}

	// MFA INTERCEPT: If the user has MFA enabled, do not establish the session yet.
	// Respond with status="mfa_required" and a short-lived temp_token.
	if user != nil && user.TOTPEnabled {
		tempToken, err := generateSecureToken()
		if err != nil {
			http.Error(w, "Failed to generate token", http.StatusInternalServerError)
			return
		}
		s.portalMap.Store("pre_auth_"+tempToken, PortalSessionData{
			Email:     email,
			ClientIP:  clientIP,
			ExpiresAt: time.Now().Add(5 * time.Minute),
		})
		respondJSON(w, http.StatusOK, map[string]interface{}{
			"status":     "mfa_required",
			"temp_token": tempToken,
		})
		return
	}

	// Standard login (MFA is not enabled)
	if s.db != nil && user != nil {
		now := time.Now().UTC()
		user.LastLoginAt = &now
		user.LastLoginIP = clientIP
		_ = s.db.UpdateUser(user) //nolint:errcheck
	}

	// The account's own address, as SSO and MFA store it, not the link's normalised one: sessions are
	// killed and matched by exact email, so the two forms would not see each other (#2466).
	if user != nil {
		email = user.Email
	}
	killedPreviousSession := s.sessionStore().killPortalSessionsFor(email)

	s.sessionStore().storePortalSession(sessionToken, PortalSessionData{
		Email:                 email,
		ExpiresAt:             time.Now().Add(s.cfg.PortalSessionDuration),
		ClientIP:              clientIP,
		PreviousLoginAt:       previousLoginAt,
		KilledPreviousSession: killedPreviousSession,
		// Lax, like every other login path. It was Strict here alone, which meant an admin
		// clicking any of the six PortalLink emails -- subdomain reserved/expiring/expired/
		// demoted, extension approved, vanity hook failed -- arrived without their cookie and
		// landed on the login page despite holding a valid session. Strict is not sent on a
		// cross-site navigation, and an emailed link is exactly that (#1661).
		SameSite:  sameSiteToStored(http.SameSiteLaxMode),
		CreatedAt: time.Now().UTC(),
	})

	s.writeAudit(email, "admin.login", "system", "admin", "Admin logged into dashboard via magic link", r)

	http.SetCookie(w, s.newSessionCookie(r, sessionToken, http.SameSiteLaxMode,
		s.sessionDeadline(PortalSessionData{
			ExpiresAt: time.Now().Add(s.cfg.PortalSessionDuration),
			CreatedAt: time.Now().UTC(),
		})))

	respondJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleAdminLogout(w http.ResponseWriter, r *http.Request) {
	cookie, err := r.Cookie("lfr_session")
	if err == nil {
		s.sessionStore().deletePortalSession(cookie.Value)
	}
	http.SetCookie(w, s.clearSessionCookie(r))
	respondJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleAuthProviders(w http.ResponseWriter, r *http.Request) {
	type ProviderResponse struct {
		ID   string `json:"id"`
		Name string `json:"name"`
		Icon string `json:"icon"`
	}
	var providers []ProviderResponse
	for _, p := range s.cfg.SSOProviders {
		providers = append(providers, ProviderResponse{
			ID:   p.ID,
			Name: p.Name,
			Icon: p.Icon,
		})
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{
		"sso_enabled":         len(providers) > 0,
		"providers":           providers,
		"disable_email_login": s.cfg.DisableEmailLogin,
	})
}

func (s *Server) handleAdminListUsers(w http.ResponseWriter, r *http.Request, actor string) {
	if s.db == nil {
		http.Error(w, `{"error":"Database not configured"}`, http.StatusNotImplemented)
		return
	}
	users, err := s.db.ListUsers()
	if err != nil {
		http.Error(w, `{"error":"Failed to list users"}`, http.StatusInternalServerError)
		return
	}

	isOwner := s.isOwner(actor)
	filtered := make([]*db.User, 0, len(users))
	for _, u := range users {
		if isOwner {
			filtered = append(filtered, u)
		} else {
			if strings.EqualFold(u.Email, actor) {
				filtered = append(filtered, u)
			} else if strings.EqualFold(u.Email, s.cfg.Owner.UserID) || u.Role == "owner" {
				continue
			} else if u.Role == "admin" {
				continue
			} else {
				filtered = append(filtered, u)
			}
		}
	}

	type AdminUserResponse struct {
		*db.User
		PortalActive  bool           `json:"portal_active"`
		ActiveTunnels []*TunnelLease `json:"active_tunnels"`
		// BandwidthQuota is the cumulative quota's view of this user (#1959): the
		// resolved allowance, what has been used against it, and how much of that was
		// egress. Sent for every user, whether or not anything has been measured, so
		// the limit is visible BEFORE it bites rather than only once it has.
		BandwidthQuota QuotaStanding `json:"bandwidth_quota"`
	}

	var allLeases []*TunnelLease
	if s.registry != nil {
		allLeases = s.registry.ListLeases()
	}

	responseList := make([]*AdminUserResponse, 0, len(filtered))
	for _, u := range filtered {
		s.portalActivityMu.RLock()
		lastCheckin, found := s.lastPortalActivity[u.ID]
		s.portalActivityMu.RUnlock()

		portalActive := false
		if found && time.Since(lastCheckin) < 30*time.Second {
			portalActive = true
		}

		userLeases := make([]*TunnelLease, 0)
		for _, l := range allLeases {
			if l.UserID == u.ID {
				userLeases = append(userLeases, l)
			}
		}

		s.edgeLeasesMu.Lock()
		for _, el := range s.edgeLeases[u.ID] {
			userLeases = append(userLeases, &TunnelLease{
				UserID:          el.UserID,
				SubdomainPrefix: el.Subdomain,
				FullHost:        el.FullHost,
				LocalPort:       el.LocalPort,
				ClientIP:        el.ClientIP,
				Status:          "up",
				BytesIn:         el.BytesIn,
				BytesOut:        el.BytesOut,
				CreatedAt:       el.CreatedAt,
				NodeID:          el.NodeID,
			})
		}
		s.edgeLeasesMu.Unlock()

		responseList = append(responseList, &AdminUserResponse{
			User:           u,
			PortalActive:   portalActive,
			ActiveTunnels:  userLeases,
			BandwidthQuota: s.quotaStandingFor(u),
		})
	}

	_ = json.NewEncoder(w).Encode(responseList) //nolint:errcheck
}

func (s *Server) handleAdminInviteUser(w http.ResponseWriter, r *http.Request, actor string) {
	if s.db == nil {
		http.Error(w, `{"error":"Database not configured"}`, http.StatusNotImplemented)
		return
	}

	// An invite creates an approved account and emails it a sign-in link, which SSO-only forbids
	// (#2449). Under SSO a person is added by signing in through the identity provider.
	if s.cfg.DisableEmailLogin {
		respondJSON(w, http.StatusForbidden, map[string]string{"error": "Invitations are sent by email, and email login is disabled. The person can sign in with SSO."})
		return
	}

	var req struct {
		Email              string `json:"email"`
		FirstName          string `json:"first_name"`
		LastName           string `json:"last_name"`
		LanguagePreference string `json:"language_preference"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"Invalid payload"}`, http.StatusBadRequest)
		return
	}

	req.Email = config.NormalizeEmail(req.Email)

	if req.Email == "" || !strings.Contains(req.Email, "@") {
		http.Error(w, `{"error":"Invalid email address"}`, http.StatusBadRequest)
		return
	}

	// Domain Validation
	if len(s.cfg.AllowedEmailDomains) > 0 {
		parts := strings.Split(req.Email, "@")
		if len(parts) == 2 {
			domain := parts[1]
			allowed := false
			for _, d := range s.cfg.AllowedEmailDomains {
				if domain == d {
					allowed = true
					break
				}
			}
			if !allowed {
				s.writeAudit(actor, "auth.invite_blocked", "user", req.Email, "Invite blocked by email domain whitelist", r)
				http.Error(w, `{"error":"Email domain not allowed by server configuration whitelist"}`, http.StatusForbidden)
				return
			}
		}
	}

	if _, err := s.db.GetUserByEmail(req.Email); err == nil {
		http.Error(w, `{"error":"User already exists or registration is pending"}`, http.StatusConflict)
		return
	}

	user := &db.User{
		ID:                 req.Email,
		Email:              req.Email,
		FirstName:          req.FirstName,
		LastName:           req.LastName,
		PreferredName:      req.FirstName,
		Role:               "user",
		Status:             db.UserStatusApproved, // Instant approval because invited by Admin
		ThemePreference:    "system",
		LanguagePreference: req.LanguagePreference,
		AuthMethod:         "invite",
		CreatedAt:          time.Now().UTC(),
		UpdatedAt:          time.Now().UTC(),
	}
	if err := s.db.CreateUser(user); err != nil {
		http.Error(w, `{"error":"Failed to create user"}`, http.StatusInternalServerError)
		return
	}

	// Send Magic Link Invite Email
	magicToken, err := generateSecureToken()
	if err != nil {
		http.Error(w, "Failed to generate token", http.StatusInternalServerError)
		return
	}
	clientIP := s.clientIP(r)
	expiresAt := time.Now().Add(s.cfg.InviteLinkExpiry)
	h := sha256.Sum256([]byte(magicToken))
	tokenHash := hex.EncodeToString(h[:])
	_ = s.db.CreateMagicLink(req.Email, tokenHash, clientIP, expiresAt) //nolint:errcheck

	inviteLink := fmt.Sprintf("https://%s/api/auth/verify?token=%s", r.Host, magicToken)
	declineLink := fmt.Sprintf("https://%s/api/auth/decline?token=%s", r.Host, magicToken)

	lang := req.LanguagePreference
	if lang == "" {
		lang = "en"
	}
	subject := s.GetTranslation(lang, "invite_subject")
	if strings.Contains(subject, "Liferay Tunnel") && actor != "" {
		// Customise subject to include the inviter if applicable
		subject = fmt.Sprintf("%s has invited you to join Liferay Tunnel", actor)
	}

	// Render localized dynamic HTML template from properties / external folder
	body, err := s.renderEmailTemplate(lang, "invitation.html", map[string]interface{}{
		"Link":        inviteLink,
		"DeclineLink": declineLink,
	})
	if err != nil {
		slog.Info(fmt.Sprintf("[Server] Failed to render invitation email template: %v", err))
		// Hardcoded fallback
		body = fmt.Sprintf(`Hi there,

%s has created an account for you on Liferay Tunnel.

Your email domain is pre-approved, so you just need to click the link below to verify your email and set up your profile details:

This invitation link will expire in 7 days. If the button doesn't work, copy and paste this URL into your browser: %s

Once your profile setup is complete, you will be redirected straight to your new dashboard.

🛡️ Wrong email or received this by mistake?
This invitation was generated by an administrator from within our portal.

If you do not know %s, or believe this invitation was sent to you in error, you can decline it and deactivate the link below:

👉 %s

What happens next? Declining will instantly invalidate this invitation link. It will also notify the administrator so they can correct their records.

Best regards,

Liferay Tunnel Team`, actor, inviteLink, actor, declineLink)
	}

	if s.notifications != nil && s.notifications.Sender() != nil {
		plainBody := fmt.Sprintf("Hi there,\n\nYou have been invited by an administrator to use the Liferay Tunnel portal.\n\nLog in here: %s\n\nDecline here: %s", inviteLink, declineLink)

		// An invite that never arrives leaves an account created and approved, and a person who
		// has no idea it exists -- so the admin believes they onboarded somebody who never hears
		// anything. Same class as #1824, and the error was discarded outright here too (#1832).
		//
		// Unlike the magic link above, the caller here IS a trusted admin, so telling them would
		// be reasonable. The audit row remains the surface: it is now written under the same
		// action as every other notification failure, so one filter shows an owner every address
		// the gateway cannot reach rather than sixteen action names they would have to know
		// (#1732).
		s.sendNotificationAsync(notifyInvite, req.Email, subject, body, plainBody)
	}

	s.writeAudit(actor, "user.invited", "user", req.Email, "Admin invited new user", r)

	respondJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleAdminBroadcast(w http.ResponseWriter, r *http.Request, actor string) {
	var req struct {
		Message string `json:"message"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"Invalid payload"}`, http.StatusBadRequest)
		return
	}

	s.broadcastMutex.Lock()
	s.broadcastMessage = req.Message
	s.broadcastMutex.Unlock()

	s.BroadcastTelemetry()

	s.writeAudit(actor, "admin.broadcast", "system", "all", "Admin updated global broadcast message", r)
	respondJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleLocalBroadcast(w http.ResponseWriter, r *http.Request) {
	remoteHost, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		remoteHost = r.RemoteAddr
	}

	if remoteHost != "127.0.0.1" && remoteHost != "::1" && remoteHost != "localhost" {
		http.Error(w, `{"error":"Forbidden: localhost access only"}`, http.StatusForbidden)
		return
	}

	if r.Header.Get("X-Forwarded-For") != "" || r.Header.Get("X-Forwarded-Host") != "" || r.Header.Get("X-Real-IP") != "" {
		http.Error(w, `{"error":"Forbidden: direct localhost connection required"}`, http.StatusForbidden)
		return
	}

	var req struct {
		Message          string `json:"message"`
		CountdownSeconds *int   `json:"countdown_seconds,omitempty"`
		DurationMinutes  *int   `json:"duration_minutes,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"Invalid payload"}`, http.StatusBadRequest)
		return
	}

	s.broadcastMutex.Lock()
	s.broadcastMessage = req.Message
	s.broadcastMutex.Unlock()

	if req.CountdownSeconds != nil && *req.CountdownSeconds > 0 {
		duration := 5
		if req.DurationMinutes != nil && *req.DurationMinutes > 0 {
			duration = *req.DurationMinutes
		}
		s.maintMutex.Lock()
		s.maintenanceMode = false
		s.maintScheduledAt = time.Now().Add(time.Duration(*req.CountdownSeconds) * time.Second)
		if s.maintTimer != nil {
			s.maintTimer.Stop()
		}
		s.maintTimer = time.AfterFunc(time.Duration(*req.CountdownSeconds)*time.Second, func() {
			s.maintMutex.Lock()
			s.maintenanceMode = true
			s.maintEndTime = time.Now().Add(time.Duration(duration) * time.Minute)
			s.maintScheduledAt = time.Time{}
			s.maintTimer = nil
			s.maintMutex.Unlock()

			s.BroadcastMaintenance("enable", duration, "System upgrade and maintenance")

			// Kick standard tunnels
			leases := s.registry.ListLeases()
			for _, lease := range leases {
				isLeaseAdmin := false
				if s.db != nil {
					if u, err := s.db.GetUserByEmail(lease.UserID); err == nil && u != nil {
						if u.Role == "admin" || u.Role == "owner" {
							isLeaseAdmin = true
						}
					}
				}
				if !isLeaseAdmin && s.cfg.Owner.UserID != "" && strings.EqualFold(lease.UserID, s.cfg.Owner.UserID) {
					isLeaseAdmin = true
				}
				if !isLeaseAdmin {
					s.registry.KickLease(lease.SubdomainPrefix)
				}
			}
			slog.Info("[Server] Local-triggered Scheduled Soft Maintenance countdown hit 0. Soft Maintenance Mode is now ACTIVE.")
			s.goTracked(s.BroadcastTelemetry)
		})
		s.maintMutex.Unlock()
	}

	s.BroadcastTelemetry()

	s.writeAudit("system-local", "admin.broadcast", "system", "all", "Local localhost update to global broadcast message", r)
	respondJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleAdminMaintenance(w http.ResponseWriter, r *http.Request, actor string) {
	var req struct {
		Enabled          bool   `json:"enabled"`
		CountdownMinutes *int   `json:"countdown_minutes,omitempty"`
		Action           string `json:"action,omitempty"`
		Reason           string `json:"reason,omitempty"`
		Duration         int    `json:"duration,omitempty"`
		IronCurtain      bool   `json:"iron_curtain,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"Invalid payload"}`, http.StatusBadRequest)
		return
	}

	// Owner check for Iron Curtain Mode
	if req.IronCurtain {
		isOwner := strings.EqualFold(actor, s.cfg.Owner.UserID)
		if !isOwner && s.db != nil {
			if u, err := s.db.GetUserByEmail(actor); err == nil && u != nil {
				if u.Role == "owner" {
					isOwner = true
				}
			}
		}
		if !isOwner {
			http.Error(w, `{"error":"Forbidden: Only the system owner is authorized to toggle Nginx Iron Curtain Maintenance Mode."}`, http.StatusForbidden)
			return
		}
	}

	s.maintMutex.Lock()
	defer s.maintMutex.Unlock()

	// Cancel any pending countdown timers
	if s.maintTimer != nil {
		s.maintTimer.Stop()
		s.maintTimer = nil
	}

	action := "system.maintenance_disabled"
	desc := "Admin disabled system maintenance mode"
	if req.IronCurtain {
		action = "system.nginx_maintenance_disabled"
		desc = "Owner disabled Nginx Iron Curtain maintenance mode"
	}

	if req.Enabled {
		if req.Action == "" {
			req.Action = "Server Upgrade"
		}
		if req.Reason == "" {
			req.Reason = "System upgrade and maintenance"
		}
		if req.Duration <= 0 {
			req.Duration = 30
		}

		s.maintAction = req.Action
		s.maintReason = req.Reason
		s.maintDuration = req.Duration

		if req.IronCurtain {
			// Nginx Hard Maintenance (Iron Curtain)
			s.maintEndTime = time.Now().Add(time.Duration(req.Duration) * time.Minute)

			var templateBytes []byte
			var err error
			useCustom := false

			if s.db != nil {
				if customPath, errPath := s.db.GetAdminSetting("maintenance_page_path"); errPath == nil && customPath != "" {
					if b, errRead := os.ReadFile(customPath); errRead == nil {
						templateBytes = b
						useCustom = true
					} else {
						slog.Error(fmt.Sprintf("[Server] Failed to read custom maintenance page %s: %v", customPath, errRead))
					}
				}
			}

			if !useCustom {
				templateBytes, err = staticFS.ReadFile("static/maintenance.html")
				if err != nil {
					slog.Info(fmt.Sprintf("[Server] Failed to load maintenance template: %v", err))
				}
			}

			if len(templateBytes) > 0 {
				s.nginxManager.Enable(req.Action, req.Reason, req.Duration, s.maintEndTime, string(templateBytes))
			}

			action = "system.nginx_maintenance_enabled"
			desc = fmt.Sprintf("Owner enabled Nginx Iron Curtain maintenance mode immediate: %s (%s)", req.Action, req.Reason)
		} else {
			// In-App Soft Maintenance
			countdown := 0
			if req.CountdownMinutes != nil {
				countdown = *req.CountdownMinutes
			}

			if countdown > 0 {
				s.maintenanceMode = false
				s.maintScheduledAt = time.Now().Add(time.Duration(countdown) * time.Minute)
				s.maintTimer = time.AfterFunc(time.Duration(countdown)*time.Minute, func() {
					s.maintMutex.Lock()
					s.maintenanceMode = true
					s.maintEndTime = time.Now().Add(time.Duration(req.Duration) * time.Minute)
					s.maintScheduledAt = time.Time{}
					s.maintTimer = nil
					s.maintMutex.Unlock()

					s.BroadcastMaintenance("enable", req.Duration, req.Reason)

					// Kick standard tunnels
					leases := s.registry.ListLeases()
					for _, lease := range leases {
						isLeaseAdmin := false
						if s.db != nil {
							if u, err := s.db.GetUserByEmail(lease.UserID); err == nil && u != nil {
								if u.Role == "admin" || u.Role == "owner" {
									isLeaseAdmin = true
								}
							}
						}
						if !isLeaseAdmin && s.cfg.Owner.UserID != "" && strings.EqualFold(lease.UserID, s.cfg.Owner.UserID) {
							isLeaseAdmin = true
						}
						if !isLeaseAdmin {
							s.registry.KickLease(lease.SubdomainPrefix)
						}
					}
					slog.Info("[Server] Scheduled Soft Maintenance countdown hit 0. Soft Maintenance Mode is now ACTIVE.")
					s.goTracked(s.BroadcastTelemetry)
				})

				action = "system.maintenance_scheduled"
				desc = fmt.Sprintf("Admin scheduled soft maintenance in %d minutes: %s (%s)", countdown, req.Action, req.Reason)
			} else {
				s.maintenanceMode = true
				s.maintEndTime = time.Now().Add(time.Duration(req.Duration) * time.Minute)
				s.maintScheduledAt = time.Time{}
				s.BroadcastMaintenance("enable", req.Duration, req.Reason)

				// Kick standard tunnels
				leases := s.registry.ListLeases()
				for _, lease := range leases {
					isLeaseAdmin := false
					if s.db != nil {
						if u, err := s.db.GetUserByEmail(lease.UserID); err == nil && u != nil {
							if u.Role == "admin" || u.Role == "owner" {
								isLeaseAdmin = true
							}
						}
					}
					if !isLeaseAdmin && s.cfg.Owner.UserID != "" && strings.EqualFold(lease.UserID, s.cfg.Owner.UserID) {
						isLeaseAdmin = true
					}
					if !isLeaseAdmin {
						s.registry.KickLease(lease.SubdomainPrefix)
					}
				}

				action = "system.maintenance_enabled"
				desc = fmt.Sprintf("Admin enabled soft maintenance mode immediate: %s (%s)", req.Action, req.Reason)
			}
		}
	} else {
		// Deactivate
		s.maintenanceMode = false
		s.maintScheduledAt = time.Time{}
		s.BroadcastMaintenance("disable", 0, "")
		s.maintEndTime = time.Time{}
		s.maintAction = ""
		s.maintReason = ""
		s.maintDuration = 0

		if req.IronCurtain {
			s.nginxManager.Disable()
		}
	}

	s.writeAudit(actor, action, "system", "all", desc, r)

	maintStr := "false"
	if s.maintenanceMode {
		maintStr = "true"
	} else if !s.maintScheduledAt.IsZero() && time.Now().Before(s.maintScheduledAt) {
		maintStr = "pending"
	}

	hardActive := s.nginxManager.IsActive()

	s.goTracked(s.BroadcastTelemetry)

	respondJSON(w, http.StatusOK, map[string]interface{}{
		"status":           "ok",
		"maintenance_mode": maintStr,
		"iron_curtain":     hardActive,
	})
}

func (s *Server) handleVisitorMaintenancePage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusServiceUnavailable)

	var htmlBytes []byte
	var err error
	useCustom := false

	if s.db != nil {
		if customPath, errPath := s.db.GetAdminSetting("maintenance_page_path"); errPath == nil && customPath != "" {
			if b, errRead := os.ReadFile(customPath); errRead == nil {
				htmlBytes = b
				useCustom = true
			} else {
				slog.Error(fmt.Sprintf("[Server] Failed to read custom maintenance page %s: %v", customPath, errRead))
			}
		}
	}

	if !useCustom {
		htmlBytes, err = staticFS.ReadFile("static/maintenance.html")
		if err != nil {
			if _, err := w.Write([]byte(`<h1>Scheduled Maintenance</h1><p>The gateway is undergoing administrative updates.</p>`)); err != nil {
				log.Printf("[Warning] Failed to write response: %v", err)
			}
			return
		}
	}

	htmlContent := string(htmlBytes)
	s.maintMutex.RLock()
	action := s.maintAction
	reason := s.maintReason
	duration := s.maintDuration
	endTime := s.maintEndTime
	s.maintMutex.RUnlock()

	if action == "" {
		action = "Server Upgrade"
	}
	if reason == "" {
		reason = "System upgrade and maintenance"
	}
	durationStr := fmt.Sprintf("%d minutes", duration)
	if duration >= 60 {
		durationStr = fmt.Sprintf("%d hour(s)", (duration+59)/60)
	}

	htmlContent = strings.ReplaceAll(htmlContent, "__ACTION__", action)
	htmlContent = strings.ReplaceAll(htmlContent, "__REASON__", reason)
	htmlContent = strings.ReplaceAll(htmlContent, "__DURATION__", durationStr)

	epochSecs := endTime.Unix()
	if endTime.IsZero() {
		epochSecs = time.Now().Unix()
	}
	htmlContent = strings.ReplaceAll(htmlContent, "__END_TIME__", strconv.FormatInt(epochSecs, 10))

	finalBytes := s.injectBaseTag([]byte(htmlContent), r)
	if _, err := w.Write(finalBytes); err != nil {
		log.Printf("[Warning] Failed to write response: %v", err)
	}
}

func (s *Server) handleAdminGetUser(w http.ResponseWriter, r *http.Request, actor string) {
	if s.db == nil {
		http.Error(w, `{"error":"Database not configured"}`, http.StatusNotImplemented)
		return
	}
	key, err := url.PathUnescape(strings.TrimPrefix(r.URL.Path, "/api/admin/users/"))
	if err != nil {
		http.Error(w, `{"error":"Invalid user"}`, http.StatusBadRequest)
		return
	}

	user, err := adminTargetUser(s.db, key)
	if err != nil {
		if err == db.ErrNotFound {
			http.Error(w, `{"error":"User not found"}`, http.StatusNotFound)
		} else {
			http.Error(w, `{"error":"Failed to get user"}`, http.StatusInternalServerError)
		}
		return
	}

	if !s.isOwner(actor) {
		if strings.EqualFold(user.Email, s.cfg.Owner.UserID) || user.Role == "owner" || (user.Role == "admin" && !strings.EqualFold(user.Email, actor)) {
			http.Error(w, `{"error":"Forbidden: Cannot view this user"}`, http.StatusForbidden)
			return
		}
	}

	pats, err := s.db.ListPATs(user.ID)
	if err != nil {
		http.Error(w, `{"error":"Failed to get PATs"}`, http.StatusInternalServerError)
		return
	}

	resp := struct {
		User *db.User                  `json:"user"`
		PATs []*db.PersonalAccessToken `json:"pats"`
	}{
		User: user,
		PATs: pats,
	}
	_ = json.NewEncoder(w).Encode(resp) //nolint:errcheck
}

func (s *Server) handleAdminPatchUser(w http.ResponseWriter, r *http.Request, actor, actorRole string) {
	if s.db == nil {
		http.Error(w, `{"error":"Database not configured"}`, http.StatusNotImplemented)
		return
	}
	key, err := url.PathUnescape(strings.TrimPrefix(r.URL.Path, "/api/admin/users/"))
	if err != nil {
		http.Error(w, `{"error":"Invalid user"}`, http.StatusBadRequest)
		return
	}

	var req struct {
		Role             *string `json:"role"`
		Status           *string `json:"status"`
		ResetMFA         *bool   `json:"reset_mfa"`
		RateLimit        *int    `json:"rate_limit"`
		MaxReservations  *int    `json:"max_reservations"`
		MaxCustomDomains *int    `json:"max_custom_domains"`
		MaxTunnels       *int    `json:"max_tunnels"`
		PreferredDomain  *string `json:"preferred_domain"`
		// BandwidthQuotaBytes is the per-user override, the most specific of the three
		// levels and the escape hatch for a genuine need (#1959). A pointer so that
		// "not supplied" and "set to 0" stay distinguishable: 0 means unlimited for
		// this user, which is not the same request as leaving the field alone.
		BandwidthQuotaBytes *int64 `json:"bandwidth_quota_bytes"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"Invalid request body"}`, http.StatusBadRequest)
		return
	}

	user, err := adminTargetUser(s.db, key)
	if err != nil {
		if err == db.ErrNotFound {
			http.Error(w, `{"error":"User not found"}`, http.StatusNotFound)
		} else {
			http.Error(w, `{"error":"Failed to get user"}`, http.StatusInternalServerError)
		}
		return
	}

	if !s.isOwner(actor) {
		if strings.EqualFold(user.Email, s.cfg.Owner.UserID) || user.Role == "owner" || user.Role == "admin" || strings.EqualFold(user.Email, actor) {
			http.Error(w, `{"error":"Forbidden: Cannot modify this user"}`, http.StatusForbidden)
			return
		}
	} else if strings.EqualFold(user.Email, s.cfg.Owner.UserID) || user.Role == "owner" {
		http.Error(w, `{"error":"Forbidden: Cannot modify owner account status"}`, http.StatusForbidden)
		return
	}

	details := make(map[string]interface{})

	if req.Role != nil {
		if actorRole != "owner" {
			http.Error(w, `{"error":"Only the Owner can change user roles"}`, http.StatusForbidden)
			return
		}
		if *req.Role == "user" && user.Role == "admin" {
			// Check if this is the last admin
			count, err := s.db.CountAdmins()
			if err != nil {
				http.Error(w, `{"error":"Failed to verify admin count"}`, http.StatusInternalServerError)
				return
			}
			if count <= 1 {
				http.Error(w, `{"error":"Cannot demote the last admin"}`, http.StatusConflict)
				return
			}
		}
		details["role_before"] = user.Role
		details["role_after"] = *req.Role
		user.Role = *req.Role
	}

	if req.Status != nil {
		// Validated, unlike every other write to this field before #1872.
		//
		// The consequence was not merely an odd value in a column. approveOnSSOSignIn refuses
		// exactly one status -- `if user.Status == statusRejected` -- and auto-approves everything
		// else. So a rejection written as "Rejected", or mistyped, produced a row that looked
		// rejected in the portal and in the audit log, and was then silently APPROVED on the
		// user's next SSO sign-in. A security control that reports success and does nothing.
		//
		// Rejected rather than normalised on purpose. Silently accepting "Rejected" and storing
		// "rejected" would hide that the caller was wrong, and the next caller would be a script
		// that keeps being wrong. The error names the accepted values so the fix is obvious.
		if !db.IsValidUserStatus(*req.Status) {
			http.Error(w, fmt.Sprintf(
				`{"error":"Invalid status %q. Valid values are: %s"}`,
				*req.Status, db.UserStatusList(),
			), http.StatusBadRequest)
			return
		}
		// Converted ONCE, here, and only after IsValidUserStatus has accepted it. This is the
		// boundary between an untrusted string off the wire and the typed vocabulary the rest
		// of the package uses (#1881) -- every other assignment is a constant, so this is the
		// only place a conversion is needed at all.
		requested := db.UserStatus(*req.Status)
		details["status_before"] = user.Status
		details["status_after"] = requested
		user.Status = requested
	}

	if req.ResetMFA != nil && *req.ResetMFA {
		details["mfa_reset"] = true
		user.TOTPSecret = ""
		user.TOTPEnabled = false
	}

	if req.RateLimit != nil {
		if *req.RateLimit < 0 {
			http.Error(w, `{"error":"Rate limit cannot be negative"}`, http.StatusBadRequest)
			return
		}
		details["rate_limit_before"] = user.RateLimit
		details["rate_limit_after"] = *req.RateLimit
		user.RateLimit = *req.RateLimit
	}

	if req.MaxReservations != nil {
		details["max_reservations_before"] = user.MaxReservations
		details["max_reservations_after"] = *req.MaxReservations
		user.MaxReservations = req.MaxReservations
	}

	if req.MaxCustomDomains != nil {
		details["max_custom_domains_before"] = user.MaxCustomDomains
		details["max_custom_domains_after"] = *req.MaxCustomDomains
		user.MaxCustomDomains = req.MaxCustomDomains
	}

	if req.MaxTunnels != nil {
		details["max_tunnels_before"] = user.MaxTunnels
		details["max_tunnels_after"] = *req.MaxTunnels
		user.MaxTunnels = req.MaxTunnels
	}

	if req.BandwidthQuotaBytes != nil {
		if *req.BandwidthQuotaBytes < 0 {
			http.Error(w, `{"error":"Bandwidth quota cannot be negative"}`, http.StatusBadRequest)
			return
		}
		details["bandwidth_quota_bytes_before"] = user.BandwidthQuotaBytes
		details["bandwidth_quota_bytes_after"] = *req.BandwidthQuotaBytes
		user.BandwidthQuotaBytes = req.BandwidthQuotaBytes
	}

	if req.PreferredDomain != nil {
		details["preferred_domain_before"] = user.PreferredDomain
		details["preferred_domain_after"] = *req.PreferredDomain
		user.PreferredDomain = *req.PreferredDomain
	}

	if err := s.db.UpdateUser(user); err != nil {
		http.Error(w, `{"error":"Failed to update user"}`, http.StatusInternalServerError)
		return
	}

	// Re-evaluate immediately rather than on the next tick (#1959). Raising a throttled
	// user's allowance is done BECAUSE they are mid-demo and stuck; waiting up to a sweep
	// interval for the throttle to lift would make the escape hatch feel broken. Tracked,
	// because it reads the database and Stop must be able to wait for it (#1833).
	if req.BandwidthQuotaBytes != nil {
		s.goTracked(func() { s.sweepBandwidthQuotas(time.Now()) })
	}

	// Send status update/revocation email notification if configured
	if req.Status != nil && s.notifications != nil && s.notifications.Sender() != nil {
		subject := s.GetTranslation(user.LanguagePreference, "access_suspended_subject")
		greetingName := user.FirstName
		if greetingName == "" {
			greetingName = "there"
		}

		if db.UserStatus(*req.Status) == db.UserStatusRevoked {
			body := fmt.Sprintf(`Hi %s,<br/><br/>
Your access permissions on Liferay Tunnel have been <strong>suspended</strong> by an administrator.<br/><br/>
All your active tunnel connections have been closed, and you will no longer be able to establish connections or access the portal.<br/><br/>
If you believe this is in error, please contact your administrator.<br/><br/>
Best regards,<br/>
Liferay Tunnel Team`, html.EscapeString(greetingName))

			plainBody := fmt.Sprintf("Hi %s,\n\nYour access on Liferay Tunnel has been suspended by an administrator.\n\nBest regards,\nLiferay Tunnel Team", greetingName)
			// This is the notice that explains why every tunnel a user has just stopped. Losing
			// it silently leaves them debugging a network fault that is actually an
			// administrative decision, so the failure has to be recorded (#1732).
			s.sendNotificationAsync(notifyAccessSuspended, user.Email, subject, body, plainBody)
		}
	}

	// Send role update email notification if configured and user has not unsubscribed
	if req.Role != nil && s.notifications != nil && s.notifications.Sender() != nil && user.NotificationPrefs != "disabled" {
		subject := s.GetTranslation(user.LanguagePreference, "role_updated_subject")
		greetingName := user.FirstName
		if greetingName == "" {
			greetingName = "there"
		}

		unsubToken := s.GenerateUnsubscribeToken(user.Email)
		unsubLink := fmt.Sprintf("https://%s/api/unsubscribe?token=%s", r.Host, unsubToken)

		var body string
		if *req.Role == "admin" {
			body = fmt.Sprintf(`Hi %s,<br/><br/>
Your account role has been updated on Liferay Tunnel. You have been <strong>promoted to an Administrator</strong>.<br/><br/>
You can now access administrative options on the dashboard, including managing user registrations, viewing system-wide audit logs, managing IP blacklists, scheduling maintenance modes, and broadcasting custom targeted messages to active developers.<br/><br/>
Best regards,<br/>
Liferay Tunnel Team<br/><br/>
<hr style="border:0;border-top:1px solid #eee;margin:20px 0;"/>
<p style="font-size:11px;color:#999;">You received this email because your account role was updated by an administrator. If you wish to opt-out of optional notifications, you can <a href="%s">unsubscribe with one click</a>.</p>`, html.EscapeString(greetingName), unsubLink)
		} else {
			body = fmt.Sprintf(`Hi %s,<br/><br/>
Your account role has been updated on Liferay Tunnel. Your role has been set to <strong>User</strong>.<br/><br/>
You can continue to create and manage personal access tokens and connect tunnels cleanly from your client CLI.<br/><br/>
Best regards,<br/>
Liferay Tunnel Team<br/><br/>
<hr style="border:0;border-top:1px solid #eee;margin:20px 0;"/>
<p style="font-size:11px;color:#999;">You received this email because your account role was updated by an administrator. If you wish to opt-out of optional notifications, you can <a href="%s">unsubscribe with one click</a>.</p>`, html.EscapeString(greetingName), unsubLink)
		}

		plainBody := fmt.Sprintf("Hi %s,\n\nYour account role has been updated on Liferay Tunnel to: %s.\n\nUnsubscribe from optional emails here: %s\n\nBest regards,\nLiferay Tunnel Team", greetingName, *req.Role, unsubLink)
		s.sendNotificationAsync(notifyRoleChanged, user.Email, subject, body, plainBody)
	}

	detailsBytes, _ := json.Marshal(details)
	action := "user.updated"
	if req.Role != nil {
		action = "user.role_changed"
	} else if req.Status != nil {
		action = "user.status_changed"
	} else if req.ResetMFA != nil && *req.ResetMFA {
		action = "user.mfa_reset"
	}
	s.writeAudit(actor, action, "user", user.Email, string(detailsBytes), r)

	_ = json.NewEncoder(w).Encode(user) //nolint:errcheck
}

func (s *Server) handleAdminListTokens(w http.ResponseWriter, r *http.Request, actor string) {
	if s.db == nil {
		http.Error(w, `{"error":"Database not configured"}`, http.StatusNotImplemented)
		return
	}
	pats, err := s.db.ListAllPATs()
	if err != nil {
		http.Error(w, `{"error":"Failed to list tokens"}`, http.StatusInternalServerError)
		return
	}
	_ = json.NewEncoder(w).Encode(pats) //nolint:errcheck
}

func (s *Server) handleAdminDeleteToken(w http.ResponseWriter, r *http.Request, actor string) {
	if s.db == nil {
		http.Error(w, `{"error":"Database not configured"}`, http.StatusNotImplemented)
		return
	}
	patIDStr := strings.TrimPrefix(r.URL.Path, "/api/admin/tokens/")
	patID, err := strconv.ParseInt(patIDStr, 10, 64)
	if err != nil {
		http.Error(w, `{"error":"Invalid token ID"}`, http.StatusBadRequest)
		return
	}

	if err := s.db.RevokePAT(patID); err != nil {
		if err == db.ErrNotFound {
			// Idempotent delete
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "success"}) //nolint:errcheck
			return
		}
		http.Error(w, `{"error":"Failed to revoke token"}`, http.StatusInternalServerError)
		return
	}

	s.writeAudit(actor, "token.revoked", "token", patIDStr, "", r)
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "success"}) //nolint:errcheck
}

func (s *Server) handleAdminExtendToken(w http.ResponseWriter, r *http.Request, actor string) {
	if s.db == nil {
		http.Error(w, `{"error":"Database not configured"}`, http.StatusNotImplemented)
		return
	}

	suffix := strings.TrimPrefix(r.URL.Path, "/api/admin/tokens/")
	parts := strings.Split(suffix, "/")
	if len(parts) == 0 {
		http.Error(w, `{"error":"Invalid token ID"}`, http.StatusBadRequest)
		return
	}
	patID, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		http.Error(w, `{"error":"Invalid token ID"}`, http.StatusBadRequest)
		return
	}

	var req struct {
		Days int `json:"days"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"Invalid request"}`, http.StatusBadRequest)
		return
	}

	// days == 0 means "never" here, which makes this the second door to a permanent token and
	// the reason resolvePATExpiry is shared rather than inlined at the create path (#2264).
	// An admin is subject to the operator's policy: under `disabled` this gateway grants
	// permanence by no route, admin routes included.
	//
	// resolveAdminGrantedExpiry, not resolvePATExpiry: an ADMIN saying "never" under
	// `approval` IS the approval, so it grants. Running an admin through the holder's resolver
	// silently handed them 30 days and raised no request, while the same admin answering the
	// same intent through the permanence queue got true permanence -- two admin routes, two
	// answers, neither reported (#2267 review).
	expiresAt, perr := resolveAdminGrantedExpiry(s.cfg.NeverExpiresTokens(), req.Days, time.Now())
	if perr != nil {
		respondWithError(w, perr)
		return
	}

	if err := s.db.UpdatePATExpiry(patID, expiresAt); err != nil {
		if err == db.ErrNotFound {
			http.Error(w, `{"error":"Token not found"}`, http.StatusNotFound)
			return
		}
		http.Error(w, `{"error":"Failed to extend token"}`, http.StatusInternalServerError)
		return
	}

	s.writeAudit(actor, "token.extended", "token", strconv.FormatInt(patID, 10), fmt.Sprintf("Extended by %d days (permanent if 0)", req.Days), r)

	// A permanent extension IS a grant, so a pending request is answered rather than orphaned
	// in the queue (#2316). Owner's decision; see ResolvePermanenceAfterAdminGrant for what the
	// alternative cost.
	if resolved := s.portalService.ResolvePermanenceAfterAdminGrant(patID, actor, s.clientIP(r)); resolved != nil {
		s.sendTokenPermanenceDecisionEmail(r, resolved, true)
	}

	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "success"}) //nolint:errcheck
}

func (s *Server) handleAdminListLeases(w http.ResponseWriter, r *http.Request, actor string) {
	leases := s.registry.ListLeases()

	s.edgeLeasesMu.Lock()
	for _, userLeasesList := range s.edgeLeases {
		for _, el := range userLeasesList {
			leases = append(leases, &TunnelLease{
				UserID:          el.UserID,
				SubdomainPrefix: el.Subdomain,
				FullHost:        el.FullHost,
				LocalPort:       el.LocalPort,
				ClientIP:        el.ClientIP,
				RateLimit:       el.RateLimit,
				Status:          "up",
				BytesIn:         el.BytesIn,
				BytesOut:        el.BytesOut,
				CreatedAt:       el.CreatedAt,
				NodeID:          el.NodeID,
			})
		}
	}
	s.edgeLeasesMu.Unlock()

	_ = json.NewEncoder(w).Encode(leases) //nolint:errcheck
}

// handleAdminExportLeases streams active leases as CSV.
func (s *Server) handleAdminExportLeases(w http.ResponseWriter, r *http.Request, actor string) {
	leases := s.registry.ListLeases()

	s.edgeLeasesMu.Lock()
	for _, userLeasesList := range s.edgeLeases {
		for _, el := range userLeasesList {
			leases = append(leases, &TunnelLease{
				UserID:          el.UserID,
				SubdomainPrefix: el.Subdomain,
				FullHost:        el.FullHost,
				LocalPort:       el.LocalPort,
				ClientIP:        el.ClientIP,
				RateLimit:       el.RateLimit,
				Status:          "up",
				BytesIn:         el.BytesIn,
				BytesOut:        el.BytesOut,
				CreatedAt:       el.CreatedAt,
				NodeID:          el.NodeID,
			})
		}
	}
	s.edgeLeasesMu.Unlock()

	w.Header().Set("Content-Type", "text/csv")
	w.Header().Set("Content-Disposition", "attachment;filename=active_subdomains.csv")

	writer := csv.NewWriter(w)
	_ = writer.Write([]string{"Subdomain", "Target Host", "Node", "Client IP", "Bytes In", "Bytes Out", "Connected At"}) //nolint:errcheck

	for _, l := range leases {
		_ = writer.Write([]string{ //nolint:errcheck
			l.SubdomainPrefix,
			l.FullHost,
			l.NodeID,
			l.ClientIP,
			strconv.FormatUint(l.BytesIn, 10),
			strconv.FormatUint(l.BytesOut, 10),
			l.CreatedAt.Format(time.RFC3339),
		})
	}
	writer.Flush()
}

func (s *Server) handleAdminKickLease(w http.ResponseWriter, r *http.Request, actor string) {
	subdomain, err := url.PathUnescape(strings.TrimPrefix(r.URL.Path, "/api/admin/leases/"))
	if err != nil {
		http.Error(w, `{"error":"Invalid lease subdomain"}`, http.StatusBadRequest)
		return
	}

	// 1. Check if the lease is hosted on an Edge server
	var targetEdgeLease *EdgeLease
	s.edgeLeasesMu.Lock()
	for _, userLeasesList := range s.edgeLeases {
		for _, el := range userLeasesList {
			if el.Subdomain == subdomain {
				targetEdgeLease = &el
				break
			}
		}
		if targetEdgeLease != nil {
			break
		}
	}
	s.edgeLeasesMu.Unlock()

	if targetEdgeLease != nil {
		// Found on Edge node! Look up node config to get the token hash
		var nodeHash string
		var nodeURL string
		for _, node := range s.edgeNodes() {
			if node.ID == targetEdgeLease.NodeID {
				nodeHash = node.TokenHash
				nodeURL = strings.TrimSuffix(node.URL, "/")
				break
			}
		}

		if nodeHash == "" {
			respondJSON(w, http.StatusInternalServerError, map[string]string{"error": "Edge node config not found"})
			return
		}

		// Send proxy kick request to Edge server
		if s.sendEdgeWSKick(targetEdgeLease.NodeID, subdomain) {
			s.writeAudit(actor, "lease.kicked", "lease", subdomain, "Proxied kick to edge server via WebSocket: "+targetEdgeLease.NodeID, r)
			respondJSON(w, http.StatusOK, map[string]string{"status": "success"})
			return
		}

		// The node's configured URL, not one reconstructed from the lease host. Stripping the
		// subdomain off FullHost only ever worked because a lease host carried the region
		// (peters.in.lfr-demo.se -> in.lfr-demo.se); once hosts are issued at the apex (#1285)
		// the same arithmetic yields lfr-demo.se, which is central, so the kick would go to
		// the wrong node -- or with a custom domain, to somebody else's server entirely.
		kickBase := nodeURL
		if kickBase == "" {
			edgeBaseDomain := strings.TrimPrefix(targetEdgeLease.FullHost, targetEdgeLease.Subdomain+".")
			scheme := "https"
			if strings.HasPrefix(edgeBaseDomain, "127.0.0.1") || strings.HasPrefix(edgeBaseDomain, "localhost") {
				scheme = "http"
			}
			kickBase = scheme + "://" + edgeBaseDomain
		}

		client := &http.Client{Timeout: 5 * time.Second}
		payload, _ := json.Marshal(map[string]string{"subdomain": subdomain})
		proxyReq, err := http.NewRequest("POST", kickBase+"/api/internal/edge-kick", bytes.NewReader(payload))
		if err != nil {
			respondJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to create proxy kick request"})
			return
		}
		proxyReq.Header.Set("Content-Type", "application/json")
		proxyReq.Header.Set("X-Edge-Token-Hash", nodeHash)

		resp, err := client.Do(proxyReq)
		if err != nil {
			respondJSON(w, http.StatusBadGateway, map[string]string{"error": "failed to contact Edge server: " + err.Error()})
			return
		}
		defer resp.Body.Close() //nolint:errcheck

		if resp.StatusCode != http.StatusOK {
			respondJSON(w, resp.StatusCode, map[string]string{"error": "Edge server failed to kick lease"})
			return
		}

		s.writeAudit(actor, "lease.kicked", "lease", subdomain, "Proxied kick to edge server "+targetEdgeLease.NodeID, r)
		respondJSON(w, http.StatusOK, map[string]string{"status": "success"})
		return
	}

	// 2. Otherwise fall back to local registry kick (control plane)
	found := s.registry.KickLease(subdomain)
	if !found {
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "success", "message": "Lease not found or already gone"}) //nolint:errcheck
		return
	}

	s.writeAudit(actor, "lease.kicked", "lease", subdomain, "", r)
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "success"}) //nolint:errcheck
}

// handleAdminOverrideRateLimit handles dynamic rate limit overrides for active tunnel leases.
func (s *Server) handleAdminOverrideRateLimit(w http.ResponseWriter, r *http.Request, actor string) {
	var req struct {
		Host      string `json:"host"`
		RateLimit int    `json:"rate_limit"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"Invalid payload"}`, http.StatusBadRequest)
		return
	}

	if req.Host == "" {
		http.Error(w, `{"error":"Host is required"}`, http.StatusBadRequest)
		return
	}

	if req.RateLimit < 0 {
		http.Error(w, `{"error":"Rate limit cannot be negative"}`, http.StatusBadRequest)
		return
	}

	// On whichever gateway holds the tunnel (#2530): central's registry only has its own.
	if err := s.registry.UpdateLeaseRateLimit(req.Host, req.RateLimit); err != nil {
		el, onEdge := s.findEdgeLease(req.Host)
		if !onEdge {
			respondJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		if !s.sendEdgeControl(el.NodeID, ControlMessage{Type: edgeFrameLeaseRateLimit, FullHost: el.FullHost, RateLimit: req.RateLimit}) {
			respondJSON(w, http.StatusBadGateway, map[string]string{"error": "The gateway serving this tunnel (" + el.NodeID + ") is not reachable right now; nothing was changed."})
			return
		}
		s.updateEdgeLease(req.Host, func(l *EdgeLease) { l.RateLimit = req.RateLimit })
	}

	s.goTracked(s.BroadcastTelemetry)

	// Log audit event
	s.writeAudit(actor, "tunnel.rate_limit_overridden", "subdomain", req.Host, fmt.Sprintf("Overrode rate limit to %d RPS", req.RateLimit), r)

	respondJSON(w, http.StatusOK, map[string]string{"status": "success"})
}

// handleAdminAuditExport sends the Audit Log as CSV: the rows matching the admin's search and
// sort (q, sort, dir), optionally a selection of them by position (rows), optionally anonymised
// (anonymise=1). With no parameters it is every row, as the URL always promised (#2464).
func (s *Server) handleAdminAuditExport(w http.ResponseWriter, r *http.Request, actor string) {
	if s.db == nil {
		http.Error(w, `{"error":"Database not configured"}`, http.StatusNotImplemented)
		return
	}

	exp, status, err := s.auditExportRows(r.URL.Query())
	if err != nil {
		respondJSON(w, status, auditExportError{Error: err.Error(), Total: exp.total})
		return
	}
	anonymise := r.URL.Query().Get("anonymise") == "1" || r.URL.Query().Get("anonymise") == "true"

	// Built in memory first: a failure to anonymise must produce an error, never a partly
	// anonymised file the browser has already started saving.
	var buf bytes.Buffer
	if err := s.writeAuditCSV(&buf, exp.rows, exp.log, anonymise); err != nil {
		slog.Error(fmt.Sprintf("[Server] Audit export failed: %v", err))
		http.Error(w, `{"error":"Failed to build the export"}`, http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/csv")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", auditExportFilename(time.Now(), anonymise)))
	if _, err := w.Write(buf.Bytes()); err != nil {
		slog.Debug(fmt.Sprintf("[Server] Writing the audit export: %v", err))
	}
}

func (s *Server) handleAdminAuditLog(w http.ResponseWriter, r *http.Request, actor string) {
	if s.db == nil {
		http.Error(w, `{"error":"Database not configured"}`, http.StatusNotImplemented)
		return
	}

	filter := db.AuditFilter{
		ActorID:  r.URL.Query().Get("actor"),
		Action:   r.URL.Query().Get("action"),
		TargetID: r.URL.Query().Get("target"),
	}
	if limitStr := r.URL.Query().Get("limit"); limitStr != "" {
		if limit, err := strconv.Atoi(limitStr); err == nil {
			filter.Limit = limit
		}
	}
	if offsetStr := r.URL.Query().Get("offset"); offsetStr != "" {
		if offset, err := strconv.Atoi(offsetStr); err == nil {
			filter.Offset = offset
		}
	}

	entries, err := s.db.ListAuditEntries(filter)
	if err != nil {
		http.Error(w, `{"error":"Failed to list audit entries"}`, http.StatusInternalServerError)
		return
	}
	_ = json.NewEncoder(w).Encode(entries) //nolint:errcheck
}

// BackupInfo describes a single backup file available for restore.
type BackupInfo struct {
	Filename  string    `json:"filename"`
	SizeBytes int64     `json:"size_bytes"`
	CreatedAt time.Time `json:"created_at"`
}

// handleAdminListBackups returns a JSON list of available backup files.
func (s *Server) handleAdminListBackups(w http.ResponseWriter, r *http.Request, actor string) {
	if s.db == nil {
		http.Error(w, `{"error":"Database not configured"}`, http.StatusNotImplemented)
		return
	}

	backupsDir := filepath.Join(filepath.Dir(s.cfg.DBPath), "backups")
	entries, err := os.ReadDir(backupsDir)
	if err != nil {
		if os.IsNotExist(err) {
			// No backups yet — return empty list, not an error
			w.Header().Set("Content-Type", "application/json")
			if _, err := w.Write([]byte("[]")); err != nil {
				log.Printf("[Warning] Failed to write response: %v", err)
			}
			return
		}
		http.Error(w, `{"error":"Failed to read backups directory"}`, http.StatusInternalServerError)
		return
	}

	var backups []BackupInfo
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		backups = append(backups, BackupInfo{
			Filename:  entry.Name(),
			SizeBytes: info.Size(),
			CreatedAt: info.ModTime().UTC(),
		})
	}
	// Newest first
	for i, j := 0, len(backups)-1; i < j; i, j = i+1, j-1 {
		backups[i], backups[j] = backups[j], backups[i]
	}

	if backups == nil {
		backups = []BackupInfo{}
	}
	respondJSON(w, http.StatusOK, backups)
}

// handleAdminTriggerBackup triggers a manual database backup immediately.
func (s *Server) handleAdminTriggerBackup(w http.ResponseWriter, r *http.Request, actor string) {
	if s.db == nil {
		http.Error(w, `{"error":"Database not configured"}`, http.StatusNotImplemented)
		return
	}
	if err := s.BackupDatabase(); err != nil {
		slog.Info(fmt.Sprintf("[Error] Administrator %s failed to trigger manual database backup: %v", actor, err))
		http.Error(w, `{"error":"Failed to create database backup"}`, http.StatusInternalServerError)
		return
	}
	slog.Info(fmt.Sprintf("[Audit] Administrator %s manually triggered a database backup", actor))
	respondJSON(w, http.StatusOK, map[string]string{"message": "Backup triggered successfully"})
}

// handleAdminDownloadBackup serves the requested database backup file for download.
func (s *Server) handleAdminDownloadBackup(w http.ResponseWriter, r *http.Request, actor string) {
	if s.db == nil {
		http.Error(w, "Database not configured", http.StatusNotImplemented)
		return
	}
	filename := strings.TrimPrefix(r.URL.Path, "/api/admin/backups/download/")
	if filename == "" || strings.Contains(filename, "..") || strings.Contains(filename, "/") {
		http.Error(w, "Invalid backup filename", http.StatusBadRequest)
		return
	}

	backupsDir := filepath.Join(filepath.Dir(s.cfg.DBPath), "backups")
	filePath := filepath.Join(backupsDir, filename)

	// Check if file exists
	if _, err := os.Stat(filePath); os.IsNotExist(err) {
		http.Error(w, "Backup file not found", http.StatusNotFound)
		return
	}

	slog.Info(fmt.Sprintf("[Audit] Administrator %s downloaded database backup: %s", actor, filename))
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%s", filename))
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeFile(w, r, filePath)
}

func (s *Server) handleAdminBlacklist(w http.ResponseWriter, r *http.Request, actor string) {
	if s.db == nil {
		http.Error(w, `{"error":"Database not configured"}`, http.StatusNotImplemented)
		return
	}

	if r.Method == http.MethodGet {
		list, err := s.db.ListBlacklistedIPs()
		if err != nil {
			http.Error(w, `{"error":"Failed to list blacklisted IPs"}`, http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(list) //nolint:errcheck
		return
	}

	if r.Method == http.MethodPost {
		var payload struct {
			IPAddress string `json:"ip_address"`
			Reason    string `json:"reason"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, `{"error":"Invalid payload"}`, http.StatusBadRequest)
			return
		}
		if payload.IPAddress == "" {
			http.Error(w, `{"error":"IP Address is required"}`, http.StatusBadRequest)
			return
		}

		if err := s.db.AddBlacklistIP(payload.IPAddress, payload.Reason); err != nil {
			http.Error(w, `{"error":"Failed to add IP to blacklist"}`, http.StatusInternalServerError)
			return
		}
		// A manual ban does not expire: a person looked at this address and decided. Only the
		// automatic ones lift on their own (#1353).
		s.cacheBan(payload.IPAddress, nil)
		s.BroadcastBlacklistUpdate("add", payload.IPAddress, nil)
		s.writeAudit(actor, "ip.blacklisted", "ip", payload.IPAddress, payload.Reason, r)
		body, _err := s.renderNotificationTemplate("en", "admin_ip_banned.txt", map[string]interface{}{"IP": payload.IPAddress, "Actor": actor})
		_ = _err //nolint:errcheck
		s.sendAdminAlert("alert_notify_blacklist", "LFR Tunnel Alert: IP Banned", body)
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "success"}) //nolint:errcheck
		return
	}

	if r.Method == http.MethodDelete {
		ip := strings.TrimPrefix(r.URL.Path, "/api/admin/blacklist/")
		if ip == "" || ip == "/api/admin/blacklist" {
			http.Error(w, `{"error":"Missing IP address"}`, http.StatusBadRequest)
			return
		}
		if err := s.db.RemoveBlacklistIP(ip); err != nil {
			http.Error(w, `{"error":"Failed to remove IP from blacklist"}`, http.StatusInternalServerError)
			return
		}
		s.blacklist.Delete(ip)
		s.BroadcastBlacklistUpdate("remove", ip, nil)
		s.writeAudit(actor, "ip.unblacklisted", "ip", ip, "", r)
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "success"}) //nolint:errcheck
		return
	}

	http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
}

func (s *Server) handleAdminSettings(w http.ResponseWriter, r *http.Request, actor string) {
	if s.db == nil {
		http.Error(w, `{"error":"Database not configured"}`, http.StatusNotImplemented)
		return
	}

	if r.Method == http.MethodGet {
		// Fetch settings
		// Enumerated from AlertSettings rather than named one by one (#1882). Three of the
		// six keys were missing here, so three alerts could not be switched off at all --
		// and adding a fourth meant remembering this list existed.
		out := map[string]interface{}{
			"owner_email":              s.cfg.Owner.UserID,
			"allowed_email_domains":    s.cfg.AllowedEmailDomains,
			"smtp_host":                s.cfg.SMTPServer.Host,
			"smtp_from":                s.cfg.SMTPServer.FromAddress,
			"admin_notification_email": s.cfg.AdminNotificationEmail,
			// The vocabulary itself, so a portal renders whatever this gateway declares
			// instead of carrying its own copy of the list.
			"alert_settings": AlertSettings,
		}
		s.addGeoProviderSettings(out)
		s.addAlertMethodSettings(out, actor)
		for _, a := range AlertSettings {
			// Both destinations' toggles (#2445).
			for _, key := range []string{a.Key, a.SlackKey} {
				stored, err := s.db.GetAdminSetting(key)
				if err != nil {
					// An unreadable row falls back to the declared default rather than
					// failing the page: the rest of System Settings is still usable, and a
					// toggle showing its default is better than a blank form.
					slog.Warn(fmt.Sprintf("[Settings] Could not read %s: %v", key, err))
					stored = ""
				}
				if alertSettingEnabled(key, stored) {
					out[key] = alertSettingOn
				} else {
					out[key] = alertSettingOff
				}
			}
		}
		_ = json.NewEncoder(w).Encode(out) //nolint:errcheck
		return
	}

	if r.Method == http.MethodPost {
		var payload map[string]string
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, `{"error":"Invalid request payload"}`, http.StatusBadRequest)
			return
		}

		// Accept exactly the declared vocabulary (#1882).
		//
		// This list used to name the same three keys the GET did, so a portal could render all
		// six toggles, POST all six, get "Settings updated" back, and have three of them
		// silently discarded -- the write failing in precisely the way that leaves no trace.
		// An unknown key is now a 400 rather than a shrug, so a typo is visible at the caller
		// instead of looking like a setting that will not stick.
		for key := range payload {
			// The Slack alert method is owner-only and checked against its destination (#2435).
			if key == slackAlertMethodSettingKey {
				if status, msg := s.validateAlertMethodChange(actor, payload[key]); status != 0 {
					http.Error(w, fmt.Sprintf(`{"error":%q}`, msg), status)
					return
				}
				continue
			}
			// The geo-IP vendor is the other non-boolean setting this endpoint accepts
			// (#1995). Validated against geo.SelectableProviders rather than against a
			// list here, so the dropdown cannot offer a value this refuses -- an option
			// that 400s on save is exactly as silent as one that is never offered.
			if key == geoProviderSettingKey {
				if v := payload[key]; v != "" && !geoProviderIsSelectable(v) {
					http.Error(w, fmt.Sprintf(`{"error":"Setting %q must name a supported geo-IP vendor"}`, key), http.StatusBadRequest)
					return
				}
				continue
			}
			if _, known := alertSettingDefault(key); !known {
				http.Error(w, fmt.Sprintf(`{"error":"Unknown setting %q"}`, key), http.StatusBadRequest)
				return
			}
			if v := payload[key]; v != alertSettingOn && v != alertSettingOff {
				http.Error(w, fmt.Sprintf(`{"error":"Setting %q must be \"true\" or \"false\""}`, key), http.StatusBadRequest)
				return
			}
		}
		for key, value := range payload {
			if err := s.db.SetAdminSetting(key, value); err != nil {
				// Reported, not swallowed: the admin is told the save failed rather than
				// seeing a success message over an unchanged row.
				slog.Error(fmt.Sprintf("[Admin] Failed to save setting %s: %v", key, err))
				http.Error(w, `{"error":"Could not save settings"}`, http.StatusInternalServerError)
				return
			}
		}

		// The vendor gets its own audit entry. It decides whose credit this deployment
		// publishes, so "who changed it, and to what" is a licence question rather than a
		// preference one, and folding it into the email-alerts line would lose the value.
		if v, ok := payload[geoProviderSettingKey]; ok {
			detail := "Admin set the geo-IP vendor to " + v
			if v == "" {
				detail = "Admin cleared the geo-IP vendor set in the portal; " +
					"country_db_provider in server-config.yaml applies again, if it is set"
			}
			s.writeAudit(actor, "admin.settings_updated", "system", geoProviderSettingKey, detail, r)
		}
		if v, ok := payload[slackAlertMethodSettingKey]; ok {
			detail := "Owner set admin alerts to reach Slack by " + v
			if v == "" {
				detail = "Owner cleared the Slack alert method set in the portal; admin_alerts.slack.method in " +
					"server-config.yaml applies again"
			}
			s.writeAudit(actor, "admin.settings_updated", "system", slackAlertMethodSettingKey, detail, r)
		}
		s.writeAudit(actor, "admin.settings_updated", "system", "email_alerts", "Admin updated which alerts go to email and Slack", r)
		_ = json.NewEncoder(w).Encode(map[string]string{"message": "Settings updated"}) //nolint:errcheck
		return
	}

	http.Error(w, `{"error":"Method not allowed"}`, http.StatusMethodNotAllowed)
}

func (s *Server) handleAdminTestWebhook(w http.ResponseWriter, r *http.Request, actor string) {
	w.Header().Set("Content-Type", "application/json")

	// 1. Enforce sliding rate limiter per admin user
	s.testLimiterMu.Lock()
	lastTest, exists := s.lastTestTimes[actor]
	if exists && time.Since(lastTest) < 30*time.Second {
		remaining := int(30 - time.Since(lastTest).Seconds())
		if remaining < 1 {
			remaining = 1
		}
		s.testLimiterMu.Unlock()
		w.WriteHeader(http.StatusTooManyRequests)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{ //nolint:errcheck
			"error":       fmt.Sprintf("Rate limit exceeded. Please wait %d seconds before testing again.", remaining),
			"retry_after": remaining,
		})
		return
	}
	s.lastTestTimes[actor] = time.Now()
	s.testLimiterMu.Unlock()

	// 2. Assemble test alert parameters
	timestamp := time.Now().UTC().Format("2006-01-02 15:04:05 UTC")
	version := config.Version

	// 3. Dispatch through the same routes every real alert takes (#2435): the admin inbox, and
	// Slack by whichever integration is chosen. It used to post to the webhook whether or not
	// any real alert went there, so a test could pass on a route nothing used.
	body, err := s.renderNotificationTemplate("en", "admin_test_integration.txt", map[string]interface{}{
		"Actor":     actor,
		"Timestamp": timestamp,
		"Version":   version,
	})
	_ = err //nolint:errcheck
	s.sendAdminAlert("alert_notify_test", "Liferay Tunnel Integration Test", body)
	slackMethod, _ := s.effectiveSlackMethod()

	// 5. Record Audit log
	s.writeAudit(actor, "admin.test_notification_dispatched", "system", "webhook_test", "Admin triggered an integration test notification", r)

	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]string{ //nolint:errcheck
		"status":  "success",
		"message": fmt.Sprintf("Test alert sent to %s; Slack: %s.", s.cfg.AdminNotificationEmail, slackMethodLabel(slackMethod)),
	})
}

// respondJSON is a DRY helper for sending JSON API responses
func respondJSON(w http.ResponseWriter, status int, payload interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate, proxy-revalidate")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Expires", "0")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		slog.Info(fmt.Sprintf("[Server] Failed to encode JSON response: %v", err))
	}
}

type PortalSessionData struct {
	Email                 string
	ExpiresAt             time.Time
	ClientIP              string
	PreviousLoginAt       *time.Time
	KilledPreviousSession bool
	// ViewAsRole is the role the owner is previewing the portal as, or "" normally.
	// Held on the session rather than sent by the client, so the effective role is the
	// server's decision (#1225). A session carrying this is read-only.
	ViewAsRole string
	// CreatedAt is when the session began, used to enforce the absolute lifetime cap (#1679).
	// The database row has always carried this; it is read into memory so the cap can be
	// applied without a query per request. Zero for a session loaded from a row written before
	// this existed, which sameSiteFromStored's caller treats as "no cap knowable".
	CreatedAt time.Time
	// AuthProvider is the SSO provider id that created this session, or "" for any other
	// sign-in. A provider configured with satisfies_mfa meets force_mfa for its sessions
	// (#2482); a magic-link session for the same account does not.
	AuthProvider string
	// NamesFromProvider records that this session's sign-in refreshed the account's first and
	// last name from the identity provider, so the portals show them read-only and PUT /api/me
	// refuses to change them (#2515). Per session: a magic-link session of the same account can
	// still edit them, and a provider that sends no names leaves them editable.
	NamesFromProvider bool
	// PolicyReminderDismissed records that this session clicked "Remind me later" on the
	// policy re-consent gate (#1707).
	//
	// Deliberately NOT persisted to the portal_sessions table, and deliberately not a user
	// preference: it must clear when the session does, so the gate is seen again at the
	// next login. A permanent dismissal would leave the banner applying no pressure at all
	// and make the grace window the only mechanism -- which is the outcome the gate exists
	// to avoid. Being in-memory-only also means a restart re-asks, which errs in the safe
	// direction for a consent prompt.
	PolicyReminderDismissed bool
	// SameSite is the mode the cookie was created with, as a string ("Strict"/"Lax").
	//
	// Recorded because a browser returns a cookie's value and none of its attributes, so
	// re-issuing one -- which sliding expiry requires -- would otherwise have to guess. The
	// three login paths disagree (#1661), so a guess would silently downgrade the admin
	// session from Strict to Lax. Empty means a session created before this existed.
	SameSite string
}

func (s *Server) handleAdminListMagicLinks(w http.ResponseWriter, r *http.Request) {
	if s.db == nil {
		respondJSON(w, http.StatusOK, []interface{}{})
		return
	}
	links, err := s.db.ListMagicLinks()
	if err != nil {
		http.Error(w, `{"error":"Failed to list magic links"}`, http.StatusInternalServerError)
		return
	}
	respondJSON(w, http.StatusOK, links)
}

func (s *Server) handleAdminTargetedMessage(w http.ResponseWriter, r *http.Request, actor string) {
	var req struct {
		UserID  string `json:"user_id"`
		Message string `json:"message"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"Invalid payload"}`, http.StatusBadRequest)
		return
	}

	if req.UserID == "" {
		http.Error(w, `{"error":"user_id is required"}`, http.StatusBadRequest)
		return
	}

	s.targetedMutex.Lock()
	if req.Message == "" {
		delete(s.targetedMessages, req.UserID)
	} else {
		s.targetedMessages[req.UserID] = req.Message
	}
	s.targetedMutex.Unlock()

	s.PushUserTelemetryByID(req.UserID)

	s.writeAudit(actor, "admin.targeted_message", "user", req.UserID, "Admin sent targeted message", r)
	respondJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleDismissMessage(w http.ResponseWriter, r *http.Request) {
	user, err := s.getCurrentUser(r)
	if err != nil {
		http.Error(w, `{"error":"Unauthorized"}`, http.StatusUnauthorized)
		return
	}

	s.targetedMutex.Lock()
	delete(s.targetedMessages, user.ID)
	s.targetedMutex.Unlock()

	s.PushUserTelemetryByID(user.ID)

	respondJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handlePrivacyFallback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)

	lang := s.ResolveLocale(r)
	dir := GetDirection(lang)
	title := s.GetTranslation(lang, "privacy_title")

	// Render dynamic localized Privacy Policy template
	body, err := s.renderEmailTemplate(lang, "privacy.html", map[string]interface{}{
		"Lang":  lang,
		"Dir":   dir,
		"Title": title,
	})
	if err != nil {
		slog.Info(fmt.Sprintf("[Server] Failed to render privacy policy template: %v", err))
		// Hardcoded basic fallback
		if _, err := w.Write([]byte(`<html><body><h1>Privacy Policy</h1><p>Under maintenance.</p></body></html>`)); err != nil {
			log.Printf("[Warning] Failed to write response: %v", err)
		}
		return
	}

	if _, err := w.Write([]byte(body)); err != nil {
		log.Printf("[Warning] Failed to write response: %v", err)
	}
}

func (s *Server) handleCookiesFallback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)

	lang := s.ResolveLocale(r)
	dir := GetDirection(lang)
	title := s.GetTranslation(lang, "cookie_title")

	// Render dynamic localized Cookies Disclosure template
	body, err := s.renderEmailTemplate(lang, "cookies.html", map[string]interface{}{
		"Lang":  lang,
		"Dir":   dir,
		"Title": title,
	})
	if err != nil {
		slog.Info(fmt.Sprintf("[Server] Failed to render cookie disclosure template: %v", err))
		// Hardcoded basic fallback
		if _, err := w.Write([]byte(`<html><body><h1>Cookie Disclosure</h1><p>Under maintenance.</p></body></html>`)); err != nil {
			log.Printf("[Warning] Failed to write response: %v", err)
		}
		return
	}

	if _, err := w.Write([]byte(body)); err != nil {
		log.Printf("[Warning] Failed to write response: %v", err)
	}
}

// renderEmailTemplate loads and compiles the requested localized HTML template.
func (s *Server) renderEmailTemplate(lang, templateName string, data interface{}) (string, error) {
	lang = strings.ToLower(strings.TrimSpace(lang))
	if len(lang) > 2 {
		lang = lang[:2]
	}

	externalDir := "/etc/lfr-tunneld/templates"
	var htmlContent string
	loadedExternal := false

	// 1. Try loading from external directory first (Runtime customization!)
	extPath := filepath.Join(externalDir, lang, templateName)
	if _, err := os.Stat(extPath); err == nil {
		data, err := os.ReadFile(extPath)
		if err == nil {
			htmlContent = string(data)
			loadedExternal = true
		}
	}
	if !loadedExternal && lang != "en" {
		// Try default en external override
		extPathEn := filepath.Join(externalDir, "en", templateName)
		if _, err := os.Stat(extPathEn); err == nil {
			data, err := os.ReadFile(extPathEn)
			if err == nil {
				htmlContent = string(data)
				loadedExternal = true
			}
		}
	}

	// 2. Fall back to Go-embedded assets second
	if !loadedExternal {
		// Try localized embedded template first
		data, err := templatesFS.ReadFile(fmt.Sprintf("templates/%s/%s", lang, templateName))
		if err != nil {
			// Fall back to default English embedded template
			data, err = templatesFS.ReadFile(fmt.Sprintf("templates/en/%s", templateName))
			if err != nil {
				return "", fmt.Errorf("failed to load embedded template %s: %w", templateName, err)
			}
		}
		htmlContent = string(data)
	}

	// 3. Compile and execute using html/template
	t, err := template.New(templateName).Parse(htmlContent)
	if err != nil {
		return "", fmt.Errorf("failed to parse template %s: %w", templateName, err)
	}

	var buf bytes.Buffer
	if err := t.Execute(&buf, data); err != nil {
		return "", fmt.Errorf("failed to execute template %s: %w", templateName, err)
	}

	renderedHTML := buf.String()

	// Append English fallback version at the bottom of non-English transactional emails
	if lang != "en" && templateName != "privacy.html" && templateName != "cookies.html" {
		engHTML, err := s.renderEmailTemplate("en", templateName, data)
		if err == nil && engHTML != "" {
			renderedHTML += `
<br/><br/>
<hr style="border: none; border-top: 1px solid rgba(0,0,0,0.1); margin: 24px 0;" />
<p style="font-size: 11px; color: #8b949e; margin-bottom: 16px; font-family: sans-serif;">[ English Translation / Fallback ]</p>
` + engHTML
		}
	}

	return renderedHTML, nil
}

func (s *Server) renderNotificationTemplate(lang, templateName string, data interface{}) (string, error) {
	lang = strings.ToLower(strings.TrimSpace(lang))
	if len(lang) > 2 {
		lang = lang[:2]
	}

	externalDir := "/etc/lfr-tunneld/templates"
	var textContent string
	loadedExternal := false

	// 1. Try loading from external directory first (Runtime customization!)
	extPath := filepath.Join(externalDir, lang, templateName)
	if _, err := os.Stat(extPath); err == nil {
		data, err := os.ReadFile(extPath)
		if err == nil {
			textContent = string(data)
			loadedExternal = true
		}
	}
	if !loadedExternal && lang != "en" {
		// Try default en external override
		extPathEn := filepath.Join(externalDir, "en", templateName)
		if _, err := os.Stat(extPathEn); err == nil {
			data, err := os.ReadFile(extPathEn)
			if err == nil {
				textContent = string(data)
				loadedExternal = true
			}
		}
	}

	// 2. Fall back to Go-embedded assets second
	if !loadedExternal {
		// Try localized embedded template first
		data, err := templatesFS.ReadFile(fmt.Sprintf("templates/%s/%s", lang, templateName))
		if err != nil {
			// Fall back to default English embedded template
			data, err = templatesFS.ReadFile(fmt.Sprintf("templates/en/%s", templateName))
			if err != nil {
				return "", fmt.Errorf("failed to load embedded template %s: %w", templateName, err)
			}
		}
		textContent = string(data)
	}

	// 3. Compile and execute using text/template
	t, err := texttemplate.New(templateName).Parse(textContent)
	if err != nil {
		return "", fmt.Errorf("failed to parse template %s: %w", templateName, err)
	}

	var buf bytes.Buffer
	if err := t.Execute(&buf, data); err != nil {
		return "", fmt.Errorf("failed to execute template %s: %w", templateName, err)
	}

	return buf.String(), nil
}

var generatorAdjectives = []string{"clever", "dancing", "silent", "flying", "golden", "brave", "swift", "gentle", "happy", "bright", "cool", "smart", "bold", "wild", "ocean", "forest", "mountain", "cloud"}
var generatorNouns = []string{"rabbit", "tiger", "fox", "owl", "hawk", "lion", "bear", "wolf", "deer", "panda", "koala", "otter", "badger", "falcon", "eagle", "dolphin", "whale", "shark"}
var generatorTechAdjectives = []string{"hybrid", "headless", "cloud", "dynamic", "static", "micro", "agile", "secure", "elastic", "native", "client", "custom", "remote", "shared"}
var generatorLiferayNouns = []string{"portal", "tomcat", "extension", "object", "bundle", "theme", "layout", "site", "depot", "asset", "schema", "widget", "module", "service"}
var generatorWords = []string{"apple", "banana", "cherry", "dragon", "falcon", "guitar", "jungle", "monkey", "orange", "potato", "rocket", "shadow", "tomato", "violin", "wizard", "yellow", "zebra"}

func (s *Server) handleVisitorGonePage(w http.ResponseWriter, r *http.Request, host, releaseDate string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusGone)

	htmlBytes, err := staticFS.ReadFile("static/gone.html")
	if err != nil {
		if _, err := w.Write([]byte(`<h1>Subdomain Discontinued</h1><p>The subdomain is in quarantine.</p>`)); err != nil {
			log.Printf("[Warning] Failed to write response: %v", err)
		}
		return
	}

	portalURL := s.getPortalBaseURL(r) + PortalV2Base

	htmlContent := string(htmlBytes)
	htmlContent = strings.ReplaceAll(htmlContent, "{{.Host}}", html.EscapeString(host))
	htmlContent = strings.ReplaceAll(htmlContent, "{{.ReleaseDate}}", html.EscapeString(releaseDate))
	htmlContent = strings.ReplaceAll(htmlContent, "{{.PortalURL}}", html.EscapeString(portalURL))

	finalBytes := s.injectBaseTag([]byte(htmlContent), r)
	if _, err := w.Write(finalBytes); err != nil {
		log.Printf("[Warning] Failed to write response: %v", err)
	}
}

func (s *Server) injectBaseTag(htmlBytes []byte, r *http.Request) []byte {
	baseURL := s.getPortalBaseURL(r)
	baseTag := []byte(fmt.Sprintf("<head>\n    <base href=\"%s/\">", baseURL))
	return bytes.Replace(htmlBytes, []byte("<head>"), baseTag, 1)
}

type EdgeLease struct {
	NodeID    string `json:"node_id"`
	Subdomain string `json:"subdomain_prefix"`
	UserID    string `json:"user_id"`
	FullHost  string `json:"full_host"`
	// ExtraHosts are the tunnel's other hosts on the edge: one per further port (sub-8081) and
	// per further domain. FullHost alone left those with no DNS record and no route, so they
	// reached central through the wildcard and answered 404 (#2648). See Hosts.
	ExtraHosts    []string  `json:"extra_hosts,omitempty"`
	LocalPort     int       `json:"local_port"`
	ClientIP      string    `json:"client_ip"`
	ClientVersion string    `json:"client_version,omitempty"`
	ClientOS      string    `json:"client_os,omitempty"`
	RateLimit     int       `json:"rate_limit"`
	BytesIn       uint64    `json:"bytes_in"`
	BytesOut      uint64    `json:"bytes_out"`
	CreatedAt     time.Time `json:"created_at"`
	// Central's copy of the edge tunnel's launch context (#2150). The lease itself lives on
	// the edge and central never sees it, so without these the portal -- which central
	// serves -- could say how a control-plane tunnel was started and nothing at all about
	// an edge-hosted one.
	//
	// Names only, for the reason spelled out on TunnelLease.
	LaunchFlags     []string          `json:"launch_flags,omitempty"`
	LaunchOverrides map[string]string `json:"launch_overrides,omitempty"`
	// Header NAMES, not the header map. A custom header's value is chosen by the user and
	// routinely IS a credential -- "-header Authorization=Bearer ..." is the obvious case --
	// and this payload goes to every admin, not only the tunnel's owner. Names answer the
	// question the panel exists to answer ("is anything being injected?") without republishing
	// the class of secret #2137 removed from this same feed.
	AddedHeaderNames []string `json:"added_header_names,omitempty"`
}

// Hosts is every public host the edge serves for this tunnel, FullHost first.
func (el EdgeLease) Hosts() []string {
	return append([]string{el.FullHost}, el.ExtraHosts...)
}

// edgeExtraHosts lists the hosts the edge creates for a registration besides fullHost, by the
// same naming as the edge's own Registry.Register (#2648).
func edgeExtraHosts(fullHost, subdomain string, ports []PortMapping, domains []string) []string {
	var extra []string
	for _, h := range leaseHostnames(subdomain, ports, domains) {
		if !strings.EqualFold(h, fullHost) {
			extra = append(extra, h)
		}
	}
	return extra
}

// resolveRemoteRouteForHost finds the target gateway URL and node ID for a host whose lease
// is held by another gateway in the cluster (issue #1249).
func (s *Server) resolveRemoteRouteForHost(host string) (string, string, bool) {
	// If this node is a regional Edge Node:
	if s.cfg.ControlPlaneURL != "" && s.cfg.EdgeToken != "" {
		// Only consider remote routes if the host is under one of our served domains.
		// Internet-facing noise and unrelated scanner hosts must terminate at the edge
		// and not amplify onto the Central control plane (#1319).
		if !s.isServedDomain(host) {
			return "", "", false
		}

		// Check local in-memory routing table for direct routing
		s.remoteRoutesMu.RLock()
		if targetURL, ok := s.remoteRoutes[host]; ok && targetURL != "" {
			s.remoteRoutesMu.RUnlock()
			return targetURL, "remote-edge", true
		}
		s.remoteRoutesMu.RUnlock()

		// Fallback to Control Plane for recognized served domains
		return s.cfg.ControlPlaneURL, "control", true
	}

	// Otherwise, this is the Control Plane. Query the in-memory edge leases table under read lock (#1319).
	s.edgeLeasesMu.RLock()
	defer s.edgeLeasesMu.RUnlock()

	for _, userLeases := range s.edgeLeases {
		for _, el := range userLeases {
			if slices.ContainsFunc(el.Hosts(), func(h string) bool { return strings.EqualFold(h, host) }) {
				nodeID := el.NodeID
				targetURL := s.findEdgeNodeURL(nodeID)
				if targetURL != "" {
					return targetURL, nodeID, true
				}
				s.edgeClientsMu.RLock()
				ip := s.edgeIPs[nodeID]
				s.edgeClientsMu.RUnlock()
				if ip != "" {
					return "http://" + ip, nodeID, true
				}
				if dnsTarget := s.dnsTargetForEdge(nodeID); dnsTarget != "" {
					return "http://" + dnsTarget, nodeID, true
				}
				return "", nodeID, false
			}
		}
	}

	return "", "", false
}

// isServedDomain reports whether the host belongs to one of the configured domains or tunnel_domains.
func (s *Server) isServedDomain(host string) bool {
	host = strings.ToLower(host)
	if hostOnly, _, err := net.SplitHostPort(host); err == nil {
		host = hostOnly
	}

	var allDomains []string
	allDomains = append(allDomains, s.cfg.Domains...)
	allDomains = append(allDomains, s.cfg.TunnelDomains...)

	for _, d := range allDomains {
		d = strings.ToLower(strings.TrimSpace(d))
		if d == "" {
			continue
		}
		if host == d || strings.HasSuffix(host, "."+d) {
			return true
		}
	}
	return false
}

// edgeNodes returns the edge node list currently in force.
//
// Every reader goes through here rather than through cfg.EdgeNodes, because the list is swapped
// wholesale on reload (#1309) and cfg holds only what was on disk at startup.
//
// The returned slice must not be modified: reload replaces the slice rather than editing it in
// place, so a reader holding an older one keeps a consistent view for as long as it needs it.
func (s *Server) edgeNodes() []config.EdgeNodeConfig {
	s.edgeNodesMu.RLock()
	defer s.edgeNodesMu.RUnlock()
	return s.edgeNodesCurrent
}

// normaliseEdgeSchedules drops any statically-declared schedule that would not validate.
//
// Rejected once, when the list is loaded, rather than acted on every health cycle (#1282).
// Dropped rather than fatal: a bad schedule should stop the node being treated as scheduled, not
// stop the gateway serving traffic. Same rules as the provisioner API path (#1250), reusing that
// validation rather than restating it -- edge-sa was once configured to stop at 16:00 and start
// at 15:45, up for fifteen minutes a day, and nothing rejected it.
//
// Shared by startup and reload, so the two cannot come to disagree about what a valid schedule
// is -- the drift that CLAUDE.md and #1412 are both about.
func normaliseEdgeSchedules(nodes []config.EdgeNodeConfig) {
	for i := range nodes {
		sched := nodes[i].Schedule
		if sched == nil {
			continue
		}
		candidate := provisioner.Schedule{
			Enabled:   sched.Enabled,
			StopTime:  sched.StopTime,
			StartTime: sched.StartTime,
			Timezone:  sched.Timezone,
		}
		if err := candidate.Validate(); err != nil {
			slog.Error(fmt.Sprintf("[Server] Ignoring the schedule configured for %s: %v", nodes[i].ID, err))
			nodes[i].Schedule = nil
		}
	}
}

// ReloadEdgeNodes re-reads the config file and swaps in its edge_nodes list.
//
// Withdrawing an edge token used to mean editing server-config.yaml on the control plane and
// restarting lfr-tunneld -- which the edge setup guide warns "briefly interrupts every currently
// active tunnel across every edge node" (#1309). An operator responding to a suspected leak had
// to choose between revoking the credential and keeping the fleet up. This removes the choice.
//
// ONLY edge_nodes is applied HERE. The country database is the one other reloadable key and has
// its own entry point, ReloadGeoDatabase (#1998), so a mistyped path cannot stop a token
// withdrawal landing. Every remaining field keeps its startup value, because the rest of the
// config is wired into listeners, schedulers and the database at construction and cannot be
// swapped underneath them (#1454). A field that appeared to reload but did not would be worse
// than one that plainly does not, so this is deliberately narrow and says so in the log.
//
// A config that fails to parse leaves the running list untouched. The failure mode to avoid is
// an operator with a half-saved file sending SIGHUP and de-authenticating the whole fleet.
func (s *Server) ReloadEdgeNodes(configPath string) error {
	cfg, err := config.LoadServerConfig(configPath)
	if err != nil {
		return fmt.Errorf("keeping the edge nodes already in force: %w", err)
	}

	normaliseEdgeSchedules(cfg.EdgeNodes)

	s.edgeNodesMu.Lock()
	previous := s.edgeNodesCurrent
	s.edgeNodesCurrent = cfg.EdgeNodes
	s.edgeNodesMu.Unlock()

	for _, line := range describeEdgeNodeChanges(previous, cfg.EdgeNodes) {
		slog.Info("[Server] " + line)
	}

	// A reload is a roster change like any other -- adding a node, removing one, or moving
	// one's URL all change what /api/version advertises -- so the edges have to be re-told
	// (#1960). The connect/disconnect broadcasts cannot cover this one: nothing connects or
	// disconnects when an operator edits the file and sends SIGHUP, so without this an edge
	// would keep echoing a fingerprint describing the roster from before the reload until
	// the next unrelated edge event happened to refresh it.
	s.BroadcastNodeSet()
	return nil
}

// reloadNarrowness is the sentence every reload summary ends with: exactly which keys SIGHUP
// applies, stated where the operator is actually looking.
//
// One constant rather than the two near-identical literals it replaced, because the list has
// now grown once (#1998 added the country database to #1309's edge_nodes) and a second copy is
// how one of them comes to be a key out of date -- claiming a narrowness the code no longer has.
// An operator who believes "nothing else is re-read" and edits a third key has been misled by
// the very line meant to stop that.
const reloadNarrowness = "SIGHUP applies edge_nodes (#1309) and country_db_path / " +
	"country_db_provider (#1998), and nothing else; every other config field still needs a " +
	"restart (#1454)."

// describeEdgeNodeChanges reports what a reload did, by node id.
//
// An operator revoking a credential needs to see that it took effect, and "reloaded 4 nodes"
// does not tell them that. It never reports a hash VALUE: the list is credential material, and
// this goes to the journal, which is read and pasted around far more freely than the config file
// it came from.
func describeEdgeNodeChanges(before, after []config.EdgeNodeConfig) []string {
	index := func(nodes []config.EdgeNodeConfig) map[string]config.EdgeNodeConfig {
		m := make(map[string]config.EdgeNodeConfig, len(nodes))
		for _, n := range nodes {
			m[n.ID] = n
		}
		return m
	}
	was, now := index(before), index(after)

	var changes []string
	for _, n := range after {
		prev, existed := was[n.ID]
		if !existed {
			changes = append(changes, fmt.Sprintf("Edge node %q added by reload.", n.ID))
			continue
		}
		if !sameHashSet(prev.AcceptedTokenHashes(), n.AcceptedTokenHashes()) {
			changes = append(changes, fmt.Sprintf(
				"Edge node %q now accepts a different set of token hashes (%d before, %d now); "+
					"any withdrawn token stopped authenticating immediately.",
				n.ID, len(prev.AcceptedTokenHashes()), len(n.AcceptedTokenHashes())))
		}
		if prev.URL != n.URL {
			changes = append(changes, fmt.Sprintf("Edge node %q url is now %q.", n.ID, n.URL))
		}
	}
	for _, n := range before {
		if _, still := now[n.ID]; !still {
			changes = append(changes, fmt.Sprintf(
				"Edge node %q removed by reload; its tokens no longer authenticate.", n.ID))
		}
	}

	if len(changes) == 0 {
		return []string{fmt.Sprintf(
			"Reloaded edge_nodes: no change (%d node(s)). %s", len(after), reloadNarrowness)}
	}
	return append(changes, reloadNarrowness)
}

// sameHashSet compares two hash lists order-independently, so reordering edge_nodes in the file
// is not reported as a credential change.
func sameHashSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := make(map[string]int, len(a))
	for _, v := range a {
		seen[v]++
	}
	for _, v := range b {
		seen[v]--
		if seen[v] < 0 {
			return false
		}
	}
	return true
}

// authorisedEdgeNode resolves an edge token to the node it belongs to (#1308).
//
// Four handlers each hashed the token and looped over cfg.EdgeNodes themselves. Simpler than the
// PAT path -- an edge token has no expiry or revocation to get wrong -- but that is the point: an
// edge token cannot currently be revoked without editing config and restarting (#1309), and four
// copies make adding that harder than it needs to be.
//
// Returns the node, so the two callers that need the ID stop deriving it a second time.
func (s *Server) authorisedEdgeNode(token string) (config.EdgeNodeConfig, bool) {
	if token == "" {
		return config.EdgeNodeConfig{}, false
	}
	hash := sha256.Sum256([]byte(token))
	hashStr := hex.EncodeToString(hash[:])

	for _, node := range s.edgeNodes() {
		// Every accepted hash, not just the current one, so a rotation in progress authenticates
		// on both the old and the new token (#1491).
		for _, accepted := range node.AcceptedTokenHashes() {
			// Constant time: the stored value is a hash rather than a secret, but this runs on a
			// path an unauthenticated caller can drive at will, and there is nothing to gain from
			// letting timing report how much of a guess was right.
			if subtle.ConstantTimeCompare([]byte(accepted), []byte(hashStr)) == 1 {
				return node, true
			}
		}
	}
	return config.EdgeNodeConfig{}, false
}

func (s *Server) findEdgeNodeURL(nodeID string) string {
	for _, node := range s.edgeNodes() {
		if node.ID == nodeID {
			return node.URL
		}
	}
	return ""
}

func (s *Server) handleEdgeRegisterProxy(w http.ResponseWriter, r *http.Request, req RegisterRequest) {
	activeDomains := topRankedDomain(s.getActiveDomainsForRequest(r, nil))
	edgeReqPayload := struct {
		RegisterRequest
		Domains  []string `json:"domains"`
		ClientIP string   `json:"client_ip"`
	}{
		RegisterRequest: req,
		Domains:         activeDomains,
		ClientIP:        s.clientIP(r),
	}

	payloadBytes, err := json.Marshal(edgeReqPayload)
	if err != nil {
		s.respondRegisterResponse(w, http.StatusInternalServerError, r, RegisterResponse{Status: "error", Error: "failed to marshal proxy request"})
		return
	}

	client := &http.Client{Timeout: 5 * time.Second}
	proxyReq, err := http.NewRequest("POST", s.cfg.ControlPlaneURL+"/api/internal/edge-register", bytes.NewReader(payloadBytes))
	if err != nil {
		s.respondRegisterResponse(w, http.StatusInternalServerError, r, RegisterResponse{Status: "error", Error: "failed to create proxy request"})
		return
	}
	proxyReq.Header.Set("Content-Type", "application/json")
	proxyReq.Header.Set("X-Edge-Token", s.cfg.EdgeToken)

	resp, err := client.Do(proxyReq)
	if err != nil {
		s.respondRegisterResponse(w, http.StatusBadGateway, r, RegisterResponse{Status: "error", Error: "control plane connection failed: " + err.Error()})
		return
	}
	defer resp.Body.Close() //nolint:errcheck

	if resp.StatusCode != http.StatusOK {
		var errResp struct {
			Error string `json:"error"`
			// Relayed on the refusal path too (#1707): a client turned away for outstanding
			// consent needs to be told what to accept and where, not merely that it was
			// rejected.
			PolicyConsent *ConsentState `json:"policy_consent"`
			// The same for a version refusal (#1988): without this the client would be told
			// only "403", and would report it as the reservation/quota problem it is not.
			MinVersion *MinVersionState `json:"min_version"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&errResp) //nolint:errcheck
		if errResp.Error == "" {
			errResp.Error = fmt.Sprintf("control plane rejected request with status %d", resp.StatusCode)
		}
		s.respondRegisterResponse(w, resp.StatusCode, r, RegisterResponse{Status: "error", Error: errResp.Error, PolicyConsent: errResp.PolicyConsent, MinVersion: errResp.MinVersion})
		return
	}

	var valResp struct {
		UserID          string `json:"user_id"`
		SubdomainPrefix string `json:"subdomain_prefix"`
		RateLimit       int    `json:"rate_limit"`
		// QuotaState and QuotaRateLimit carry a standing bandwidth-quota throttle
		// (#1959). An edge does no counting -- it has no database -- so this is how a
		// tunnel registering on an edge starts out throttled rather than at full speed
		// until central's next sweep. An older control plane omits both, which decodes
		// as empty and means "no throttle", the previous behaviour.
		QuotaState     string `json:"quota_state"`
		QuotaRateLimit int    `json:"quota_rate_limit"`
		// AccessControls is what this edge is to enforce, keyed by domain. It has no database
		// to read it from, so being told is the only way it can enforce anything at all
		// (#1367). An older control plane omits the field, which decodes as empty -- the
		// previous behaviour, rather than a failure to register.
		AccessControls map[string]struct {
			Passcode     string `json:"passcode"`
			WhitelistIPs string `json:"whitelist_ips"`
			AccessMode   string `json:"access_mode"`
			// The WAF body opt-in (#2691). An older control plane omits it, which decodes as
			// false -- the default, so a mixed fleet errs towards not scanning.
			ScanRequestBodies bool `json:"scan_request_bodies"`
		} `json:"access_controls"`
		// PolicyConsent is this user's consent standing, computed by the control plane
		// (#1707). Relayed to the client unchanged.
		PolicyConsent *ConsentState `json:"policy_consent"`
		// MinVersion is this client's standing against the version floor, also computed by
		// the control plane (#1988) and relayed unchanged.
		MinVersion *MinVersionState `json:"min_version"`
		// TokenExpiresAt and TokenExpiryWarningDays are the client's token expiry and the
		// warning window (#2344). An edge has no database, so it can only relay what central
		// says -- and this struct is where a field central sends is otherwise dropped
		// silently (#2130). An older control plane omits both, which means "no warning".
		TokenExpiresAt         string `json:"token_expires_at"`
		TokenExpiryWarningDays int    `json:"token_expiry_warning_days"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&valResp); err != nil {
		s.respondRegisterResponse(w, http.StatusInternalServerError, r, RegisterResponse{Status: "error", Error: "invalid response from control plane"})
		return
	}

	clientIP := s.clientIP(r)
	sessionToken, remotes, err := s.registry.Register(valResp.UserID, valResp.SubdomainPrefix, req.Ports, activeDomains, valResp.RateLimit, clientIP, req.BasicAuth, req.AddedHeaders)
	if err != nil {
		s.respondRegisterResponse(w, http.StatusConflict, r, RegisterResponse{Status: "error", Error: err.Error()})
		return
	}

	// The edge half of the pair above (#2150). Most of the fleet registers through an edge,
	// so covering only the control plane would leave the portal blank for almost every tunnel.
	s.registry.SetLaunchContextForSession(sessionToken, req.LaunchFlags, req.LaunchOverrides)

	// Enforcement on an edge depends entirely on this: it has no database to fall back on.
	edgeAccess := make(map[string]accessControls, len(valResp.AccessControls))
	for d, ac := range valResp.AccessControls {
		edgeAccess[d] = accessControls{
			Passcode:          ac.Passcode,
			WhitelistIPs:      ac.WhitelistIPs,
			AccessMode:        ac.AccessMode,
			ScanRequestBodies: ac.ScanRequestBodies,
		}
	}
	applyAccessControlsToLeases(s.registry, valResp.SubdomainPrefix, activeDomains, edgeAccess)

	// Applied after Register, not by clamping the limit passed to it, so the lease keeps
	// the limit it was granted as its baseline and a lifted throttle restores to that
	// rather than to the throttled value (#1959).
	if valResp.QuotaState == string(quotaThrottled) && valResp.QuotaRateLimit > 0 {
		applied := s.registry.SetQuotaRateLimitForUser(valResp.UserID, valResp.QuotaRateLimit)
		slog.Warn(fmt.Sprintf("[Edge] Bandwidth quota: %d lease(s) for user %s registered throttled to %d rps", applied, valResp.UserID, valResp.QuotaRateLimit))
	}

	var warning string
	if req.ClientVersion != "" && req.ClientVersion != config.Version {
		warning = fmt.Sprintf("Version mismatch! Server is running %s but client is %s. Please consider upgrading using 'lfr-tunnel -upgrade'", config.Version, req.ClientVersion)
	}

	// Relayed onward to the CLIENT, not only applied to the lease (#2139). #2130 added these
	// to the registration response so the Inspector could show the reservation's real access
	// control -- but this function rebuilds the response from a narrow struct, so the fields
	// central sent were dropped and an edge-served client fell back to its own config file and
	// a hardcoded mode. That is most clients.
	//
	// Nothing new is fetched: edgeAccess is the map this function already built to enforce
	// with. The passcode is MASKED on the way out. Central sends the real hash to an edge
	// deliberately, over the authenticated /api/internal/edge-register, because the edge needs
	// it to verify a passcode (#2125) -- relaying that to a client would be the leak #2135
	// closed on the telemetry path.
	var acMode, acWhitelist, acPasscode string
	if len(activeDomains) > 0 {
		if ac, ok := edgeAccess[activeDomains[0]]; ok {
			acPasscode = MaskPasscode(ac.Passcode)
			acWhitelist = ac.WhitelistIPs
			acMode = ac.AccessMode
		}
	}

	s.respondRegisterResponse(w, http.StatusOK, r, RegisterResponse{
		Status:                 "success",
		SessionToken:           sessionToken,
		SubdomainPrefix:        valResp.SubdomainPrefix,
		Remotes:                remotes,
		Domains:                activeDomains,
		Warning:                warning,
		ServerVersion:          config.Version,
		AccessMode:             acMode,
		WhitelistIPs:           acWhitelist,
		Passcode:               acPasscode,
		PolicyConsent:          valResp.PolicyConsent,
		MinVersion:             valResp.MinVersion,
		TokenExpiresAt:         valResp.TokenExpiresAt,
		TokenExpiryWarningDays: valResp.TokenExpiryWarningDays,
	})
}

func (s *Server) handleEdgeRegister(w http.ResponseWriter, r *http.Request) {
	edgeToken := r.Header.Get("X-Edge-Token")
	if edgeToken == "" {
		respondJSON(w, http.StatusUnauthorized, map[string]string{"error": "missing edge token"})
		return
	}

	node, authorized := s.authorisedEdgeNode(edgeToken)
	edgeNodeID := node.ID

	if !authorized {
		respondJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid edge token"})
		return
	}

	var edgeReq struct {
		RegisterRequest
		Domains  []string `json:"domains"`
		ClientIP string   `json:"client_ip"`
	}

	if err := json.NewDecoder(r.Body).Decode(&edgeReq); err != nil {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON payload"})
		return
	}

	// The same verdicts as handleRegister. The edge relays the status and message unchanged -- not
	// the Retry-After header, which it does not copy.
	user, pat, verdict := s.authenticateToken(edgeReq.AuthToken)
	switch verdict {
	case tokenRefused:
		respondJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	case tokenStoreUnavailable:
		w.Header().Set("Retry-After", strconv.Itoa(tokenStoreUnavailableRetrySeconds))
		respondJSON(w, http.StatusServiceUnavailable, map[string]string{"error": tokenStoreUnavailableMessage})
		return
	}

	var userRec *db.User
	if s.db != nil {
		userRec, _ = s.db.GetUser(user.ID) //nolint:errcheck
	}

	// The same NEW-tunnel refusal as the direct path (#1707). It has to be duplicated
	// here rather than shared: a client registering through an edge node never executes
	// handleRegister's body on the control plane, and the edge itself has no database to
	// evaluate consent with.
	edgeConsent := s.policyConsentState(userRec, true)
	if edgeConsent.Blocking() {
		respondJSON(w, http.StatusForbidden, map[string]interface{}{
			"error":          policyConsentRefusalMessage(edgeConsent),
			"policy_consent": edgeConsent,
		})
		return
	}

	// The same version floor as the direct path (#1988), duplicated here for the same reason
	// consent is: a client registering through an edge node never executes handleRegister's
	// body on the control plane, and the edge itself holds no database to compute a per-user
	// window with. Enforcing only on the direct path would leave every edge region -- which is
	// most of the fleet -- accepting clients the floor is meant to refuse.
	edgeMinVersion := s.minVersionState(userRec, edgeReq.ClientVersion, true)
	if edgeMinVersion.Blocking() {
		respondJSON(w, http.StatusForbidden, map[string]interface{}{
			"error":       minVersionRefusalMessage(edgeMinVersion),
			"min_version": edgeMinVersion,
		})
		return
	}

	// The edge forwards the real client address, so a client that registered against an
	// edge node still lands in the right country bucket (#1152). Without this the whole
	// aggregate would silently be "clients that happened to hit the control plane".
	s.observeGeoLocation(user.ID, edgeReq.ClientIP)

	finalSubdomain := edgeReq.SubdomainPrefix
	requestedRandom := finalSubdomain == "" || finalSubdomain == "random"

	if requestedRandom {
		// The same generation as the direct path, from the same place (#2020). This path used
		// to check only the reservations table, so central could hand an edge a name a live
		// lease already held -- and since #1288/#1295 that is one hostname with two owners and
		// a DNS record deciding between them. Only the refusal's wire format is this path's
		// own, as everywhere else in this handler.
		granted, ok := s.grantRandomSubdomain(edgeReq.Domains, userRec)
		if !ok {
			respondJSON(w, http.StatusInternalServerError, map[string]string{"error": randomSubdomainRefusal})
			return
		}
		finalSubdomain = granted
	} else {
		// The same reservation/quarantine/auto-reserve policy as the direct path, from the
		// same place (#2018). Only the refusal's wire format is this path's own: an edge has
		// no database and relays this JSON to its client verbatim.
		if s.db != nil {
			if refusal := s.applySubdomainReservationPolicy(finalSubdomain, edgeReq.Domains, user, userRec); refusal != nil {
				respondJSON(w, refusal.Status, map[string]string{"error": refusal.Message})
				return
			}
		}
	}

	// The resolved rules are returned to the edge below. An edge is stateless and has no
	// database of its own, so without being told it enforced neither passcode nor IP whitelist
	// on anything it served (#1367). Shared with handleRegister (#2032).
	edgeAccessByDomain := s.resolveAccessControls(finalSubdomain, edgeReq.Domains, user.ID, edgeReq.Passcode, edgeReq.WhitelistIPs)

	effectiveLimit := s.effectiveTunnelRateLimit(edgeReq.RateLimit, userRec)

	// Shared with handleRegister (#2020): the same five lines lived in both handlers.
	s.recordClientVersionAndOS(userRec, edgeReq.ClientVersion, edgeReq.ClientOS)

	// How the client chose its gateway, and the probes it took to choose (#2368). #2020 brought
	// the version across and left these behind, so for every client registering through an edge
	// -- most of the fleet -- the node-placement report's region sources and latency figures
	// were never written. TestBothRegistrationPathsRecordTheSameBookkeeping now fails if any
	// s.record* call in handleRegister is missing here.
	s.recordRegionProbes(userRec, edgeReq.RegionProbes)
	s.recordRegionSource(userRec, edgeReq.RegionSource)

	// The hard stage of the bandwidth quota, decided here because central is the counting
	// authority and the edge has no database to decide from (#1959). The edge relays this
	// error to the client verbatim.
	if refusal := s.quotaRegistrationRefusal(user.ID); refusal != "" {
		respondJSON(w, http.StatusForbidden, map[string]string{"error": refusal})
		return
	}

	s.edgeLeasesMu.Lock()
	activeEdgeCount := len(s.edgeLeases[user.ID])
	s.edgeLeasesMu.Unlock()

	localCount := 0
	isReconnecting := false
	if s.registry != nil {
		leases := s.registry.ListLeases()
		uniqueSubs := make(map[string]bool)
		for _, l := range leases {
			if l.UserID == user.ID {
				uniqueSubs[l.SubdomainPrefix] = true
			}
		}
		localCount = len(uniqueSubs)
		isReconnecting = uniqueSubs[finalSubdomain]
	}

	s.edgeLeasesMu.Lock()
	for _, l := range s.edgeLeases[user.ID] {
		if l.Subdomain == finalSubdomain {
			isReconnecting = true
			break
		}
	}
	s.edgeLeasesMu.Unlock()

	// The same resolution as the direct path, from the same place (#2018). The COUNT above is
	// this path's own and stays so: central has to add s.edgeLeases for tunnels it is not
	// itself serving, which is exactly the part that legitimately differs between the two.
	maxTunnels := s.maxActiveTunnelsFor(user, userRec)

	if maxTunnels > 0 && (activeEdgeCount+localCount) >= maxTunnels && !isReconnecting {
		respondJSON(w, http.StatusForbidden, map[string]string{
			"error": activeTunnelLimitRefusal(maxTunnels),
		})
		return
	}

	s.edgeLeasesMu.Lock()
	if leases, ok := s.edgeLeases[user.ID]; ok {
		var filtered []EdgeLease
		for _, el := range leases {
			if el.Subdomain != finalSubdomain || el.NodeID != edgeNodeID {
				filtered = append(filtered, el)
			}
		}
		s.edgeLeases[user.ID] = filtered
	}

	fullHost := finalSubdomain
	if len(edgeReq.Domains) > 0 {
		fullHost = fmt.Sprintf("%s.%s", finalSubdomain, edgeReq.Domains[0])
	}

	localPort := 0
	if len(edgeReq.Ports) > 0 {
		localPort = edgeReq.Ports[0].LocalPort
	}
	extraHosts := edgeExtraHosts(fullHost, finalSubdomain, edgeReq.Ports, edgeReq.Domains)

	s.edgeLeases[user.ID] = append(s.edgeLeases[user.ID], EdgeLease{
		NodeID:        edgeNodeID,
		Subdomain:     finalSubdomain,
		UserID:        user.ID,
		FullHost:      fullHost,
		ExtraHosts:    extraHosts,
		LocalPort:     localPort,
		ClientIP:      edgeReq.ClientIP,
		ClientVersion: edgeReq.ClientVersion,
		ClientOS:      edgeReq.ClientOS,
		RateLimit:     effectiveLimit,
		BytesIn:       0,
		BytesOut:      0,
		CreatedAt:     time.Now(),

		LaunchFlags:      edgeReq.LaunchFlags,
		LaunchOverrides:  edgeReq.LaunchOverrides,
		AddedHeaderNames: sortedHeaderNames(edgeReq.AddedHeaders),
	})
	s.edgeLeasesMu.Unlock()

	// The one place that knows both the name and the node holding it, which is exactly what
	// the record has to say. Without it an apex-issued host resolves to the control plane via
	// the wildcard, and the control plane holds no lease for it (#1247).
	// Every host, not only the first port's: a later port's host left to the wildcard reached
	// central, which has no route for it (#2648).
	edgeTargetURL := s.findEdgeNodeURL(edgeNodeID)
	if edgeTargetURL == "" {
		edgeTargetURL = "http://" + s.dnsTargetForEdge(edgeNodeID)
	}
	for _, host := range append([]string{fullHost}, extraHosts...) {
		s.publishTunnelDNS(host, s.dnsTargetForEdge(edgeNodeID))
		s.BroadcastRouteUpdate("add", host, edgeTargetURL, edgeNodeID)
	}

	actorEmail := user.Email
	if userRec != nil && userRec.Email != "" {
		actorEmail = userRec.Email
	}
	// The same per-session provenance as the direct path (#2001), and it has to be added
	// here too rather than only in handleRegister: a client registering through an edge node
	// never executes handleRegister's body on the control plane, and the edge has no database
	// to write an audit row with. Most of the fleet registers this way, so covering only the
	// direct path would record a version for almost nobody. The node is the edge that
	// accepted the session -- already named in the sentence, and repeated inside the suffix
	// so one grep answers the question on both paths.
	auditDetails := fmt.Sprintf("Started edge tunnel on node %s for subdomain %s (client IP: %s) %s",
		edgeNodeID, finalSubdomain, edgeReq.ClientIP,
		sessionContextDetail(edgeReq.ClientVersion, edgeReq.ClientOS, edgeNodeID, edgeReq.RegionSource)+
			launchContextDetail(edgeReq.LaunchFlags, edgeReq.LaunchOverrides))
	s.writeAudit(actorEmail, "tunnel.start", "subdomain", finalSubdomain, auditDetails, r)

	// access_controls is keyed by domain, because a reservation is keyed on (subdomain, domain)
	// and the same subdomain can carry different rules on each.
	accessPayload := make(map[string]map[string]any, len(edgeAccessByDomain))
	for d, ac := range edgeAccessByDomain {
		accessPayload[d] = map[string]any{
			"passcode":            ac.Passcode,
			"whitelist_ips":       ac.WhitelistIPs,
			"access_mode":         ac.AccessMode,
			"scan_request_bodies": ac.ScanRequestBodies,
		}
	}

	// The soft stage, carried on the validate response rather than waiting for the next
	// sweep's control frame (#1959). Sending it here closes the window in which a throttled
	// user's fresh tunnel would serve at full speed until central next swept.
	//
	// quota_rate_limit is deliberately separate from rate_limit rather than folded into it:
	// rate_limit is what the lease is GRANTED and what a lifted throttle restores to, so
	// overwriting it here would make the throttle permanent for the life of the lease.
	quotaRate, quotaThrottling := s.quotaRateLimitFor(user.ID)
	quotaStateForEdge := ""
	if quotaThrottling {
		quotaStateForEdge = string(quotaThrottled)
	}

	respondJSON(w, http.StatusOK, map[string]interface{}{
		"user_id":          user.ID,
		"subdomain_prefix": finalSubdomain,
		"rate_limit":       effectiveLimit,
		"quota_state":      quotaStateForEdge,
		"quota_rate_limit": quotaRate,
		"access_controls":  accessPayload,
		// Forwarded so the edge can hand it to the client verbatim (#1707). An edge holds
		// no database, so being told is the only way a client registering there can learn
		// its own consent deadline. An older control plane omits it, which decodes as nil
		// and simply means "no warning to relay".
		"policy_consent": edgeConsent,
		// The same, for the version floor (#1988) -- including during the warning window,
		// which is the only way a client on an edge ever hears about the deadline before it
		// bites.
		"min_version": edgeMinVersion,
		// Relayed by the edge to the client (#2344), for the same reason as the two above: an
		// edge has no database to read a token's expiry from.
		"token_expires_at":          tokenExpiresAt(pat),
		"token_expiry_warning_days": s.tokenExpiryWarningDays(),
	})
}

// partitionEdgeLeasesForDeregister splits a user's edge leases into those that survive a
// deregistration and those it removes.
//
// Matched on subdomain AND node. Matching on the subdomain alone destroyed the lease a FAILBACK
// had just created: the client registers on the returning edge, the old gateway's session then
// deregisters the same subdomain, and both were dropped (#2161). The client stayed connected
// and the edge kept its own lease; central simply forgot, so the host served 404 with nothing
// to attribute it to.
//
// Observed in production on 2026-09-22. Two of three clients lost their tunnel and the third
// did not -- the only difference being that it happened to deregister before re-registering,
// which is why the failure looks intermittent rather than total. One of the two was a
// three-port client, so a single deregistration took three leases with it.
//
// The race was already known about here. The DNS release at the call site is guarded with
// "only if nothing has claimed the name since -- a client that moved to another gateway has
// already re-published it" (#1247). That reasoning applies word for word to the lease, and was
// not applied to it.
//
// No compatibility fallback, and none should be added: EdgeLease.NodeID is assigned from this
// same node.ID at registration, so the two always agree, including when a misconfigured node
// leaves both empty. A "treat an empty node as matching anything" clause would reinstate
// exactly the behaviour being removed.
func partitionEdgeLeasesForDeregister(leases []EdgeLease, subdomain, nodeID string) (kept, dropped []EdgeLease) {
	for _, l := range leases {
		if l.Subdomain != subdomain || l.NodeID != nodeID {
			kept = append(kept, l)
		} else {
			dropped = append(dropped, l)
		}
	}
	return kept, dropped
}

func (s *Server) handleEdgeDeregister(w http.ResponseWriter, r *http.Request) {
	edgeToken := r.Header.Get("X-Edge-Token")
	if edgeToken == "" {
		respondJSON(w, http.StatusUnauthorized, map[string]string{"error": "missing edge token"})
		return
	}

	// The node, not just "is it a node". The token identifies WHICH edge is calling, and this
	// handler threw that away -- see the filter below for what it cost (#2161).
	node, authorized := s.authorisedEdgeNode(edgeToken)
	if !authorized {
		respondJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid edge token"})
		return
	}

	var edgeReq struct {
		UserID    string `json:"user_id"`
		Subdomain string `json:"subdomain"`
	}

	if err := json.NewDecoder(r.Body).Decode(&edgeReq); err != nil {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON payload"})
		return
	}

	s.edgeLeasesMu.Lock()
	defer s.edgeLeasesMu.Unlock()

	leases, ok := s.edgeLeases[edgeReq.UserID]
	if ok {
		var newLeases []EdgeLease
		var released []struct{ host, nodeID string }
		kept, dropped := partitionEdgeLeasesForDeregister(leases, edgeReq.Subdomain, node.ID)
		newLeases = kept
		for _, l := range dropped {
			for _, host := range l.Hosts() {
				released = append(released, struct{ host, nodeID string }{host, l.NodeID})
			}
		}
		if len(newLeases) == 0 {
			delete(s.edgeLeases, edgeReq.UserID)
		} else {
			s.edgeLeases[edgeReq.UserID] = newLeases
		}
		// After the grace period, and only if nothing has claimed the name since -- a client
		// that moved to another gateway has already re-published it, and this must not undo
		// that (#1247).
		for _, rel := range released {
			s.withdrawTunnelDNS(rel.host, s.dnsTargetForEdge(rel.nodeID))
			s.BroadcastRouteUpdate("remove", rel.host, "", rel.nodeID)
		}
	}

	actorEmail := edgeReq.UserID
	if s.db != nil {
		if u, err := s.db.GetUser(edgeReq.UserID); err == nil && u != nil {
			actorEmail = u.Email
		}
	}
	s.writeAudit(actorEmail, "tunnel.stop", "subdomain", edgeReq.Subdomain, "Deregistered edge tunnel session", r)

	w.WriteHeader(http.StatusOK)
}

func (s *Server) handleEdgeAuditLog(w http.ResponseWriter, r *http.Request) {
	edgeToken := r.Header.Get("X-Edge-Token")
	if edgeToken == "" {
		respondJSON(w, http.StatusUnauthorized, map[string]string{"error": "missing edge token"})
		return
	}

	_, authorized := s.authorisedEdgeNode(edgeToken)
	if !authorized {
		respondJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid edge token"})
		return
	}

	var edgeReq struct {
		ActorID    string `json:"actor_id"`
		Action     string `json:"action"`
		TargetType string `json:"target_type"`
		TargetID   string `json:"target_id"`
		Details    string `json:"details"`
		IPAddress  string `json:"ip_address"`
	}

	if err := json.NewDecoder(r.Body).Decode(&edgeReq); err != nil {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON payload"})
		return
	}

	if s.db != nil {
		entry := &db.AuditEntry{
			ActorID:    edgeReq.ActorID,
			Action:     edgeReq.Action,
			TargetType: edgeReq.TargetType,
			TargetID:   edgeReq.TargetID,
			Details:    edgeReq.Details,
			IPAddress:  edgeReq.IPAddress,
		}
		if err := s.db.WriteAuditEntry(entry); err != nil {
			slog.Info(fmt.Sprintf("[Server Control] Failed to write forwarded audit entry: %v", err))
		}
	}

	w.WriteHeader(http.StatusOK)
}

func (s *Server) handleEdgeMetrics(w http.ResponseWriter, r *http.Request) {
	edgeToken := r.Header.Get("X-Edge-Token")
	if edgeToken == "" {
		respondJSON(w, http.StatusUnauthorized, map[string]string{"error": "missing edge token"})
		return
	}

	node, authorized := s.authorisedEdgeNode(edgeToken)
	edgeNodeID := node.ID

	if !authorized {
		respondJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid edge token"})
		return
	}

	var edgeMetrics []db.TunnelMetric
	if err := json.NewDecoder(r.Body).Decode(&edgeMetrics); err != nil {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON payload"})
		return
	}

	// Kept for edges still running a build from before #1958, which POST here rather than
	// reporting over the control channel. Nothing in this repo calls it any more, so it is a
	// compatibility surface for a rolling upgrade, not the current mechanism -- and it shares
	// edgeMetricRows and applyEdgeLeaseBytes with the control-channel path, so the two cannot
	// disagree about what gets written or which node it is attributed to.
	deltas := make([]EdgeByteDelta, 0, len(edgeMetrics))
	for _, m := range edgeMetrics {
		deltas = append(deltas, EdgeByteDelta{
			UserID:      m.UserID,
			Subdomain:   m.SubdomainPrefix,
			FullHost:    m.FullHost,
			BytesIn:     m.BytesIn,
			BytesOut:    m.BytesOut,
			ConnectedAt: m.ConnectedAt,
			RecordedAt:  m.RecordedAt,
		})
	}
	s.recordEdgeMetrics(edgeNodeID, deltas)

	w.WriteHeader(http.StatusOK)
}

func (s *Server) handleEdgeKick(w http.ResponseWriter, r *http.Request) {
	// First check the signature header from control plane (X-Edge-Token-Hash)
	tokenHash := r.Header.Get("X-Edge-Token-Hash")
	authorized := false

	if tokenHash != "" {
		hash := sha256.Sum256([]byte(s.cfg.EdgeToken))
		expectedHash := hex.EncodeToString(hash[:])
		if tokenHash == expectedHash {
			authorized = true
		}
	} else {
		// Fallback to plaintext header check if needed
		edgeToken := r.Header.Get("X-Edge-Token")
		if edgeToken == s.cfg.EdgeToken && s.cfg.EdgeToken != "" {
			authorized = true
		}
	}

	if !authorized {
		respondJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}

	var kickReq struct {
		Subdomain string `json:"subdomain"`
	}
	if err := json.NewDecoder(r.Body).Decode(&kickReq); err != nil {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON payload"})
		return
	}

	if s.registry != nil {
		found := s.registry.KickLease(kickReq.Subdomain)
		if found {
			respondJSON(w, http.StatusOK, map[string]string{"status": "success"})
			return
		}
	}

	respondJSON(w, http.StatusNotFound, map[string]string{"error": "lease not found"})
}

func (s *Server) handleEdgeHealth(w http.ResponseWriter, r *http.Request) {
	s.edgeHealthMu.RLock()
	nodes := make(map[string]EdgeHealthStatus)
	for k, v := range s.edgeHealth {
		nodes[k] = v
	}
	s.edgeHealthMu.RUnlock()

	s.edgeClientsMu.RLock()
	for nodeID, conn := range s.edgeClients {
		h, exists := nodes[nodeID]
		if !exists {
			h = EdgeHealthStatus{
				Status:      "Online",
				LastCheckAt: time.Now().Unix(),
			}
		} else if h.Status != "Disabled" {
			// A node in edgeClients is holding a live control channel, so a cached
			// "Offline" is a contradiction rather than something to preserve. Excluding
			// it here meant a stale Offline could never be corrected by the one check
			// positioned to notice (#1271).
			//
			// "Disabled" still wins: it means scheduled downtime or an operator action,
			// and a node inside its stop window should not flip to Online because a
			// connection lingers.
			h.Status = "Online"
			h.ErrorMessage = ""
		}
		if h.Version == "" {
			h.Version = s.edgeVersions[nodeID]
		}
		if h.ResolvedIP == "" {
			h.ResolvedIP = s.edgeIPs[nodeID]
		}
		if h.ResolvedIP == "" && conn != nil {
			if remoteAddr := conn.RemoteAddr(); remoteAddr != nil {
				host, _, _ := net.SplitHostPort(remoteAddr.String())
				h.ResolvedIP = host
			}
		}
		// Backfill the split v4/v6 fields from whichever single address the
		// fallbacks above found, so a node health-checked via DNS (which
		// already populates both) and one only known via its live WS
		// connection (which only knows one address) both report consistently.
		if h.ResolvedIPv4 == "" && h.ResolvedIPv6 == "" && h.ResolvedIP != "" {
			if ip := net.ParseIP(h.ResolvedIP); ip != nil && ip.To4() != nil {
				h.ResolvedIPv4 = h.ResolvedIP
			} else {
				h.ResolvedIPv6 = h.ResolvedIP
			}
		}
		// Reporting health, for connected nodes only: a node with no control channel is
		// Offline, and "its metrics stopped" adds nothing to that (#1980).
		d, everReported := s.edgeMetricsSeen.Get(nodeID)
		interval := s.edgeMetricsInterval()
		now := time.Now()
		if !d.LastFrameAt.IsZero() {
			h.MetricsLastReportAt = d.LastFrameAt.Unix()
		}
		h.MetricsStalled = edgeMetricsStalled(now, d, true, everReported, interval)
		h.MetricsNote = describeEdgeMetricsHealth(now, d, true, everReported, interval)

		nodes[nodeID] = h
	}
	s.edgeClientsMu.RUnlock()

	s.outboundMutex.RLock()
	outboundOk := s.outboundConnected
	s.outboundMutex.RUnlock()

	response := map[string]interface{}{
		"outbound_ok":                outboundOk,
		"nodes":                      nodes,
		"edge_power_actions_enabled": s.provisionerClient != nil,
	}
	// Why the feature is off, not merely that it is (#1956) -- and only for an admin.
	//
	// This route is the portal's Network Health page, which every signed-in user can load;
	// edge_power_actions_enabled is what both portal arms hide the power controls on. The
	// reason, the configured token path and the filesystem's complaint about it are gateway
	// internals an ordinary user has no business seeing, so a non-admin response is
	// byte-for-byte what it was before this change. getCurrentUser (not Raw) on purpose:
	// an owner previewing as a user should see the page that user sees (#1225).
	//
	// Read from what the constructor recorded at startup rather than re-stat'ing the file
	// here: this describes the state the RUNNING process is in, and a token file written
	// since startup is not loaded -- claiming otherwise would send an admin looking for a
	// problem that a restart, and only a restart, will clear.
	if s.provisionerClient == nil {
		if u, err := s.getCurrentUser(r); err == nil && u != nil && (u.Role == roleAdmin || u.Role == roleOwner) {
			reason := s.edgePowerDiagnosis.Reason
			if reason == "" {
				reason = edgePowerNotConfigured
			}
			response["edge_power_actions_reason"] = reason
			if s.edgePowerDiagnosis.TokenFile != "" {
				response["edge_power_actions_token_file"] = s.edgePowerDiagnosis.TokenFile
			}
			if s.edgePowerDiagnosis.Detail != "" {
				response["edge_power_actions_detail"] = s.edgePowerDiagnosis.Detail
			}
		}
	}
	respondJSON(w, http.StatusOK, response)
}

// healthzPayload renders the /api/healthz body.
//
// The status code stays 200 unconditionally so existing consumers -- load balancers,
// uptime monitoring -- are unaffected. What changes is that an edge now also reports
// whether its control channel to central is up.
//
// Answering only "healthy" made this endpoint useless for the decision the client was
// using it for. An edge whose control channel is down still serves HTTP perfectly well
// but cannot carry a session: central reports its region offline and evicts anything that
// lands there. The client failback prober, and probeFastestRegion at startup, both took a
// 200 here as "usable" and elected it anyway (issue #1145).
//
// Central emits no control_plane field at all -- it has no upstream to be connected to --
// and a client treats its absence as healthy, so older gateways keep working.
func (s *Server) healthzPayload() []byte {
	// Draining outranks everything else this reports. A gateway that is about to restart can
	// be perfectly healthy in every other respect -- control channel up, listeners fine -- and
	// is still the wrong place to put a new session. Announcing the drain and then continuing
	// to accept registrations means sessions land on a node while it empties, which is how a
	// drain ends up moving the same client twice (#1238).
	//
	// Deliberately its own state rather than reusing "degraded". An operator has to be able to
	// tell a deploy from a node that has lost its control channel; conflating those two is
	// where #1145 came from.
	if s.isDraining() {
		if s.cfg.ControlPlaneURL == "" {
			return []byte(`{"status":"draining"}`)
		}
		if s.edgeControlConnected.Load() {
			return []byte(`{"status":"draining","control_plane":"connected"}`)
		}
		return []byte(`{"status":"draining","control_plane":"disconnected"}`)
	}
	if s.cfg.ControlPlaneURL == "" {
		return []byte(`{"status":"healthy"}`)
	}
	if s.edgeControlConnected.Load() {
		return []byte(`{"status":"healthy","control_plane":"connected"}`)
	}
	return []byte(`{"status":"degraded","control_plane":"disconnected"}`)
}

// isValidCustomDomain validates a custom domain FQDN.
var customDomainRegex = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*\.[a-z]{2,}$`)

func isValidCustomDomain(domain string) bool {
	domain = strings.ToLower(domain)
	if len(domain) < 3 || len(domain) > 253 {
		return false
	}
	return customDomainRegex.MatchString(domain)
}

// isUnderServedRootDomain reports whether host is, or sits under, a domain this gateway already
// serves -- in which case it is a SUBDOMAIN and not a custom one.
//
// The distinction is not cosmetic: the two are different rows with different rules. A subdomain
// reservation carries a name and a role-based expiry and counts against getUserMaxReservations; a
// custom-domain reservation has an EMPTY subdomain, never expires (#1009) and counts against the
// separate, smaller getUserMaxCustomDomains (#1004). Registering "demo.lfr-demo.se" through the
// custom-domain flow would create a permanent row in the wrong quota for a name the subdomain
// flow believes is its own, and nothing afterwards would reconcile the two.
//
// Checked only by the portal flow (#2222). The registration path validates the FQDN shape above
// and not this, which is survivable there because only admins and owners reach it -- but it is
// the same collision, and worth closing separately rather than widening this change.
func isUnderServedRootDomain(host string, rootDomains []string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	for _, d := range rootDomains {
		d = strings.ToLower(strings.TrimSpace(d))
		if d == "" {
			continue
		}
		if host == d || strings.HasSuffix(host, "."+d) {
			return true
		}
	}
	return false
}

func (s *Server) handleAdminConfigView(w http.ResponseWriter, r *http.Request, actor, role string) {
	allowedRole := strings.ToLower(s.cfg.ViewConfigAllowedRole)
	if allowedRole == "" {
		allowedRole = "owner"
	}

	isAuthorized := false
	switch allowedRole {
	case "owner":
		if role == "owner" {
			isAuthorized = true
		}
	case "admin":
		if role == "owner" || role == "admin" {
			isAuthorized = true
		}
	}

	if !isAuthorized {
		http.Error(w, `{"error":"You do not have the required role to view the server configuration"}`, http.StatusForbidden)
		return
	}

	bodyBytes, err := json.Marshal(s.cfg)
	if err != nil {
		http.Error(w, `{"error":"Failed to copy configuration details"}`, http.StatusInternalServerError)
		return
	}

	var configMap map[string]interface{}
	if err := json.Unmarshal(bodyBytes, &configMap); err != nil {
		http.Error(w, `{"error":"Failed to parse configuration structure"}`, http.StatusInternalServerError)
		return
	}

	maskConfigMap(configMap)

	respondJSON(w, http.StatusOK, configMap)
}

func maskConfigMap(m map[string]interface{}) {
	for k, v := range m {
		if subMap, ok := v.(map[string]interface{}); ok {
			maskConfigMap(subMap)
		} else if arr, ok := v.([]interface{}); ok {
			for _, item := range arr {
				if itemMap, ok := item.(map[string]interface{}); ok {
					maskConfigMap(itemMap)
				}
			}
		} else {
			kl := strings.ToLower(k)
			cleanKey := strings.ReplaceAll(strings.ReplaceAll(kl, "_", ""), "-", "")
			if strings.Contains(cleanKey, "password") ||
				strings.Contains(cleanKey, "clientsecret") ||
				strings.Contains(cleanKey, "slackurl") ||
				strings.Contains(cleanKey, "teamsurl") ||
				strings.Contains(cleanKey, "edgetoken") ||
				strings.Contains(cleanKey, "tokenhash") {
				if _, ok := v.(string); ok {
					m[k] = "[MASKED]"
				}
			}
		}
	}
}

func (s *Server) getDomainAllocationRule() string {
	rule := s.cfg.DomainAllocationRule
	if s.db != nil {
		if dbRule, err := s.db.GetAdminSetting("domain_allocation_rule"); err == nil && dbRule != "" {
			rule = dbRule
		}
	}
	if rule == "" {
		rule = "contextual"
	}
	return rule
}

func (s *Server) getPublicServerURL(r *http.Request) string {
	if s.cfg.ControlPlaneURL != "" {
		return strings.TrimRight(s.cfg.ControlPlaneURL, "/")
	}
	proto := "https"
	if r.TLS == nil && r.Header.Get("X-Forwarded-Proto") != "https" {
		proto = "http"
	}
	if fwdProto := r.Header.Get("X-Forwarded-Proto"); fwdProto != "" {
		proto = fwdProto
	}
	host := r.Header.Get("X-Forwarded-Host")
	if host == "" {
		host = r.Host
	}
	if host == "" {
		return ""
	}
	return fmt.Sprintf("%s://%s", proto, host)
}

// addEdgeRegionNames records an edge under its node ID and under each meaningful component of
// that ID, so 'edge-us' can be selected as either 'edge-us' or 'us'.
//
// Extracted so that available and unavailable edges are named by exactly the same rules
// (#1690). When the unavailable set was built by a second, hand-copied loop, the two could
// drift, and a client comparing one against the other would see a phantom missing region.
func addEdgeRegionNames(dst map[string]string, edgeID, edgeURL string) {
	dst[edgeID] = edgeURL
	cleanID := strings.TrimPrefix(edgeID, "aws-")
	cleanID = strings.TrimPrefix(cleanID, "edge-")
	for _, p := range strings.Split(cleanID, "-") {
		p = strings.TrimSpace(p)
		if p != "" && p != "aws" && p != "edge" && p != "node" {
			dst[p] = edgeURL
		}
	}
}
