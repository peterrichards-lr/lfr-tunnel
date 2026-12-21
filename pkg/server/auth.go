package server

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"lfr-tunnel/pkg/db"

	chserver "github.com/jpillora/chisel/server"
)

// PortMapping defines a local-to-remote port mapping request.
type PortMapping struct {
	LocalPort  int    `json:"local_port"`
	NameSuffix string `json:"name_suffix,omitempty"`
}

// TunnelLease represents a single active subdomain tunnel allocation.
type TunnelLease struct {
	UserID          string `json:"user_id"`
	SubdomainPrefix string `json:"subdomain_prefix"`
	FullHost        string `json:"full_host"`
	// json:"-" because this struct reaches a browser: the admin users list embeds whole
	// leases as active_tunnels, so the tag published every active tunnel's session token to
	// any admin or owner loading that page (#2137).
	//
	// The token is not a hash of a credential, it IS one, and a directly actionable one:
	// /api/deregister authenticates on nothing else, so anyone holding it can tear down that
	// session's tunnels. Nothing needs it marshalled -- the registry keys sessionLeases by
	// token as a Go map, nothing persists a lease as JSON, and the edge control channel does
	// not send this struct.
	//
	// Same reasoning as BaseRateLimit below, which has carried json:"-" since #2006. This
	// file already knew the distinction; the token was simply never revisited.
	SessionToken string `json:"-"`
	LocalPort    int    `json:"local_port"`
	TargetPort   int    `json:"target_port"`
	RateLimit    int    `json:"rate_limit"`
	// BaseRateLimit is the limit this lease was granted at registration, kept so a
	// bandwidth-quota throttle can be lifted again (#1959).
	//
	// RateLimit is the EFFECTIVE limit the proxy enforces and the quota enforcer
	// overwrites; this is what it is restored to when the user's allowance is raised or
	// the period rolls over. Without it, un-throttling would have to guess a number --
	// and guessing the user's maximum would silently RAISE a tunnel that had asked for
	// less, so restoring would not be a restore.
	//
	// json:"-" because ListLeases' snapshot does not carry this field and the admin
	// portal serialises those snapshots as active_tunnels. Published, it would print 0
	// for every tunnel -- and zero elsewhere in this struct means "no limit", so the
	// payload would state the opposite of the truth for any rate-limited lease rather
	// than merely omitting it (#2006).
	//
	// Kept OFF the snapshot rather than added to it: ListLeases returns a copy, and the
	// last time quota state travelled on that copy it produced #1958 -- LastBytesIn and
	// LastBytesOut are absent from it precisely so nothing can write a watermark onto a
	// copy and believe it landed. This is internal enforcement state; the effective
	// RateLimit the portal already shows is the number an operator acts on.
	BaseRateLimit int    `json:"-"`
	ClientIP      string `json:"client_ip"`
	// json:"-" for the same reason as SessionToken above (#2137). This is the tunnel's HTTP
	// Basic Auth credential stored as PLAINTEXT "user:password" -- proxy.go compares the
	// decoded Authorization header against it byte for byte -- so publishing it in
	// active_tunnels handed every admin a working login for every protected tunnel.
	//
	// Of the three fields in this struct that should never have been public, this is the most
	// directly usable: no derivation, no replay endpoint needed, just paste it into a browser.
	BasicAuth string `json:"-"`
	// Access control carried on the lease rather than read from the database per request
	// (#1329), which also makes it available on an edge, where there is no database to read
	// (#1367).
	//
	// Guarded because a portal edit changes these while requests are reading them. BasicAuth
	// above needs no guard only because it is fixed for the life of the lease.
	accessMu     sync.RWMutex `json:"-"`
	passcode     string
	whitelistIPs string
	accessMode   string
	// scanRequestBodies opts this tunnel in to the WAF's request-body rules (#2688). Off by
	// default: the body rules are keyword regexes that refused 8 of 9 ordinary Liferay payloads
	// tested ("select a size from", a YouTube iframe, "Name; ID" imports), and they are easy to
	// bypass (first 8 KB only, multipart skipped), so they cost honest users more than they stop
	// attackers. The URL, query, header and cookie rules apply to every tunnel regardless.
	scanRequestBodies bool
	AddedHeaders      map[string]string `json:"added_headers"`
	Status            string            `json:"status"` // e.g., "up", "maintenance", "down"
	BytesIn           uint64            `json:"bytes_in"`
	BytesOut          uint64            `json:"bytes_out"`
	// LastBytesIn/LastBytesOut are the watermark of what has already been reported, and are
	// read and written ONLY under the registry lock -- by TakeByteDeltas and by the
	// OnLeaseCleanup callback, which CleanLease invokes with that lock held. They are
	// absent from ListLeases' snapshot on purpose: a copy cannot carry a watermark
	// forward, and writing one back onto a copy is precisely the defect #1958 fixes.
	LastBytesIn  uint64 `json:"-"`
	LastBytesOut uint64 `json:"-"`
	// LastHeartbeatBytes is BytesIn+BytesOut as of the previous heartbeat, used to decide
	// whether a lease carried traffic in the last interval (#2270). Read and written only
	// under the registry lock, by NoteHeartbeat, and deliberately separate from the
	// LastBytes* pair above: those are the quota reporter's watermark, and one watermark
	// with two consumers means each silently eats the other's deltas (#1958).
	LastHeartbeatBytes uint64 `json:"-"`
	// offlineAlertPending is a down-transition that has not been reported yet, and
	// offlineAlertSince is when it was first seen (#2270). Together they make the traffic
	// check DEFER the alert rather than discard it.
	//
	// The distinction is the whole correctness of this feature. A status change happens on
	// exactly ONE heartbeat, so a suppression that ran on that heartbeat and kept no record
	// would mean the alert never fires at all -- and the shape that triggers it is the common
	// one, because a target that dies mid-interval was by definition serving during it. The
	// first review of #2270 found this; the first implementation had it.
	//
	// Under the registry lock, like Status.
	offlineAlertPending bool
	offlineAlertSince   time.Time
	CreatedAt           time.Time            `json:"created_at"`
	NodeID              string               `json:"node_id,omitempty"`
	VisitorIPsMu        sync.Mutex           `json:"-"`
	VisitorIPs          map[string]time.Time `json:"-"`
	// How the client was launched (#2148), carried so the portal can say WHY a tunnel is
	// where it is rather than leaving an operator to guess whether a flag, an env var or a
	// config file chose its region, subdomain or ports.
	//
	// Names only, never values -- LaunchFlags is flag NAMES and LaunchOverrides maps a
	// settings key to the NAME of whatever claimed it ("-subdomain", "LFR_TUNNEL_REGION").
	// The client builds both that way on purpose: -passcode and -basic-auth are flags like
	// any other, so a version carrying values would publish a credential to every admin
	// loading the portal. This struct is exactly where that happened before -- the session
	// token and the Basic Auth credential were serialised into active_tunnels until #2137 --
	// so the rule is enforced at the source rather than at each renderer.
	LaunchFlags     []string          `json:"launch_flags,omitempty"`
	LaunchOverrides map[string]string `json:"launch_overrides,omitempty"`
}

// SetAccessControlsForHost applies rules to one lease. Per host rather than per session because
// a reservation is keyed on (subdomain, domain): the same subdomain registered across two
// domains can carry different rules, and applying one domain's answer to both would be wrong in
// whichever direction the loop happened to finish.
func (r *Registry) SetAccessControlsForHost(fullHost, passcode, whitelistIPs, accessMode string) bool {
	r.RLock()
	defer r.RUnlock()
	lease, ok := r.leases[fullHost]
	if !ok {
		return false
	}
	lease.SetAccessControls(passcode, whitelistIPs, accessMode)
	return true
}

// ApplyAccessControlsForHost applies a reservation's whole policy -- including the WAF body opt-in
// (#2691) -- to one lease, in one step. Production uses this form; the string setters remain for
// the callers that only ever dealt in the three access fields.
func (r *Registry) ApplyAccessControlsForHost(fullHost string, ac accessControls) bool {
	r.RLock()
	defer r.RUnlock()
	lease, ok := r.leases[fullHost]
	if !ok {
		return false
	}
	lease.applyAccessControls(ac)
	return true
}

// ApplyAccessControlsForSubdomain is ApplyAccessControlsForHost for every live lease of a
// subdomain: a portal edit, on central and, via the control channel, on an edge.
func (r *Registry) ApplyAccessControlsForSubdomain(subdomainPrefix string, ac accessControls) int {
	r.RLock()
	defer r.RUnlock()
	updated := 0
	for _, lease := range r.leases {
		if lease.SubdomainPrefix == subdomainPrefix {
			lease.applyAccessControls(ac)
			updated++
		}
	}
	return updated
}

// SetAccessControlsForSubdomain applies access-control rules to every live lease for a
// subdomain, so a portal edit takes effect immediately rather than on the client's next
// reconnect (#1329). Returns how many leases were updated, which lets a caller log whether the
// edit reached anything.
func (r *Registry) SetAccessControlsForSubdomain(subdomainPrefix, passcode, whitelistIPs, accessMode string) int {
	r.RLock()
	defer r.RUnlock()
	updated := 0
	for _, lease := range r.leases {
		if lease.SubdomainPrefix == subdomainPrefix {
			lease.SetAccessControls(passcode, whitelistIPs, accessMode)
			updated++
		}
	}
	return updated
}

// SetAccessControlsForSession applies rules to the leases created by one registration. Used at
// registration time, where the session token is what the caller has to hand.
func (r *Registry) SetAccessControlsForSession(sessionToken, passcode, whitelistIPs, accessMode string) {
	r.RLock()
	defer r.RUnlock()
	for _, lease := range r.sessionLeases[sessionToken] {
		lease.SetAccessControls(passcode, whitelistIPs, accessMode)
	}
}

// SetLaunchContextForSession records how the client was launched against every lease in the
// session (#2148).
//
// A setter rather than two more parameters on Register, which already takes eight: this is
// display-only provenance, nothing in the request path reads it, and Register's signature is
// the one place a mistake would be silent. SetAccessControlsForSession above has the same
// shape for the same reason.
//
// Written under the read lock because it assigns to the lease, not to the registry's maps --
// identical to SetAccessControlsForSession, whose per-lease write is guarded by the lease's
// own mutex. These two fields are set once at registration and never mutated afterwards, so
// there is no second writer to race with; a reader that gets a nil slice sees a tunnel with
// no launch context, which is exactly what a pre-#2148 client reports.
func (r *Registry) SetLaunchContextForSession(sessionToken string, flags []string, overrides map[string]string) {
	r.RLock()
	defer r.RUnlock()
	for _, lease := range r.sessionLeases[sessionToken] {
		lease.LaunchFlags = flags
		lease.LaunchOverrides = overrides
	}
}

// AccessControls returns the rules this tunnel is currently subject to. accessMode is "and" or
// "or"; empty passcode and whitelist mean the tunnel is open, which is the common case and the
// reason this is worth reading from memory.
func (l *TunnelLease) AccessControls() (passcode, whitelistIPs, accessMode string) {
	l.accessMu.RLock()
	defer l.accessMu.RUnlock()
	mode := l.accessMode
	if mode == "" {
		mode = "or"
	}
	return l.passcode, l.whitelistIPs, mode
}

// SetAccessControls records the rules for this tunnel. Called at registration, and again
// whenever the portal changes them, so an edit takes effect on the next request rather than on
// the next reconnect.
func (l *TunnelLease) SetAccessControls(passcode, whitelistIPs, accessMode string) {
	l.accessMu.Lock()
	defer l.accessMu.Unlock()
	l.passcode = passcode
	l.whitelistIPs = whitelistIPs
	l.accessMode = accessMode
}

// applyAccessControls sets the whole policy under one lock, so a request never sees the new
// access rules paired with the old body opt-in or the other way round.
func (l *TunnelLease) applyAccessControls(ac accessControls) {
	l.accessMu.Lock()
	defer l.accessMu.Unlock()
	l.passcode = ac.Passcode
	l.whitelistIPs = ac.WhitelistIPs
	l.accessMode = ac.AccessMode
	l.scanRequestBodies = ac.ScanRequestBodies
}

// ScansRequestBodies reports whether this tunnel opted in to the WAF's request-body rules (#2688).
func (l *TunnelLease) ScansRequestBodies() bool {
	l.accessMu.RLock()
	defer l.accessMu.RUnlock()
	return l.scanRequestBodies
}

// SetScanRequestBodies opts this tunnel in to, or out of, the WAF's request-body rules (#2688).
func (l *TunnelLease) SetScanRequestBodies(on bool) {
	l.accessMu.Lock()
	defer l.accessMu.Unlock()
	l.scanRequestBodies = on
}

var (
	subdomainRegex = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)
	// defaultReservedSubdomains applies when the server config has no reserved_subdomains
	// key. A configured list REPLACES it rather than adding to it (#2667), so the operator
	// owns the whole list; Registry.SetReservedSubdomains reports any default it leaves out.
	defaultReservedSubdomains = map[string]bool{
		"www":     true,
		"tunnel":  true,
		"admin":   true,
		"api":     true,
		"mail":    true,
		"blog":    true,
		"git":     true,
		"auth":    true,
		"portal":  true,
		"billing": true,
		"root":    true,
		"assets":  true,
		"static":  true,
		"dev":     true,
		"test":    true,
		"prod":    true,
		"status":  true,
		// Served by a sibling project's API Gateway, not by a tunnel: its own DNS record
		// overrides the wildcard for this one name, so a tunnel holding it could never be
		// reached (#2667). Must be live on every gateway before that record exists.
		"memory": true,
	}
	// The set in force lives on each gateway's Registry (Registry.reserved), not here: a
	// process can hold more than one gateway in tests, and an edge's list comes from central.
)

// reservedSet builds a reserved set from a configured list. A nil list (the key is absent)
// gives the built-in default; an empty, non-nil one (`reserved_subdomains: []`) reserves
// nothing. droppedDefaults names the defaults the list leaves out, sorted, so the caller can
// warn: tunnel, portal and status have real DNS records, and a list that drops them lets a
// tunnel claim a hostname it can never be reached on.
func reservedSet(list []string) (set map[string]bool, droppedDefaults []string) {
	if list == nil {
		return defaultReservedSubdomains, nil
	}
	set = make(map[string]bool, len(list))
	for _, name := range list {
		if name = strings.ToLower(strings.TrimSpace(name)); name != "" {
			set[name] = true
		}
	}
	for name := range defaultReservedSubdomains {
		if !set[name] {
			droppedDefaults = append(droppedDefaults, name)
		}
	}
	sort.Strings(droppedDefaults)
	return set, droppedDefaults
}

// isValidSubdomainIn reports whether sub is a well-formed subdomain that reserved does not
// hold back.
func isValidSubdomainIn(sub string, reserved map[string]bool) bool {
	sub = strings.ToLower(sub)
	if len(sub) < 3 || len(sub) > 63 {
		return false
	}
	if reserved[sub] {
		return false
	}
	return subdomainRegex.MatchString(sub)
}

// Registry manages the mapping between subdomains, dynamic ports, and Chisel credentials.
type Registry struct {
	sync.RWMutex
	leases        map[string]*TunnelLease   // Key: FullHost -> Lease
	sessionLeases map[string][]*TunnelLease // Key: SessionToken -> list of leases
	usedPorts     map[int]bool
	chiselServer  *chserver.Server
	// OnLeaseCleanup runs for each lease CleanLease removes, with the registry lock held. still
	// says what of it another session on this gateway goes on serving -- a client that
	// re-registered here before the old session was cleaned up (#2729).
	OnLeaseCleanup func(lease *TunnelLease, still LeaseStillServed)

	// nodeID identifies the gateway this registry belongs to, and is stamped on every
	// lease it creates. It used to be the constant "control" regardless of which gateway
	// was serving, so the portal reported every tunnel on the control plane even when the
	// client's own TUI correctly showed a regional edge (issue #1167).
	nodeID string

	// cleanedSessions records tokens this gateway has reaped, so a client still
	// heartbeating against a session we destroyed can be told so explicitly rather
	// than left to infer it. Bounded by pruning on insert (issue #1146).
	cleanedSessions map[string]time.Time

	// releasedHosts records hosts whose lease this gateway tore down, so a visitor
	// arriving in the gap can be told the tunnel is briefly unavailable rather than that
	// it never existed. Without it the two are indistinguishable and both answered 502
	// (issue #1251). Bounded by pruning on insert, same as cleanedSessions.
	releasedHosts map[string]time.Time

	// reserved is the reserved-subdomain set this gateway enforces (#2667): central's comes
	// from its config, an edge's from central over the control channel, and both start from
	// the built-in default. Swapped whole, never mutated, so a read needs no lock.
	reserved atomic.Pointer[map[string]bool]
}

// SetReservedSubdomains makes list this gateway's reserved set; see reservedSet for what nil
// and empty mean. It returns the built-in names the list leaves out, for the caller to warn.
func (r *Registry) SetReservedSubdomains(list []string) (droppedDefaults []string) {
	set, dropped := reservedSet(list)
	r.reserved.Store(&set)
	return dropped
}

// ReservedSubdomains returns the reserved set in force, sorted. Never nil, so central sends
// an empty list to its edges as an explicit list.
func (r *Registry) ReservedSubdomains() []string {
	set := r.reservedNames()
	list := make([]string, 0, len(set))
	for name := range set {
		list = append(list, name)
	}
	sort.Strings(list)
	return list
}

// reservedNames is the set in force, falling back to the default for a Registry built
// without NewRegistry.
func (r *Registry) reservedNames() map[string]bool {
	if p := r.reserved.Load(); p != nil {
		return *p
	}
	return defaultReservedSubdomains
}

// isValidSubdomain checks sub against this gateway's reserved set.
func (r *Registry) isValidSubdomain(sub string) bool {
	return isValidSubdomainIn(sub, r.reservedNames())
}

// releasedHostTTL is how long a torn-down host keeps being treated as briefly unavailable
// rather than gone. Long enough to cover a failover and the client's reconnect; short
// enough that a subdomain nobody is coming back to stops promising it will return.
const releasedHostTTL = 5 * time.Minute

// cleanedSessionTTL is how long a reaped session token is remembered. It only has to
// outlast the client's 5s heartbeat by a wide margin; past that the client has either
// re-registered or gone away.
const cleanedSessionTTL = 10 * time.Minute

// NewRegistry initializes and returns a new Registry instance.
func NewRegistry(chiselServer *chserver.Server) *Registry {
	r := &Registry{
		leases:          make(map[string]*TunnelLease),
		sessionLeases:   make(map[string][]*TunnelLease),
		usedPorts:       make(map[int]bool),
		chiselServer:    chiselServer,
		cleanedSessions: make(map[string]time.Time),
		releasedHosts:   make(map[string]time.Time),
	}
	r.SetReservedSubdomains(nil)
	return r
}

// SetNodeID records which gateway this registry belongs to. Called once at startup;
// unset means the control plane.
func (r *Registry) SetNodeID(id string) {
	r.Lock()
	defer r.Unlock()
	r.nodeID = strings.TrimSpace(id)
}

// localNodeID returns the identity stamped on leases this registry creates, defaulting to
// the control plane so an unconfigured gateway behaves as it always has.
func (r *Registry) localNodeID() string {
	if r.nodeID == "" {
		return "control"
	}
	return r.nodeID
}

// SessionWasCleaned reports whether this gateway reaped the given session token. It is
// deliberately specific to *this* gateway: a token it has never held is not evidence of
// anything, because a client reports its status to both its connected gateway and
// central, and central legitimately holds no lease for an edge-hosted session.
func (r *Registry) SessionWasCleaned(sessionToken string) bool {
	r.RLock()
	defer r.RUnlock()
	cleanedAt, ok := r.cleanedSessions[sessionToken]
	return ok && time.Since(cleanedAt) < cleanedSessionTTL
}

// rememberCleanedSession records a reaped token and prunes expired entries. Caller holds
// the write lock.
func (r *Registry) rememberCleanedSession(sessionToken string) {
	if r.cleanedSessions == nil {
		r.cleanedSessions = make(map[string]time.Time)
	}
	now := time.Now()
	for token, cleanedAt := range r.cleanedSessions {
		if now.Sub(cleanedAt) >= cleanedSessionTTL {
			delete(r.cleanedSessions, token)
		}
	}
	r.cleanedSessions[sessionToken] = now
}

// rememberReleasedHost records that this gateway has just torn down host's lease. Caller
// must hold the write lock, matching rememberCleanedSession.
func (r *Registry) rememberReleasedHost(host string) {
	if r.releasedHosts == nil {
		r.releasedHosts = make(map[string]time.Time)
	}
	now := time.Now()
	for h, releasedAt := range r.releasedHosts {
		if now.Sub(releasedAt) >= releasedHostTTL {
			delete(r.releasedHosts, h)
		}
	}
	r.releasedHosts[host] = now
}

// RecentlyReleased reports whether this gateway tore down a lease for host within
// releasedHostTTL. A true answer means "briefly unavailable" -- a failover, a reconnect, or
// a scheduled node stop -- rather than "no such tunnel".
func (r *Registry) RecentlyReleased(host string) bool {
	r.RLock()
	defer r.RUnlock()
	releasedAt, ok := r.releasedHosts[host]
	return ok && time.Since(releasedAt) < releasedHostTTL
}

// generateSessionToken generates a secure random token.
func generateSessionToken() (string, error) {
	bytes := make([]byte, 16)
	if _, err := rand.Read(bytes); err != nil {
		return "", err
	}
	return hex.EncodeToString(bytes), nil
}

// getFreePort allocates a free TCP port dynamically on localhost.
func getFreePort() (int, error) {
	addr, err := net.ResolveTCPAddr("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	l, err := net.ListenTCP("tcp", addr)
	if err != nil {
		return 0, err
	}
	defer l.Close() //nolint:errcheck
	return l.Addr().(*net.TCPAddr).Port, nil
}

// portSubdomain returns the subdomain the port at position idx is served on. The first port
// takes the prefix itself, and every later one the prefix plus its local port (sub-8081),
// unless the client named a suffix.
//
// It is the one definition of those names. Central rebuilds them for a tunnel an edge holds
// (leaseHostnames), and while it only knew the first one, every later port's host resolved to
// central through the wildcard and found no route there (#2648).
func portSubdomain(subdomainPrefix string, idx int, pm PortMapping) string {
	suffix := pm.NameSuffix
	if suffix == "" && idx > 0 {
		// No leading dash: the separator is added when this is joined to the
		// subdomain below. Carrying one here produced hosts like sub--8080 (#1154).
		suffix = strconv.Itoa(pm.LocalPort)
	}
	// Deliberately not normalising a leading dash away here. A client from before
	// this fix sends "-8080" and prints sub--8080 for itself; rewriting it server-side
	// would serve sub-8080 while the client advertised sub--8080. Leaving the value
	// alone keeps every client consistent with the host it tells the user about,
	// whatever version it is.
	if suffix == "" {
		return subdomainPrefix
	}
	if subdomainPrefix == "" {
		return strings.TrimPrefix(suffix, "-")
	}
	return fmt.Sprintf("%s-%s", subdomainPrefix, suffix)
}

// joinHost puts a subdomain in front of a domain; an empty subdomain is the domain itself.
func joinHost(subdomain, domain string) string {
	if subdomain == "" {
		return domain
	}
	return fmt.Sprintf("%s.%s", subdomain, domain)
}

// leaseHostnames lists every host Register creates for these ports and domains, in the order
// it creates them.
func leaseHostnames(subdomainPrefix string, ports []PortMapping, domains []string) []string {
	var hosts []string
	for idx, pm := range ports {
		subdomain := portSubdomain(subdomainPrefix, idx, pm)
		for _, domain := range domains {
			hosts = append(hosts, joinHost(subdomain, domain))
		}
	}
	return hosts
}

// Register allocates ports and subdomains for a client.
func (r *Registry) Register(userID string, subdomainPrefix string, ports []PortMapping, domains []string, rateLimit int, clientIP string, basicAuth string, addedHeaders map[string]string) (string, []string, error) {
	r.Lock()
	defer r.Unlock()

	if subdomainPrefix == "" && (len(domains) != 1 || domains[0] == "") {
		return "", nil, fmt.Errorf("subdomain prefix cannot be empty")
	}
	if subdomainPrefix != "" && !r.isValidSubdomain(subdomainPrefix) {
		return "", nil, fmt.Errorf("invalid or reserved subdomain prefix: %s", subdomainPrefix)
	}
	if len(ports) == 0 {
		return "", nil, fmt.Errorf("at least one port mapping is required")
	}
	if len(domains) == 0 {
		return "", nil, fmt.Errorf("at least one host domain is required")
	}

	// 1. Check if any of the requested subdomains are already taken
	for idx, pm := range ports {
		subdomain := portSubdomain(subdomainPrefix, idx, pm)

		for _, domain := range domains {
			fullHost := joinHost(subdomain, domain)
			if existing, exists := r.leases[fullHost]; exists {
				if existing.UserID == userID {
					delete(r.leases, fullHost)
					delete(r.usedPorts, existing.LocalPort)
				} else {
					return "", nil, fmt.Errorf("host %s is already registered", fullHost)
				}
			}
		}
	}

	// 2. Generate credentials
	sessionToken, err := generateSessionToken()
	if err != nil {
		return "", nil, fmt.Errorf("failed to generate session token: %v", err)
	}

	var allowedRemotes []string
	var allocatedLeases []*TunnelLease

	// 3. Allocate ports and create leases
	for idx, pm := range ports {
		subdomain := portSubdomain(subdomainPrefix, idx, pm)

		// Find a free local port
		localPort, err := getFreePort()
		if err != nil {
			return "", nil, fmt.Errorf("failed to allocate free port: %v", err)
		}

		for _, domain := range domains {
			fullHost := joinHost(subdomain, domain)
			lease := &TunnelLease{
				UserID:          userID,
				SubdomainPrefix: subdomainPrefix,
				FullHost:        fullHost,
				SessionToken:    sessionToken,
				LocalPort:       localPort,
				TargetPort:      pm.LocalPort,
				RateLimit:       rateLimit,
				BaseRateLimit:   rateLimit,
				ClientIP:        clientIP,
				BasicAuth:       basicAuth,
				AddedHeaders:    addedHeaders,
				Status:          "up",
				CreatedAt:       time.Now(),
				NodeID:          r.localNodeID(),
				VisitorIPs:      make(map[string]time.Time),
			}
			r.leases[fullHost] = lease
			allocatedLeases = append(allocatedLeases, lease)
		}

		r.usedPorts[localPort] = true
		allowedRemotes = append(allowedRemotes, fmt.Sprintf("^R:.*:%d(:.*)?$", localPort))
	}

	r.sessionLeases[sessionToken] = allocatedLeases

	// 4. Register credentials in Chisel server
	// username = sessionToken, password = sessionToken
	if err := r.chiselServer.AddUser(sessionToken, sessionToken, allowedRemotes...); err != nil {
		// Rollback on error
		for _, lease := range allocatedLeases {
			delete(r.leases, lease.FullHost)
			delete(r.usedPorts, lease.LocalPort)
		}
		delete(r.sessionLeases, sessionToken)
		return "", nil, fmt.Errorf("failed to register user in chisel server: %v", err)
	}

	// Format remotes list for client CLI (e.g. "R:10001:localhost:8080")
	var clientRemotes []string
	seenLocalPorts := make(map[int]bool)
	for _, lease := range allocatedLeases {
		if seenLocalPorts[lease.LocalPort] {
			continue
		}
		seenLocalPorts[lease.LocalPort] = true
		clientRemotes = append(clientRemotes, fmt.Sprintf("R:127.0.0.1:%d:localhost:%d", lease.LocalPort, lease.TargetPort))
	}

	return sessionToken, clientRemotes, nil
}

// GetLease retrieves the allocated lease for a host.
func (r *Registry) GetLease(host string) (*TunnelLease, bool) {
	r.RLock()
	defer r.RUnlock()

	lease, exists := r.leases[host]
	if !exists {
		return nil, false
	}
	return lease, true
}

// UpdateLeaseHeaders dynamically overrides the AddedHeaders of an active host.
func (r *Registry) UpdateLeaseHeaders(fullHost string, newHeaders map[string]string) error {
	r.Lock()
	defer r.Unlock()

	lease, ok := r.leases[fullHost]
	if !ok {
		return fmt.Errorf("active tunnel host %q not found", fullHost)
	}

	lease.AddedHeaders = newHeaders
	return nil
}

// UpdateLeaseRateLimit dynamically overrides the requests rate limit of an active host.
func (r *Registry) UpdateLeaseRateLimit(fullHost string, newLimit int) error {
	r.Lock()
	defer r.Unlock()

	lease, ok := r.leases[fullHost]
	if !ok {
		return fmt.Errorf("active tunnel host %q not found", fullHost)
	}
	// Both, because an admin override is a new baseline rather than a temporary state: if
	// it moved only the effective limit, lifting a quota throttle afterwards would restore
	// the registration-time value and silently undo the administrator's decision (#1959).
	lease.RateLimit = newLimit
	lease.BaseRateLimit = newLimit
	return nil
}

// SetQuotaRateLimitForUser drops every live lease this user holds to `limit`, which is how
// the soft stage of the bandwidth quota is applied (#1959).
//
// BaseRateLimit is deliberately left alone: this is a temporary state the enforcer can lift,
// not a change to what the lease was granted. Returns how many leases were affected so the
// caller can log whether the throttle actually reached anything -- on an edge it reaches the
// leases that edge holds, and on central the ones central holds, which together are all of
// them.
func (r *Registry) SetQuotaRateLimitForUser(userID string, limit int) int {
	r.Lock()
	defer r.Unlock()
	applied := 0
	for _, lease := range r.leases {
		if lease.UserID != userID {
			continue
		}
		lease.RateLimit = limit
		applied++
	}
	return applied
}

// ClearQuotaRateLimitForUser restores every live lease this user holds to the limit it was
// granted at registration, undoing SetQuotaRateLimitForUser (#1959).
//
// Called when a user's allowance is raised or the period rolls over. A lease registered
// before BaseRateLimit existed would carry zero, so a zero base is treated as "nothing to
// restore to" and left alone rather than being reset to unlimited.
func (r *Registry) ClearQuotaRateLimitForUser(userID string) int {
	r.Lock()
	defer r.Unlock()
	restored := 0
	for _, lease := range r.leases {
		if lease.UserID != userID || lease.RateLimit == lease.BaseRateLimit {
			continue
		}
		if lease.BaseRateLimit == 0 && lease.RateLimit > 0 {
			// Restoring to 0 here would mean "no limit at all", which is a stronger
			// grant than the lease ever had. Leave it throttled and say nothing
			// louder than this comment: the next reconnect issues a lease with a
			// correct base.
			continue
		}
		lease.RateLimit = lease.BaseRateLimit
		restored++
	}
	return restored
}

// LeaseSubdomainsForUser lists the distinct subdomain prefixes this user currently holds on
// this node, so a caller can act on each one (#1959).
//
// Returned rather than acted on in place because terminating a lease goes through CleanLease,
// which takes the same lock this holds.
func (r *Registry) LeaseSubdomainsForUser(userID string) []string {
	r.RLock()
	defer r.RUnlock()
	seen := make(map[string]bool)
	var subdomains []string
	for _, lease := range r.leases {
		if lease.UserID != userID || seen[lease.SubdomainPrefix] {
			continue
		}
		seen[lease.SubdomainPrefix] = true
		subdomains = append(subdomains, lease.SubdomainPrefix)
	}
	return subdomains
}

// CheckSubdomain checks a subdomain prefix availability and returns availability, reason if unavailable.
func (r *Registry) CheckSubdomain(subdomainPrefix string, domains []string) (bool, string) {
	return r.CheckSubdomainForUser(subdomainPrefix, domains, "")
}

// CheckSubdomainForUser checks a subdomain prefix availability for a specific user ID.
// If an existing lease belongs to the same user, it is considered available for re-registration / failover.
func (r *Registry) CheckSubdomainForUser(subdomainPrefix string, domains []string, userID string) (bool, string) {
	r.RLock()
	defer r.RUnlock()

	if subdomainPrefix == "" {
		return false, "empty subdomain"
	}

	subdomainPrefix = strings.ToLower(strings.TrimSpace(subdomainPrefix))

	if len(subdomainPrefix) < 3 || len(subdomainPrefix) > 63 {
		return false, "length must be between 3 and 63 characters"
	}

	if r.reservedNames()[subdomainPrefix] {
		return false, "reserved subdomain name"
	}

	if !subdomainRegex.MatchString(subdomainPrefix) {
		return false, "invalid characters (only alphanumeric and hyphens allowed)"
	}

	for _, domain := range domains {
		fullHost := fmt.Sprintf("%s.%s", subdomainPrefix, domain)
		if lease, exists := r.leases[fullHost]; exists {
			if userID != "" && lease.UserID == userID {
				continue
			}
			return false, "subdomain is already taken"
		}
	}

	return true, ""
}

// GenerateSuggestions produces a list of alternative subdomains that are currently available.
func (r *Registry) GenerateSuggestions(subdomainPrefix string, domains []string) []string {
	// Clean the prefix
	cleanPrefix := strings.ToLower(strings.TrimSpace(subdomainPrefix))
	// Remove invalid characters to form a base prefix
	var sb strings.Builder
	for _, ch := range cleanPrefix {
		if (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '-' {
			sb.WriteRune(ch)
		}
	}
	base := sb.String()
	if len(base) < 3 {
		base = "dev-" + base
		if len(base) < 3 {
			base = "dev-tunnel"
		}
	}

	suffixes := []string{"-dev", "-app", "-tunnel", "-se", "-1", "-2", "-3", "-hub", "-node", "-local"}
	var suggestions []string

	for _, suffix := range suffixes {
		candidate := base + suffix
		if len(candidate) > 63 {
			candidate = candidate[:63]
			if strings.HasSuffix(candidate, "-") {
				candidate = candidate[:62]
			}
		}

		available, _ := r.CheckSubdomain(candidate, domains)
		if available {
			suggestions = append(suggestions, candidate)
			if len(suggestions) >= 3 {
				break
			}
		}
	}

	// If we still don't have enough, generate with numeric suffix
	for i := 1; len(suggestions) < 3 && i < 20; i++ {
		candidate := fmt.Sprintf("%s-%d", base, time.Now().UnixNano()%1000+int64(i))
		available, _ := r.CheckSubdomain(candidate, domains)
		if available {
			suggestions = append(suggestions, candidate)
		}
	}

	return suggestions
}

// CleanLease removes a lease and its Chisel user registration.
func (r *Registry) CleanLease(sessionToken string) {
	r.Lock()
	defer r.Unlock()

	leases, exists := r.sessionLeases[sessionToken]
	if !exists {
		return
	}

	for _, lease := range leases {
		if r.OnLeaseCleanup != nil {
			r.OnLeaseCleanup(lease, r.stillServed(sessionToken, lease))
		}

		// r.leases is keyed by host, so a re-registration for the same subdomain
		// replaces the entry rather than adding one. Deleting unconditionally therefore
		// tore down whichever session currently owns the host, which after a failover is
		// a different, live one -- the routing entry vanished while its chisel tunnel
		// stayed up, so the public URL returned 502 indefinitely and nothing swept it
		// afterwards because only this token's sessionLeases entry was removed
		// (issue #1147). Any client re-registering for the same host inside the sweep's
		// 30s grace period hits this, which failover makes routine.
		if current, ok := r.leases[lease.FullHost]; ok && current == lease {
			delete(r.leases, lease.FullHost)
			// Only on the branch that actually removed the routing entry. When the guard
			// above fails, a different live session owns the host, so nothing was
			// released and a visitor should be served normally rather than told the
			// tunnel is briefly away (#1251).
			r.rememberReleasedHost(lease.FullHost)
		}
		// usedPorts is keyed by the port, which is unique per lease, so it needs no guard.
		delete(r.usedPorts, lease.LocalPort)
		slog.Info(fmt.Sprintf("[Server] Cleaned up lease for host %s (local port %d)", lease.FullHost, lease.LocalPort))
	}

	delete(r.sessionLeases, sessionToken)
	r.rememberCleanedSession(sessionToken)
	r.chiselServer.DeleteUser(sessionToken)
}

// LeaseStillServed says what of a lease being cleaned up another session on this gateway goes on
// serving, so the cleanup releases only what is really gone (#2729).
type LeaseStillServed struct {
	// Host: the lease's host now routes to another session, so its DNS name and rate limiter
	// are that session's.
	Host bool
	// Subdomain: another session serves this user's subdomain here, so central's lease record
	// for (subdomain, this node) -- one per pair -- is that session's, and must not be dropped.
	Subdomain bool
}

// stillServed works out LeaseStillServed from the routing table. Caller holds the registry lock.
//
// Register replaces a host's routing entry but leaves the old session in sessionLeases, so a
// client that re-registers here before its old session is swept has two sessions: the sweep
// then cleans the old one up while the new one is live. Telling central the subdomain was
// released dropped the live tunnel -- its DNS was withdrawn and every gateway removed its route
// while the edge kept serving it. Seen in production on 2026-12-16 for 6h48m (#2729).
//
// Judged by who OWNS the routing entries (r.leases), not by which sessions are still listed in
// sessionLeases: a superseded session stays listed until it is swept, and judging by the list
// made the LIVE session's own cleanup (a stop, a kick) look superseded by that stale entry, so
// its release waited on the sweep -- indefinitely if the old port had been handed to another
// tunnel. A subdomain-less lease (a single custom domain) is matched on its host, so two custom
// domains of one user are not mistaken for each other.
func (r *Registry) stillServed(sessionToken string, lease *TunnelLease) LeaseStillServed {
	var s LeaseStillServed
	if cur, ok := r.leases[lease.FullHost]; ok && cur.SessionToken != sessionToken {
		s.Host = true
	}
	for host, o := range r.leases {
		if o.SessionToken == sessionToken || o.UserID != lease.UserID || o.SubdomainPrefix != lease.SubdomainPrefix {
			continue
		}
		if lease.SubdomainPrefix == "" && host != lease.FullHost {
			continue
		}
		s.Subdomain = true
		break
	}
	return s
}

// StartCleanupRoutine periodically checks leases and garbage-collects offline tunnels.
func (r *Registry) StartCleanupRoutine(interval time.Duration) {
	go func() {
		ticker := time.NewTicker(interval)
		for range ticker.C {
			r.cleanupOrphanLeases()
		}
	}()
}

// cleanupOrphanLeases performs the actual check and cleanup of dead leases.
func (r *Registry) cleanupOrphanLeases() {
	r.RLock()
	// Copy session tokens to check outside read lock to prevent deadlocks
	var tokens []string
	for token := range r.sessionLeases {
		tokens = append(tokens, token)
	}
	r.RUnlock()

	for _, token := range tokens {
		r.RLock()
		leases, exists := r.sessionLeases[token]
		if !exists || len(leases) == 0 {
			r.RUnlock()
			continue
		}
		// Check the first lease's creation time and port
		firstLease := leases[0]
		createdAt := firstLease.CreatedAt
		localPort := firstLease.LocalPort
		r.RUnlock()

		// Allow grace period of 30 seconds for initial connection
		if time.Since(createdAt) < 30*time.Second {
			continue
		}

		// Dial localhost:localPort to see if Chisel listener is active
		address := fmt.Sprintf("127.0.0.1:%d", localPort)
		conn, err := net.DialTimeout("tcp", address, 50*time.Millisecond)
		if err != nil {
			// TCP port is not listening. The tunnel has disconnected!
			slog.Info(fmt.Sprintf("[Server] Tunnel session %s appears offline, cleaning up...", token))
			r.CleanLease(token)
		} else {
			conn.Close() //nolint:errcheck
		}
	}
}

// ByteDelta is the traffic one lease has carried since the previous measurement.
//
// Deliberately not db.TunnelMetric: this is a registry-level fact about a lease, and the
// registry has no business knowing about the database or the wire format the control
// channel uses to carry it (#1958).
type ByteDelta struct {
	UserID          string
	SubdomainPrefix string
	FullHost        string
	BytesIn         int64
	BytesOut        int64
	ConnectedAt     time.Time
}

// TakeByteDeltas reports what every live lease has carried since the previous call, and
// advances each lease's watermark in the same critical section, so a byte is handed out
// exactly once.
//
// The advance has to happen on the real lease, which is the whole point of this existing
// (#1958). The periodic collector used to read ListLeases() and then write the watermark
// back onto the *copy* that returns -- LastBytesIn/LastBytesOut are deliberately absent
// from that snapshot, so the assignment went nowhere and the watermark on the real lease
// stayed at zero for the life of the tunnel. Every tick therefore re-reported the lease's
// cumulative total rather than the interval's delta: measured on a lease carrying 1000
// bytes, two ticks recorded 1000 and then 1000 again instead of 1000 and nothing.
//
// Taking and advancing together also makes a caller that loses the result under-report
// rather than double-report, which is the right way round for telemetry that a usage
// quota is meant to be built on.
func (r *Registry) TakeByteDeltas() []ByteDelta {
	// Write lock, not RLock: the watermarks are plain fields on the lease and this is the
	// only writer of them outside OnLeaseCleanup, which CleanLease already calls under the
	// same lock.
	r.Lock()
	defer r.Unlock()

	var deltas []ByteDelta
	for _, lease := range r.leases {
		bytesIn := atomic.LoadUint64(&lease.BytesIn)
		bytesOut := atomic.LoadUint64(&lease.BytesOut)
		diffIn := int64(bytesIn - lease.LastBytesIn)
		diffOut := int64(bytesOut - lease.LastBytesOut)
		lease.LastBytesIn = bytesIn
		lease.LastBytesOut = bytesOut

		if diffIn <= 0 && diffOut <= 0 {
			continue
		}
		deltas = append(deltas, ByteDelta{
			UserID:          lease.UserID,
			SubdomainPrefix: lease.SubdomainPrefix,
			FullHost:        lease.FullHost,
			BytesIn:         diffIn,
			BytesOut:        diffOut,
			ConnectedAt:     lease.CreatedAt,
		})
	}
	return deltas
}

// ListLeases returns a snapshot of all active leases.
func (r *Registry) ListLeases() []*TunnelLease {
	r.RLock()
	defer r.RUnlock()

	var snapshot []*TunnelLease
	for _, lease := range r.leases {
		// Copy fields manually to safely load atomic fields for JSON serialization and avoid copying sync.Mutex
		lCopy := &TunnelLease{
			UserID:          lease.UserID,
			SubdomainPrefix: lease.SubdomainPrefix,
			FullHost:        lease.FullHost,
			SessionToken:    lease.SessionToken,
			LocalPort:       lease.LocalPort,
			TargetPort:      lease.TargetPort,
			RateLimit:       lease.RateLimit,
			ClientIP:        lease.ClientIP,
			BasicAuth:       lease.BasicAuth,
			AddedHeaders:    lease.AddedHeaders,
			Status:          lease.Status,
			BytesIn:         atomic.LoadUint64(&lease.BytesIn),
			BytesOut:        atomic.LoadUint64(&lease.BytesOut),
			CreatedAt:       lease.CreatedAt,
			NodeID:          lease.NodeID,
			LaunchFlags:     lease.LaunchFlags,
			LaunchOverrides: lease.LaunchOverrides,
		}
		snapshot = append(snapshot, lCopy)
	}
	// Sorted, because the loop above walks a MAP and Go randomises map iteration on purpose.
	// Every caller got a different order each time, so the portal tables reshuffled on every
	// telemetry frame with no sort key anyone could name -- the order was entropy (#2143).
	//
	// Done here rather than in each renderer so every consumer is deterministic, including the
	// next one. FullHost is unique per lease, which makes this a total order with no ties to
	// break.
	sort.Slice(snapshot, func(i, j int) bool {
		return snapshot[i].FullHost < snapshot[j].FullHost
	})
	return snapshot
}

// KickLease terminates an active lease by its subdomain prefix and cleans up resources.
// It returns true if a lease was found and kicked, false otherwise.
func (r *Registry) KickLease(subdomainPrefix string) bool {
	r.RLock()
	var targetSessionToken string
	// Find the session token associated with this subdomain prefix.
	// We search across all full hosts because a single prefix might be registered on multiple domains,
	// but they share the same session token.
	for fullHost, lease := range r.leases {
		if strings.HasPrefix(fullHost, subdomainPrefix+".") {
			targetSessionToken = lease.SessionToken
			break
		}
	}
	r.RUnlock()

	if targetSessionToken != "" {
		r.CleanLease(targetSessionToken)
		return true
	}
	return false
}

// GetSessionLeases returns a copy of all leases associated with a session token.
func (r *Registry) GetSessionLeases(sessionToken string) []*TunnelLease {
	r.RLock()
	defer r.RUnlock()

	leases, exists := r.sessionLeases[sessionToken]
	if !exists {
		return nil
	}
	res := make([]*TunnelLease, len(leases))
	copy(res, leases)
	return res
}

// GetActiveVisitorIPs returns a slice of active visitor IPs that have made a request within the timeout.
// It also prunes expired entries to prevent memory leaks.
func (l *TunnelLease) GetActiveVisitorIPs(timeout time.Duration) []string {
	l.VisitorIPsMu.Lock()
	defer l.VisitorIPsMu.Unlock()

	var active []string
	now := time.Now()
	for ip, lastActive := range l.VisitorIPs {
		if now.Sub(lastActive) <= timeout {
			active = append(active, ip)
		} else {
			delete(l.VisitorIPs, ip)
		}
	}
	return active
}

// applyAccessControlsToLeases stamps per-domain rules onto the leases a registration produced.
//
// Shared by the control plane and by an edge, which resolve the values differently -- one reads
// its own database, the other is told by central -- but apply them identically. Keeping the
// host construction in one place matters because it has to match Register's own, or the rules
// land on nothing and the tunnel is served unprotected.
func applyAccessControlsToLeases(r *Registry, subdomainPrefix string, domains []string, accessByDomain map[string]accessControls) {
	if r == nil || len(accessByDomain) == 0 {
		return
	}
	for _, d := range domains {
		ac, ok := accessByDomain[d]
		if !ok {
			continue
		}
		fullHost := d
		if subdomainPrefix != "" {
			fullHost = subdomainPrefix + "." + d
		}
		if !r.ApplyAccessControlsForHost(fullHost, ac) {
			slog.Info(fmt.Sprintf("[Server] Access controls for %s matched no live lease", fullHost))
		}
	}
}

// accessControls is the per-tunnel policy a lease enforces, as stored on its reservation. It
// replaced a positional [3]string (passcode, whitelist, mode) when #2691 added a boolean that the
// tuple could not carry; named fields also stop a call site indexing the wrong slot.
type accessControls struct {
	Passcode     string
	WhitelistIPs string
	AccessMode   string
	// ScanRequestBodies opts the tunnel in to the WAF's request-body rules (#2691).
	ScanRequestBodies bool
}

// accessControlsOf reads a reservation's stored policy.
func accessControlsOf(res *db.SubdomainReservation) accessControls {
	return accessControls{
		Passcode:          res.Passcode,
		WhitelistIPs:      res.WhitelistIPs,
		AccessMode:        res.AccessMode,
		ScanRequestBodies: res.ScanRequestBodies,
	}
}

// reservationAccessControls reads the stored rules for a reservation, so a caller applying them
// to live leases uses exactly what the database now holds rather than what the request asked
// for -- the two differ whenever the service normalises or rejects part of the input.
func (s *Server) reservationAccessControls(subdomain, domain string) (accessControls, bool) {
	if s.db == nil {
		return accessControls{}, false
	}
	res, err := s.db.GetSubdomainReservationByName(subdomain, domain)
	if err != nil || res == nil {
		return accessControls{}, false
	}
	return accessControlsOf(res), true
}

// sessionTokenSuffix renders the last few characters of a session token, enough to correlate two
// log lines about the same tunnel and not enough to be one.
//
// A log line naming a session needs SOMETHING to name it by, and the token is the only handle
// the heartbeat carries. Printing it whole would put a live credential in the log -- which is
// what #2137 took out of the lease serialiser -- so this is the same compromise the redaction
// helpers make elsewhere.
func sessionTokenSuffix(token string) string {
	const shown = 6
	// Withheld unless the token is comfortably longer than what would be shown. At `<= shown`
	// a seven-character token rendered six of its seven characters, which is the token with a
	// hat on. Real tokens are 32 hex characters, so this only ever fires for a malformed or
	// test value -- and those are exactly the ones where printing it whole is least expected.
	if len(token) <= 2*shown {
		return "…"
	}
	return "…" + token[len(token)-shown:]
}
