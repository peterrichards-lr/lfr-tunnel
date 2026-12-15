package server

import (
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"lfr-tunnel/pkg/db"
)

// getCurrentUser is a helper to extract the authenticated user from the session cookie
// getCurrentUser returns the user this request should be treated as, which is the
// authenticated user with the View As role applied when the owner is previewing another
// role (#1225). Handlers want this one: it is what makes the preview faithful, since every
// role check in the codebase already funnels through here.
//
// Use getCurrentUserRaw instead when deciding what someone is *allowed* to do rather than
// what they should see.
func (s *Server) getCurrentUser(r *http.Request) (*db.User, error) {
	user, err := s.getCurrentUserRaw(r)
	if err != nil {
		return nil, err
	}
	role := s.sessionViewAsRole(r)
	if role == "" || user == nil {
		return user, nil
	}
	// Only ever downgrade, and only from the owner. Anything else means a session carries a
	// role it was never entitled to set, so ignore it rather than honouring it.
	if !strings.EqualFold(user.Role, "owner") || !viewAsRoles[role] {
		return user, nil
	}
	// Copy, so the preview cannot leak into anything holding the real user.
	preview := *user
	preview.Role = role
	return &preview, nil
}

// getCurrentUserRaw resolves the authenticated user from the session cookie, ignoring any
// View As override.
func (s *Server) getCurrentUserRaw(r *http.Request) (*db.User, error) {
	cookie, err := r.Cookie("lfr_session")
	if err != nil {
		return nil, err
	}
	sessionData, ok := s.sessionStore().loadPortalSession(cookie.Value)
	if !ok {
		return nil, http.ErrNoCookie
	}

	// Handle Owner
	if s.cfg.Owner.UserID != "" && strings.EqualFold(sessionData.Email, s.cfg.Owner.UserID) {
		// Try to get from DB first to get the correct DB ID if it exists
		if s.db != nil {
			if u, err := s.db.GetUserByEmail(sessionData.Email); err == nil {
				return u, nil
			}
		}
		// Fallback to artificial user
		return &db.User{
			ID:        s.cfg.Owner.UserID,
			Email:     sessionData.Email,
			FirstName: s.cfg.Owner.Name,
			Role:      "owner",
		}, nil
	}

	if s.db == nil {
		return nil, http.ErrNoCookie
	}
	return s.db.GetUserByEmail(sessionData.Email)
}

// getCurrentUserOrToken extracts the authenticated user from session cookie or X-Auth-Token/Bearer headers.
func (s *Server) getCurrentUserOrToken(r *http.Request) (*db.User, error) {
	if user, err := s.getCurrentUser(r); err == nil {
		return user, nil
	}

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

	if token != "" {
		if user, ok := s.isValidToken(token); ok && user != nil {
			return user, nil
		}
	}

	return nil, errors.New("unauthorized")
}

// handleGetMe returns the currently authenticated user's profile and role.
func (s *Server) handleGetMe(w http.ResponseWriter, r *http.Request) {
	user, err := s.getCurrentUser(r)
	if err != nil {
		http.Error(w, `{"error":"Unauthorized"}`, http.StatusUnauthorized)
		return
	}

	s.portalActivityMu.Lock()
	s.lastPortalActivity[user.ID] = time.Now()
	s.portalActivityMu.Unlock()

	var sessionToken string
	cookie, err := r.Cookie("lfr_session")
	if err == nil {
		sessionToken = cookie.Value
	}

	resp := s.getUserTelemetryData(user, sessionToken, false)

	// Tell the portal when it is showing a preview, so it can say so and stop offering
	// actions the server will refuse anyway (#1225). role above is already the previewed
	// one; can_view_as reports whether this account may start a preview at all, which has
	// to come from the real role rather than the substituted one.
	if viewAs := s.sessionViewAsRole(r); viewAs != "" {
		resp["view_as"] = viewAs
		resp["read_only"] = true
	}
	if realUser, rerr := s.getCurrentUserRaw(r); rerr == nil && realUser != nil {
		resp["can_view_as"] = strings.EqualFold(realUser.Role, "owner")
	}
	// Whether this session's sign-in already met force_mfa through its SSO provider (#2482). The
	// server enforces that itself; V1 also decides client-side whether to show the TOTP setup
	// intercept, so it needs the same answer -- otherwise V1 forced enrolment the server no longer
	// required, while V2 (which reacts only to the server's 403) did not.
	resp["mfa_satisfied_by_provider"] = s.sessionSatisfiesMFA(r)
	// Whether the identity provider handles MFA for every way into this account, so the portals
	// show that rather than offer the gateway's own TOTP, which nothing would ask for (#2514).
	managed, providerName := s.mfaManagedByProvider(r)
	resp["mfa_managed_by_provider"] = managed
	resp["mfa_provider_name"] = providerName
	// Whether this session's first and last name came from its identity provider, so the
	// portals show them read-only (#2515); with the provider's name for the note.
	namesFromProvider, namesProvider := s.sessionNamesFromProvider(r)
	resp["names_from_provider"] = namesFromProvider
	resp["names_provider_name"] = namesProvider
	// Where Portal V1 is served, for V2's "Classic portal (V1)" link (#2528). Admins only, and
	// absent rather than empty for everyone else: the path is not advertised.
	if classic := s.classicPortalPathFor(r); classic != "" {
		resp["classic_portal_path"] = classic
	}

	// When this session expires, so the portal can warn before it does (#1656).
	//
	// It has to come from the server: the cookie is HttpOnly by design, so the client cannot
	// read its own expiry, and guessing from a login timestamp would be wrong now that the
	// session slides (#1655).
	//
	// Absent rather than zero when there is no session -- a PAT-authenticated caller has no
	// expiry to report, and sending 0 would render as 1970 in anything that trusts the field.
	if sessionToken != "" {
		if data, ok := s.sessionStore().loadPortalSession(sessionToken); ok {
			// The effective deadline, not the sliding one: with an absolute cap configured the
			// session may end before its idle expiry, and the pre-expiry warning reads this
			// field (#1656). Reporting the idle expiry alone would let the cap arrive with no
			// warning while the idle timeout gives fifteen minutes -- an inconsistency a user
			// would notice and could not explain (#1679).
			resp["session_expires_at"] = s.sessionDeadline(data).UTC().Format(time.RFC3339)
		}
	}

	// Outstanding policy consent, and how long is left to give it (#1707).
	//
	// record=true: /api/me is the portal's bootstrap call, so reaching it IS the user's
	// first sight of a new version, and that is what starts their grace window. The
	// recording is idempotent, so the background poll every ten seconds cannot move the
	// deadline.
	//
	// getCurrentUserRaw rather than the previewing copy above: consent belongs to the real
	// account, and an owner previewing a member's view must not be shown -- or able to
	// clear -- somebody else's outstanding ask.
	if realUser, rerr := s.getCurrentUserRaw(r); rerr == nil && realUser != nil {
		consent := s.policyConsentState(realUser, true)
		resp["policy_consent"] = consent
		// Whether THIS session has clicked "Remind me later". Reported separately from the
		// consent state because it is a property of the session, not of the user: the same
		// account logging in elsewhere still gets the gate.
		resp["policy_gate_suppressed"] = consent.Required && s.policyGateSuppressed(r)
		// Diagnostics consent, from the same real account and for the same reason
		// (#1696). Reported here rather than in getUserTelemetryData because the
		// telemetry map is also what the previewing copy is built from, and a consent
		// switch must never render -- let alone be flipped -- against somebody else's
		// account.
		resp["diagnostics_consent"] = diagnosticsConsentState(realUser)
		// The real account's client against min_client_version (#2522), for V2's banner.
		// Read-only: looking at the portal must not start anybody's grace window -- that is
		// started by the client registering a tunnel. Absent when there is nothing to say.
		if mv := s.minVersionState(realUser, realUser.LastClientVersion, false); mv.Required {
			resp["min_version"] = mv
		}
	}

	respondJSON(w, http.StatusOK, resp)
}

// namesFromProviderError is what a change to a provider-owned name is told (#2515).
const namesFromProviderError = "Your first and last name come from your identity provider and are updated each time you sign in. Change them there."

// sessionNamesFromProvider reports whether this request's session took the account's names from
// its identity provider at sign-in (#2515), and that provider's display name.
func (s *Server) sessionNamesFromProvider(r *http.Request) (bool, string) {
	cookie, err := r.Cookie("lfr_session")
	if err != nil {
		return false, ""
	}
	data, ok := s.sessionStore().loadPortalSession(cookie.Value)
	if !ok || !data.NamesFromProvider {
		return false, ""
	}
	for _, p := range s.cfg.SSOProviders {
		if p.ID == data.AuthProvider {
			return true, p.Name
		}
	}
	return true, ""
}

// handleUpdateMe updates the currently authenticated user's profile.
func (s *Server) handleUpdateMe(w http.ResponseWriter, r *http.Request) {
	user, err := s.getCurrentUser(r)
	if err != nil {
		http.Error(w, `{"error":"Unauthorized"}`, http.StatusUnauthorized)
		return
	}

	var req struct {
		FirstName          *string `json:"first_name"`
		LastName           *string `json:"last_name"`
		PreferredName      *string `json:"preferred_name"`
		Timezone           *string `json:"timezone"`
		ThemePreference    *string `json:"theme_preference"`
		NotificationPrefs  *string `json:"notification_prefs"`
		LanguagePreference *string `json:"language_preference"`
		PreferredDomain    *string `json:"preferred_domain"`
		SubdomainStyle     *string `json:"subdomain_style"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"Invalid request payload"}`, http.StatusBadRequest)
		return
	}

	// The identity provider owns the first and last name of a session that signed in through it
	// (#2515). The portals send every field on save, so an unchanged value is fine; a change is
	// refused rather than silently dropped, so the caller knows it did not take.
	if fromProvider, _ := s.sessionNamesFromProvider(r); fromProvider {
		if (req.FirstName != nil && strings.TrimSpace(*req.FirstName) != user.FirstName) ||
			(req.LastName != nil && strings.TrimSpace(*req.LastName) != user.LastName) {
			respondJSON(w, http.StatusConflict, map[string]string{"error": namesFromProviderError})
			return
		}
	}
	if req.FirstName != nil {
		user.FirstName = strings.TrimSpace(*req.FirstName)
	}
	if req.LastName != nil {
		user.LastName = strings.TrimSpace(*req.LastName)
	}
	if req.PreferredName != nil {
		user.PreferredName = strings.TrimSpace(*req.PreferredName)
	}
	if req.Timezone != nil {
		user.Timezone = strings.TrimSpace(*req.Timezone)
	}
	if req.ThemePreference != nil {
		user.ThemePreference = strings.TrimSpace(*req.ThemePreference)
	}
	if req.NotificationPrefs != nil {
		user.NotificationPrefs = strings.TrimSpace(*req.NotificationPrefs)
	}
	if req.LanguagePreference != nil {
		user.LanguagePreference = strings.TrimSpace(*req.LanguagePreference)
	}
	if req.PreferredDomain != nil {
		prefDom := strings.TrimSpace(*req.PreferredDomain)
		if prefDom == "" {
			user.PreferredDomain = ""
		} else {
			valid := false
			for _, d := range s.cfg.Domains {
				if d == prefDom {
					valid = true
					break
				}
			}
			if valid {
				user.PreferredDomain = prefDom
			}
		}
	}
	if req.SubdomainStyle != nil {
		style := strings.TrimSpace(*req.SubdomainStyle)
		if style == "liferay" || style == "words" || style == "heroku" || style == "random" {
			user.SubdomainStyle = style
		}
	}

	if err := s.db.UpdateUser(user); err != nil {
		http.Error(w, `{"error":"Failed to update profile"}`, http.StatusInternalServerError)
		return
	}
	s.invalidateUserCache(user.Email)

	respondJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleUpdateOnboarding(w http.ResponseWriter, r *http.Request) {
	user, err := s.getCurrentUser(r)
	if err != nil {
		http.Error(w, `{"error":"Unauthorized"}`, http.StatusUnauthorized)
		return
	}

	var req struct {
		Status   string `json:"status"`
		LastStep string `json:"last_step"`
		IsRerun  bool   `json:"is_rerun"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"Invalid request payload"}`, http.StatusBadRequest)
		return
	}

	if req.Status == "" {
		http.Error(w, `{"error":"Missing status"}`, http.StatusBadRequest)
		return
	}

	if err := s.db.UpdateUserOnboarding(user.ID, req.Status, req.LastStep, req.IsRerun); err != nil {
		http.Error(w, `{"error":"Failed to update onboarding progress"}`, http.StatusInternalServerError)
		return
	}
	s.invalidateUserCache(user.Email)

	s.writeAudit(user.Email, "user.onboarding_updated", "user", user.ID, fmt.Sprintf("Onboarding status updated to %s (last step: %s, rerun: %t)", req.Status, req.LastStep, req.IsRerun), r)

	respondJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleListTokens returns the current user's PATs.
func (s *Server) handleListTokens(w http.ResponseWriter, r *http.Request) {
	user, err := s.getCurrentUser(r)
	if err != nil {
		http.Error(w, `{"error":"Unauthorized"}`, http.StatusUnauthorized)
		return
	}

	pats, err := s.db.ListPATs(user.ID)
	if err != nil {
		http.Error(w, `{"error":"Failed to list tokens"}`, http.StatusInternalServerError)
		return
	}

	respondJSON(w, http.StatusOK, pats)
}

// handleExportTokensCSV exports the current user's PATs as CSV.
func (s *Server) handleExportTokensCSV(w http.ResponseWriter, r *http.Request) {
	user, err := s.getCurrentUser(r)
	if err != nil {
		http.Error(w, `{"error":"Unauthorized"}`, http.StatusUnauthorized)
		return
	}

	pats, err := s.db.ListPATs(user.ID)
	if err != nil {
		http.Error(w, `{"error":"Failed to list tokens"}`, http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/csv")
	w.Header().Set("Content-Disposition", "attachment;filename=personal_access_tokens.csv")

	writer := csv.NewWriter(w)
	_ = writer.Write([]string{"ID", "Name", "Prefix", "Owner", "ExpiresAt", "CreatedAt"}) //nolint:errcheck

	for _, p := range pats {
		expiresAtStr := "Never"
		if p.ExpiresAt != nil {
			expiresAtStr = p.ExpiresAt.Format(time.RFC3339)
		}
		_ = writer.Write([]string{ //nolint:errcheck
			strconv.FormatInt(p.ID, 10),
			p.Name,
			p.TokenPrefix,
			p.UserID,
			expiresAtStr,
			p.CreatedAt.Format(time.RFC3339),
		})
	}
	writer.Flush()
}

// handleCreateToken creates a new PAT and returns the raw token exactly once.
func (s *Server) handleCreateToken(w http.ResponseWriter, r *http.Request) {
	user, err := s.getCurrentUser(r)
	if err != nil {
		http.Error(w, `{"error":"Unauthorized"}`, http.StatusUnauthorized)
		return
	}

	var req struct {
		Name      string `json:"name"`
		ExpiresIn int    `json:"expires_in_days"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"Invalid request"}`, http.StatusBadRequest)
		return
	}

	name, nameErr := validateTokenName(req.Name)
	if nameErr != nil {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": nameErr.Error()})
		return
	}
	req.Name = name

	// The operator's policy decides this, not the caller's role (#2264).
	//
	// What was here refused a non-admin any token with expires_in_days <= 0. That was the only
	// server-side gate on permanence anywhere, and it answered a question the operator was never
	// asked: whether a non-expiring credential is acceptable on THIS gateway at all. An admin
	// could always mint one, on every gateway, with nothing configurable about it.
	expiresAt, permanenceRequested, err := resolvePATExpiry(s.cfg.NeverExpiresTokens(), req.ExpiresIn, time.Now())
	if err != nil {
		respondWithError(w, err)
		return
	}

	rawToken, err := generateSecureToken()
	if err != nil {
		http.Error(w, `{"error":"Failed to generate token"}`, http.StatusInternalServerError)
		return
	}
	hash := sha256.Sum256([]byte(rawToken))
	hashStr := hex.EncodeToString(hash[:])

	prefix := rawToken[:12]

	pat := &db.PersonalAccessToken{
		UserID:      user.ID,
		TokenHash:   hashStr,
		TokenPrefix: prefix,
		Name:        req.Name,
		ExpiresAt:   expiresAt,
		// Recorded on the row at creation rather than left for the holder to raise
		// separately: they already asked, by choosing "never", and making them ask twice
		// is a request flow that loses requests (#2267).
		PermanenceState: permanenceStateFor(permanenceRequested),
	}

	if err := s.db.CreatePAT(pat); err != nil {
		slog.Info(fmt.Sprintf("[API] Failed to save PAT: %v", err))
		http.Error(w, `{"error":"Failed to create token"}`, http.StatusInternalServerError)
		return
	}

	_ = s.db.WriteAuditEntry(&db.AuditEntry{ //nolint:errcheck
		ActorID:    user.Email,
		Action:     "token.created",
		TargetType: "token",
		TargetID:   prefix,
		IPAddress:  s.clientIP(r),
	})

	// Return the raw token EXACTLY ONCE
	respondJSON(w, http.StatusCreated, map[string]interface{}{
		"id":           pat.ID,
		"name":         pat.Name,
		"token_prefix": pat.TokenPrefix,
		"raw_token":    rawToken, // The user MUST copy this now
		"expires_at":   pat.ExpiresAt,
	})
}

// handleDeleteToken revokes a PAT
func (s *Server) handleDeleteToken(w http.ResponseWriter, r *http.Request) {
	user, err := s.getCurrentUser(r)
	if err != nil {
		http.Error(w, `{"error":"Unauthorized"}`, http.StatusUnauthorized)
		return
	}

	tokenIDStr := path.Base(r.URL.Path)
	tokenID, err := strconv.ParseInt(tokenIDStr, 10, 64)
	if err != nil {
		http.Error(w, `{"error":"Invalid token ID"}`, http.StatusBadRequest)
		return
	}

	// Make sure the token belongs to this user (or user is admin/owner)
	ownsToken := false
	if user.Role == "admin" || user.Role == "owner" {
		ownsToken = true
	} else {
		pats, err := s.db.ListPATs(user.ID)
		if err != nil {
			http.Error(w, `{"error":"Server error"}`, http.StatusInternalServerError)
			return
		}
		for _, p := range pats {
			if p.ID == tokenID {
				ownsToken = true
				break
			}
		}
	}

	if !ownsToken {
		http.Error(w, `{"error":"Not found"}`, http.StatusNotFound)
		return
	}

	if err := s.db.RevokePAT(tokenID); err != nil {
		http.Error(w, `{"error":"Failed to revoke token"}`, http.StatusInternalServerError)
		return
	}

	_ = s.db.WriteAuditEntry(&db.AuditEntry{ //nolint:errcheck
		ActorID:    user.Email,
		Action:     "token.revoked",
		TargetType: "token",
		TargetID:   strconv.FormatInt(tokenID, 10),
		IPAddress:  s.clientIP(r),
	})

	respondJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleAnalyticsPing(w http.ResponseWriter, r *http.Request) {
	user, err := s.getCurrentUser(r)
	if err != nil {
		http.Error(w, `{"error":"Unauthorized"}`, http.StatusUnauthorized)
		return
	}
	portalVer := r.URL.Query().Get("portal")
	if portalVer == "v1" || portalVer == "v2" {
		s.writeAudit(user.Email, db.ActionPortalVisit, "portal", portalVer, "User visited the portal dashboard", r)
	}
	respondJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleGetAnalytics returns analytics data for the authenticated user and globally if admin.
func (s *Server) handleGetAnalytics(w http.ResponseWriter, r *http.Request) {
	if s.db == nil {
		slog.Info("handleGetAnalytics: db is nil")
		http.Error(w, `{"error":"Database not enabled"}`, http.StatusNotImplemented)
		return
	}

	user, err := s.getCurrentUser(r)
	if err != nil {
		slog.Info(fmt.Sprintf("handleGetAnalytics: getCurrentUser failed: %v", err))
		http.Error(w, `{"error":"Unauthorized"}`, http.StatusUnauthorized)
		return
	}

	daysStr := r.URL.Query().Get("days")
	days := 30
	if daysStr != "" {
		if parsed, err := strconv.Atoi(daysStr); err == nil && parsed >= 0 {
			days = parsed
		}
	}
	isAdmin := user.Role == "admin" || user.Role == "owner"

	slog.Info(fmt.Sprintf("handleGetAnalytics: user=%s, role=%s, isAdmin=%v", user.Email, user.Role, isAdmin))

	subject, err := s.analyticsSubject(r, user, isAdmin)
	if err != nil {
		http.Error(w, `{"error":"No such user"}`, http.StatusNotFound)
		return
	}

	userStats, err := s.db.GetUserAnalytics(subject.ID, days)
	if err != nil {
		slog.Info(fmt.Sprintf("handleGetAnalytics: GetUserAnalytics failed: %v", err))
		http.Error(w, `{"error":"Failed to fetch user analytics"}`, http.StatusInternalServerError)
		return
	}

	// The window the figures below actually cover, stated rather than left to be inferred
	// (#1981). Every number on the Analytics screen was an unlabelled aggregate, so the ~54x
	// inflation the #1970 watermark bug left in tunnel_metrics could not be told apart from
	// corrected data -- and "last week versus this week" was unanswerable. `from` is empty
	// exactly when the window is unbounded, which is the All Time option.
	windowFrom, windowTo := db.AnalyticsWindow(days)
	period := map[string]interface{}{
		"days": days,
		"from": "",
		"to":   windowTo.Format(time.RFC3339),
	}
	if !windowFrom.IsZero() {
		period["from"] = windowFrom.Format(time.RFC3339)
	}

	resp := map[string]interface{}{
		"period":   period,
		"personal": userStats,
		// Whose figures these are, stated rather than inferred (#1294). The UI has to label the
		// panel, and a client that worked it out from the request it sent would show the wrong
		// name the moment the server declined to honour a user_id -- which is exactly what
		// happens to a non-admin who passes one.
		"subject": map[string]string{
			"id":    subject.ID,
			"email": subject.Email,
			"name":  displayName(subject),
		},
	}

	if subject.ID != user.ID {
		s.auditAnalyticsView(user, subject, r)
	}

	if isAdmin {
		globalStats, err := s.db.GetGlobalAnalytics(days)
		if err != nil {
			slog.Info(fmt.Sprintf("handleGetAnalytics: GetGlobalAnalytics failed: %v", err))
			http.Error(w, `{"error":"Failed to fetch global analytics"}`, http.StatusInternalServerError)
			return
		}

		nodeDistribution := make(map[string]int)
		if s.registry != nil {
			for range s.registry.ListLeases() {
				nodeDistribution["control"]++
			}
		}
		s.edgeLeasesMu.Lock()
		for _, userLeases := range s.edgeLeases {
			for _, el := range userLeases {
				node := el.NodeID
				if node == "" {
					node = "control"
				}
				nodeDistribution[node]++
			}
		}
		s.edgeLeasesMu.Unlock()
		globalStats.NodeDistribution = nodeDistribution
		globalStats.NodeDaily = padNodeDaily(globalStats.NodeDaily, s.knownNodeIDs())
		globalStats.NodeTotals = padNodeTotals(globalStats.NodeTotals, s.knownNodeIDs())

		slog.Info(fmt.Sprintf("handleGetAnalytics: globalStats loaded successfully (TopUsers: %d, Daily: %d)", len(globalStats.TopUsers), len(globalStats.Daily)))
		resp["global"] = globalStats
	}

	respondJSON(w, http.StatusOK, resp)
}

// knownNodeIDs is every gateway this deployment expects sessions from: the configured edges
// plus the control plane, which the metrics query already coalesces an empty node_id to.
//
// Read through edgeNodes() rather than cfg.EdgeNodes so a SIGHUP reload is reflected -- the
// startup value goes stale the moment an edge is added or withdrawn (#1309).
func (s *Server) knownNodeIDs() []string {
	nodes := []string{"control"}
	for _, e := range s.edgeNodes() {
		if e.ID != "" && e.ID != "control" {
			nodes = append(nodes, e.ID)
		}
	}
	return nodes
}

// padNodeDaily gives every known gateway a point on every day already in the series, filling
// the gaps with zero (#1648).
//
// The query behind NodeDaily groups the rows that exist, so a gateway that carried no sessions
// in the window produces no rows and gets no line at all -- it vanishes rather than flatlining.
// For an edge on a power schedule that is most of the time, which is how it came to look as
// though the panel only showed running gateways. It never filtered on running state; there was
// simply nothing to plot.
//
// A missing line and a zero line mean different things, and rendering them identically hides
// exactly what #1150 built this panel to show: an edge that has stopped receiving sessions.
//
// Only days already present are filled. Inventing days would extend the x-axis past the range
// the query was asked for, and an empty series stays empty so the UI can still say "no session
// data recorded yet" rather than drawing flat lines through a period with no data at all.
func padNodeDaily(existing []db.NodeDailySession, knownNodes []string) []db.NodeDailySession {
	if len(existing) == 0 || len(knownNodes) == 0 {
		return existing
	}

	seen := make(map[string]struct{}, len(existing))
	dates := make([]string, 0)
	dateSeen := make(map[string]struct{})
	for _, e := range existing {
		seen[e.Date+"|"+e.NodeID] = struct{}{}
		if _, ok := dateSeen[e.Date]; !ok {
			dateSeen[e.Date] = struct{}{}
			dates = append(dates, e.Date)
		}
	}

	padded := existing
	for _, d := range dates {
		for _, n := range knownNodes {
			if _, ok := seen[d+"|"+n]; ok {
				continue
			}
			padded = append(padded, db.NodeDailySession{Date: d, NodeID: n, Sessions: 0})
		}
	}

	// Sorted the same way the query returns it (date, then node) so the series is stable and
	// the UI's date axis does not depend on insertion order.
	sort.Slice(padded, func(i, j int) bool {
		if padded[i].Date != padded[j].Date {
			return padded[i].Date < padded[j].Date
		}
		return padded[i].NodeID < padded[j].NodeID
	})
	return padded
}

// padNodeTotals gives every known gateway a row in the per-gateway bandwidth breakdown, at zero
// if it moved nothing in the window (#1981).
//
// Same reasoning as padNodeDaily, and the same reason it matters more here than it looks: the
// query groups the rows that exist, so a gateway whose reporting path has died produces no row
// and disappears from the table entirely. An absent row reads as "not part of this deployment";
// a zero row reads as "carried nothing", which is the finding. #1958/#1970 was precisely an edge
// whose bytes stopped being recorded, and it was invisible.
//
// Unlike padNodeDaily this pads even an empty result: there is no x-axis to invent points along,
// and "every gateway moved nothing" is a legitimate, informative answer.
func padNodeTotals(existing []db.NodeBandwidth, knownNodes []string) []db.NodeBandwidth {
	if len(knownNodes) == 0 {
		return existing
	}

	seen := make(map[string]struct{}, len(existing))
	for _, e := range existing {
		seen[e.NodeID] = struct{}{}
	}

	padded := existing
	if padded == nil {
		padded = make([]db.NodeBandwidth, 0, len(knownNodes))
	}
	for _, n := range knownNodes {
		if _, ok := seen[n]; ok {
			continue
		}
		padded = append(padded, db.NodeBandwidth{NodeID: n})
	}

	// Busiest first, ties by name -- the same order the query returns, so padding cannot change
	// how the table reads.
	sort.Slice(padded, func(i, j int) bool {
		li := padded[i].BytesIn + padded[i].BytesOut
		lj := padded[j].BytesIn + padded[j].BytesOut
		if li != lj {
			return li > lj
		}
		return padded[i].NodeID < padded[j].NodeID
	})
	return padded
}

// handleMFASetup generates a new TOTP secret and returns setup details.
// mfaManagedByProviderError is what an enrolment attempt is told when the identity provider
// handles MFA (#2514).
const mfaManagedByProviderError = "Multi-factor authentication is handled by your identity provider when you sign in, so this gateway does not use its own authenticator codes."

func (s *Server) handleMFASetup(w http.ResponseWriter, r *http.Request) {
	u, err := s.getCurrentUser(r)
	if err != nil {
		http.Error(w, `{"error":"Unauthorized"}`, http.StatusUnauthorized)
		return
	}

	// Nothing would ever ask for the code (#2514): refuse to enrol it rather than let the user
	// believe it protects the account. Removing one enrolled earlier stays allowed.
	if managed, _ := s.mfaManagedByProvider(r); managed {
		respondJSON(w, http.StatusConflict, map[string]string{"error": mfaManagedByProviderError})
		return
	}

	secret, otpauthURL, err := s.portalService.MFASetup(u)
	if err != nil {
		respondWithError(w, err)
		return
	}

	respondJSON(w, http.StatusOK, map[string]string{
		"secret":      secret,
		"otpauth_url": otpauthURL,
	})
}

// handleMFAEnable validates the provided TOTP code and activates MFA for the user.
func (s *Server) handleMFAEnable(w http.ResponseWriter, r *http.Request) {
	u, err := s.getCurrentUser(r)
	if err != nil {
		http.Error(w, `{"error":"Unauthorized"}`, http.StatusUnauthorized)
		return
	}

	// As handleMFASetup (#2514).
	if managed, _ := s.mfaManagedByProvider(r); managed {
		respondJSON(w, http.StatusConflict, map[string]string{"error": mfaManagedByProviderError})
		return
	}

	var req struct {
		Secret string `json:"secret"`
		Code   string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"Invalid request"}`, http.StatusBadRequest)
		return
	}

	if err := s.portalService.MFAEnable(u, req.Secret, req.Code, s.clientIP(r)); err != nil {
		if err == ErrInvalidRequest {
			http.Error(w, `{"error":"Invalid verification code"}`, http.StatusBadRequest)
			return
		}
		respondWithError(w, err)
		return
	}
	s.invalidateUserCache(u.Email)

	s.writeAudit(u.Email, "mfa.enabled", "user", u.Email, "Enabled TOTP multi-factor authentication", r)
	respondJSON(w, http.StatusOK, map[string]string{"status": "success"})
}

// handleMFADisable deactivates MFA for the authenticated user after validating their code.
func (s *Server) handleMFADisable(w http.ResponseWriter, r *http.Request) {
	u, err := s.getCurrentUser(r)
	if err != nil {
		http.Error(w, `{"error":"Unauthorized"}`, http.StatusUnauthorized)
		return
	}

	var req struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"Invalid request"}`, http.StatusBadRequest)
		return
	}

	if err := s.portalService.MFADisable(u, req.Code, s.clientIP(r)); err != nil {
		if err == ErrInvalidRequest {
			http.Error(w, `{"error":"Invalid verification code"}`, http.StatusBadRequest)
			return
		}
		respondWithError(w, err)
		return
	}
	s.invalidateUserCache(u.Email)

	s.writeAudit(u.Email, "mfa.disabled", "user", u.Email, "Disabled TOTP multi-factor authentication", r)
	respondJSON(w, http.StatusOK, map[string]string{"status": "success"})
}

// handleMFAVerify completes the 2FA login verification step and issues the final session token.
func (s *Server) handleMFAVerify(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TempToken string `json:"temp_token"`
		Code      string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"Invalid request"}`, http.StatusBadRequest)
		return
	}

	// An SSO sign-in's token travels in an HttpOnly cookie rather than through the page (#2517).
	fromCookie := false
	if req.TempToken == "" {
		if c, cerr := r.Cookie(ssoMFACookie); cerr == nil {
			req.TempToken, fromCookie = c.Value, true
		}
	}

	user, sessionToken, err := s.portalService.MFAVerify(req.TempToken, req.Code, s.clientIP(r))
	if err != nil {
		if err == ErrUnauthorized {
			http.Error(w, `{"error":"Invalid verification code or session"}`, http.StatusUnauthorized)
			return
		}
		respondWithError(w, err)
		return
	}
	s.invalidateUserCache(user.Email)
	if fromCookie {
		http.SetCookie(w, &http.Cookie{Name: ssoMFACookie, Value: "", Path: ssoMFACookiePath, MaxAge: -1, HttpOnly: true})
	}

	http.SetCookie(w, s.newSessionCookie(r, sessionToken, http.SameSiteLaxMode,
		s.sessionDeadline(PortalSessionData{
			ExpiresAt: time.Now().Add(s.cfg.PortalSessionDuration),
			CreatedAt: time.Now().UTC(),
		})))

	respondJSON(w, http.StatusOK, map[string]string{"status": "success"})
}

// performGDPRDeletionAndAnonymization executes a complete, compliant account deletion & anonymization.
//
// It takes the user already resolved by the caller, not an email to look up again: an email lookup
// returns the oldest of any case duplicates, so an admin erasing the newer one erased the
// original account instead (#2469).
func (s *Server) performGDPRDeletionAndAnonymization(user *db.User, r *http.Request) error {
	if s.db == nil {
		return errors.New("database not configured")
	}

	// 1. Kick any active tunnels matching this user
	leases := s.registry.ListLeases()
	for _, lease := range leases {
		if lease.UserID == user.ID || strings.EqualFold(lease.UserID, user.Email) {
			s.registry.KickLease(lease.SubdomainPrefix)
		}
	}

	// 2. Revoke and delete all personal access tokens
	pats, err := s.db.ListPATs(user.ID)
	if err == nil {
		for _, pat := range pats {
			_ = s.db.RevokePAT(pat.ID) //nolint:errcheck
		}
	}

	// 3. Generate a secure, unique, and anonymized user ID hash for GDPR compliance
	h := sha256.Sum256([]byte(user.Email))
	anonymizedID := fmt.Sprintf("gdpr-deleted-user-%s", hex.EncodeToString(h[:8]))

	// 4. Anonymize historical audit logs and bandwidth metrics
	_ = s.db.AnonymizeUserData(user.ID, anonymizedID) //nolint:errcheck
	if user.Email != user.ID {
		_ = s.db.AnonymizeUserData(user.Email, anonymizedID) //nolint:errcheck
	}

	// 5. Send a final GDPR-deleted/anonymized confirmation email BEFORE purging profile
	if s.notifications != nil && s.notifications.Sender() != nil {
		subject := s.GetTranslation(user.LanguagePreference, "account_deleted_subject")
		greetingName := user.FirstName
		if greetingName == "" {
			greetingName = "there"
		}
		body := fmt.Sprintf(`Hi %s,<br/><br/>
Your Liferay Tunnel account has been successfully deleted and anonymised in accordance with your Right to Be Forgotten (GDPR).<br/><br/>
Your profile details (first name, last name, and preferences) and all active personal access tokens have been completely purged from our servers, and your historical bandwidth metrics and audit trails have been permanently anonymised.<br/><br/>
Best regards,<br/>
Liferay Tunnel Team`, html.EscapeString(greetingName))

		plainBody := fmt.Sprintf("Hi %s,\n\nYour Liferay Tunnel account has been successfully deleted and anonymised under GDPR.\n\nBest regards,\nLiferay Tunnel Team", greetingName)
		// Synchronous, as it was: this runs before the profile is purged in step 6, and the
		// address it is sent to is about to stop existing. The error is still deliberately not
		// propagated -- a failed confirmation must not abort an erasure the user is entitled to
		// -- but it is no longer discarded: sendNotification has logged and audited it (#1732).
		_ = s.sendNotification(notifyAccountDeleted, user.Email, subject, body, plainBody) //nolint:errcheck
	}

	// 5b. Destroy any collected diagnostic log bundles (#1894).
	//
	// The schema carries ON DELETE CASCADE, so the row below would take these with it. Done
	// explicitly anyway, and BEFORE the user row goes, for two reasons: the count is worth
	// having in the log of an erasure, and a future change to how users are deleted -- a soft
	// delete, an anonymise-in-place -- would silently stop the cascade firing while this line
	// keeps working. Belt and braces is the right posture for the one operation that must not
	// leave data behind.
	if n, derr := s.db.DeleteDiagnosticsBundlesForUser(user.ID); derr != nil {
		slog.Error(fmt.Sprintf("[GDPR] Could not delete diagnostic bundles for %s: %v", user.Email, derr))
	} else if n > 0 {
		slog.Info(fmt.Sprintf("[GDPR] Deleted %d diagnostic log bundle(s) for %s", n, user.Email))
	}

	// 6. Delete the actual profile record from the users database entirely
	err = s.db.DeleteUser(user.ID)
	if err != nil {
		return err
	}
	s.invalidateUserCache(user.Email)

	// 7. Write an anonymous audit log confirming account deletion
	s.writeAudit("system", "user.gdpr_deleted", "user", anonymizedID, "User account successfully deleted and anonymised", r)

	return nil
}

// handleSelfDeleteAccount handles user self-initiated deletion from their Account Settings.
func (s *Server) handleSelfDeleteAccount(w http.ResponseWriter, r *http.Request) {
	user, err := s.getCurrentUser(r)
	if err != nil {
		http.Error(w, `{"error":"Unauthorized"}`, http.StatusUnauthorized)
		return
	}

	// Prevent Owner from self-deleting
	if s.cfg.Owner.UserID != "" && strings.EqualFold(user.Email, s.cfg.Owner.UserID) {
		http.Error(w, `{"error":"Forbidden: The system Owner account cannot be deleted. Please transfer ownership first."}`, http.StatusForbidden)
		return
	}

	var req struct {
		ConfirmEmail string `json:"confirm_email"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"Invalid request payload"}`, http.StatusBadRequest)
		return
	}

	if !strings.EqualFold(req.ConfirmEmail, user.Email) {
		http.Error(w, `{"error":"Email confirmation does not match your active account email address."}`, http.StatusBadRequest)
		return
	}

	err = s.performGDPRDeletionAndAnonymization(user, r)
	if err != nil {
		http.Error(w, `{"error":"Failed to delete and anonymise account"}`, http.StatusInternalServerError)
		return
	}

	http.SetCookie(w, s.clearSessionCookie(r))

	respondJSON(w, http.StatusOK, map[string]string{"status": "success"})
}

// handleAdminDeleteUser processes an admin-initiated user account deletion (GDPR).
func (s *Server) handleAdminDeleteUser(w http.ResponseWriter, r *http.Request, actor string) {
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
			http.Error(w, `{"error":"Failed to find user"}`, http.StatusInternalServerError)
		}
		return
	}

	// Prevent deleting Owner
	if s.cfg.Owner.UserID != "" && strings.EqualFold(user.Email, s.cfg.Owner.UserID) {
		http.Error(w, `{"error":"Forbidden: Cannot delete the system Owner account."}`, http.StatusForbidden)
		return
	}

	err = s.performGDPRDeletionAndAnonymization(user, r)
	if err != nil {
		http.Error(w, `{"error":"Failed to delete and anonymise user"}`, http.StatusInternalServerError)
		return
	}

	respondJSON(w, http.StatusOK, map[string]string{"status": "success"})
}

// getPortalBaseURL constructs the portal's base URL from the incoming request.
//
// An EDGE has no portal, so it must point at the control plane's rather than derive one from its
// own hostname. The derivation below prefixes "tunnel." onto a configured domain, which is right
// for central -- its domain is the apex and tunnel.<apex> is its hostname -- and wrong for every
// edge, whose domain is already a subdomain. On edge-apac it produced
// https://tunnel.apac.lfr-demo.se/portal, a name with no DNS record and no vhost: it does not
// even fall through the zone wildcard, because *.lfr-demo.se matches one label and "tunnel.apac"
// is two. A developer whose token was rejected got a dead link at the moment they needed the
// portal to fix their credentials (#1473).
//
// control_plane_url is set on an edge and empty on central, so it doubles as the "am I an edge"
// signal. cfg.PortalURL still wins where an operator has set it explicitly -- see
// respondRegisterResponse, which checks that first.
func (s *Server) getPortalBaseURL(r *http.Request) string {
	if cp := strings.TrimSuffix(strings.TrimSpace(s.cfg.ControlPlaneURL), "/"); cp != "" {
		return cp
	}
	if r == nil {
		if len(s.cfg.Domains) > 0 {
			return "https://tunnel." + s.cfg.Domains[0]
		}
		return "https://localhost"
	}
	host := r.Host
	scheme := "https"
	if r.TLS == nil && r.Header.Get("X-Forwarded-Proto") != "https" {
		scheme = "http"
	}

	// If the request Host is a subdomain (other than tunnel. or the raw apex domain),
	// rewrite it to tunnel.<apex_domain> so that links point to the portal.
	for _, domain := range s.cfg.Domains {
		if host == domain {
			return fmt.Sprintf("%s://tunnel.%s", scheme, domain)
		}
		if strings.HasSuffix(host, "."+domain) {
			prefix := strings.TrimSuffix(host, "."+domain)
			if prefix != "tunnel" {
				return fmt.Sprintf("%s://tunnel.%s", scheme, domain)
			}
		}
	}

	return fmt.Sprintf("%s://%s", scheme, host)
}

// Notification: confirms an outcome the user asked for and can see in the portal.
func (s *Server) sendSubdomainReservedEmail(user *db.User, subdomain, domain string, expiresAt *time.Time, r *http.Request) {
	if s.notifications == nil || s.notifications.Sender() == nil || !shouldSendTo(user, emailNotification) {
		return
	}
	lang := user.LanguagePreference
	baseURL := s.getPortalBaseURL(r)
	portalLink := baseURL + PortalV2Base

	formattedExpiry := "Never"
	if expiresAt != nil {
		formattedExpiry = expiresAt.Format("2006-01-02 15:04:05 MST")
	}

	body, err := s.renderEmailTemplate(lang, "subdomain_reserved.html", map[string]interface{}{
		"Name":       user.FirstName,
		"Subdomain":  subdomain,
		"Domain":     domain,
		"ExpiresAt":  formattedExpiry,
		"PortalLink": portalLink,
	})
	if err != nil {
		slog.Info(fmt.Sprintf("[Server] Failed to render subdomain_reserved email: %v", err))
		return
	}
	subject := fmt.Sprintf("Subdomain Reserved: %s.%s", subdomain, domain)
	plain := fmt.Sprintf("Hi %s,\n\nYou have reserved the subdomain %s.%s.\nExpires on: %s\nPortal: %s", user.FirstName, subdomain, domain, formattedExpiry, portalLink)

	s.sendNotificationAsync(notifySubdomainReserved, user.Email, subject, body, plain)
}

// Notification: confirms an outcome the user asked for and can see in the portal.
func (s *Server) sendExtensionApprovedEmail(user *db.User, subdomain, domain string, expiresAt *time.Time, r *http.Request) {
	if s.notifications == nil || s.notifications.Sender() == nil || !shouldSendTo(user, emailNotification) {
		return
	}
	lang := user.LanguagePreference
	baseURL := s.getPortalBaseURL(r)
	portalLink := baseURL + PortalV2Base

	formattedExpiry := "Never"
	isPermanent := true
	if expiresAt != nil {
		formattedExpiry = expiresAt.Format("2006-01-02 15:04:05 MST")
		isPermanent = false
	}

	body, err := s.renderEmailTemplate(lang, "extension_approved.html", map[string]interface{}{
		"Name":        user.FirstName,
		"Subdomain":   subdomain,
		"Domain":      domain,
		"ExpiresAt":   formattedExpiry,
		"IsPermanent": isPermanent,
		"PortalLink":  portalLink,
	})
	if err != nil {
		slog.Info(fmt.Sprintf("[Server] Failed to render extension_approved email: %v", err))
		return
	}
	subject := fmt.Sprintf("Extension Approved: %s.%s", subdomain, domain)
	plain := fmt.Sprintf("Hi %s,\n\nYour extension request for %s.%s has been approved.\nNew Expiration: %s\nPortal: %s", user.FirstName, subdomain, domain, formattedExpiry, portalLink)

	s.sendNotificationAsync(notifyExtensionApproved, user.Email, subject, body, plain)
}

// Transactional: the user's subdomain changed status without them asking. Silence here
// means they discover it when a tunnel they rely on stops resolving as they expect.
func (s *Server) sendSubdomainDemotedEmail(user *db.User, subdomain, domain string, expiresAt *time.Time, r *http.Request) {
	if s.notifications == nil || s.notifications.Sender() == nil || !shouldSendTo(user, emailTransactional) {
		return
	}
	lang := user.LanguagePreference
	baseURL := s.getPortalBaseURL(r)
	portalLink := baseURL + PortalV2Base

	formattedExpiry := "Never"
	if expiresAt != nil {
		formattedExpiry = expiresAt.Format("2006-01-02 15:04:05 MST")
	}

	body, err := s.renderEmailTemplate(lang, "subdomain_demoted.html", map[string]interface{}{
		"Name":       user.FirstName,
		"Subdomain":  subdomain,
		"Domain":     domain,
		"ExpiresAt":  formattedExpiry,
		"PortalLink": portalLink,
	})
	if err != nil {
		slog.Info(fmt.Sprintf("[Server] Failed to render subdomain_demoted email: %v", err))
		return
	}
	subject := fmt.Sprintf("Subdomain Demoted: %s.%s", subdomain, domain)
	plain := fmt.Sprintf("Hi %s,\n\nYour permanent subdomain reservation %s.%s has been demoted back to a standard reservation.\nNew Expiration: %s\nPortal: %s", user.FirstName, subdomain, domain, formattedExpiry, portalLink)

	s.sendNotificationAsync(notifySubdomainDemoted, user.Email, subject, body, plain)
}

// The commented-out sendSubdomainExpiredEmail that used to sit here was removed with #1732.
// It was a dead copy of the discard-the-error pattern this change exists to eliminate, and a
// commented-out one is the worst kind: invisible to the compiler, invisible to the linter, and
// one uncomment away from reintroducing the defect. The live version of that email is
// checkExpiringReservations in server_edge.go, which does go through the funnel.

// getUserMaxReservations resolves the maximum reservations limit for a given user,
// taking into account explicit user overrides, role-specific defaults, and server settings.
func (s *Server) getUserMaxReservations(user *db.User) int {
	if user.MaxReservations != nil {
		return *user.MaxReservations
	}

	if s.cfg.RoleSettings != nil {
		if setting, ok := s.cfg.RoleSettings[user.Role]; ok {
			if setting.MaxReservations != nil {
				return *setting.MaxReservations
			}
		}
	}

	if user.Role == "admin" {
		if s.cfg.AdminMaxReservations != nil {
			return *s.cfg.AdminMaxReservations
		}
		return 3
	}
	if user.Role == "owner" {
		if s.cfg.OwnerMaxReservations != nil {
			return *s.cfg.OwnerMaxReservations
		}
		return -1 // Default infinite for owner!
	}
	return s.cfg.DefaultMaxReservations
}

// getUserMaxCustomDomains resolves the maximum custom-domain limit for a given user, mirroring
// getUserMaxReservations' resolution order above. This is a distinct, smaller quota from
// getUserMaxReservations -- a custom domain (its own Let's Encrypt cert, its own nginx vhost,
// ongoing Certbot renewal) costs meaningfully more to provision than a subdomain on the shared
// wildcard domain, so the two are tracked as separate counters (#1004): a user reserving one
// custom domain and several plain subdomains shouldn't have the custom domain eat into the same
// pool as the cheaper resource.
func (s *Server) getUserMaxCustomDomains(user *db.User) int {
	if user.MaxCustomDomains != nil {
		return *user.MaxCustomDomains
	}

	if s.cfg.RoleSettings != nil {
		if setting, ok := s.cfg.RoleSettings[user.Role]; ok {
			if setting.MaxCustomDomains != nil {
				return *setting.MaxCustomDomains
			}
		}
	}

	if user.Role == "admin" {
		if s.cfg.AdminMaxCustomDomains != nil {
			return *s.cfg.AdminMaxCustomDomains
		}
		return 1
	}
	if user.Role == "owner" {
		if s.cfg.OwnerMaxCustomDomains != nil {
			return *s.cfg.OwnerMaxCustomDomains
		}
		return -1 // Default infinite for owner!
	}
	return s.cfg.DefaultMaxCustomDomains
}

// getUserSubdomainExpiry computes the default expiry date for a subdomain reservation.
// Returns nil if the reservation should be permanent (no expiration).
func (s *Server) getUserSubdomainExpiry(user *db.User) *time.Time {
	return reservationExpiry(s.cfg, resourceKindSubdomain, user, time.Now())
}

// handleListReservations returns a list of reservations held by the current user.
func (s *Server) handleListReservations(w http.ResponseWriter, r *http.Request) {
	user, err := s.getCurrentUser(r)
	if err != nil {
		http.Error(w, `{"error":"Unauthorized"}`, http.StatusUnauthorized)
		return
	}

	list, limit, usedCount, customDomainLimit, customDomainUsedCount, err := s.portalService.ListReservations(user)
	if err != nil {
		respondWithError(w, err)
		return
	}

	respondJSON(w, http.StatusOK, map[string]interface{}{
		"reservations":        list,
		"limit":               limit,
		"used":                usedCount,
		"custom_domain_limit": customDomainLimit,
		"custom_domain_used":  customDomainUsedCount,
	})
}

// handleListVanityDomainStatus returns the current user's own vanity/custom domain
// provisioning status (see #964/#967) -- one entry per domain they've attempted to add,
// showing which stages (nginx config written, certificate issued, live) have been reached
// and, if it failed, which stage and why. Read-only; the write side is entirely handled by
// runVanityDomainHook as the hook actually runs (server_domain.go).
func (s *Server) handleListVanityDomainStatus(w http.ResponseWriter, r *http.Request) {
	user, err := s.getCurrentUser(r)
	if err != nil {
		http.Error(w, `{"error":"Unauthorized"}`, http.StatusUnauthorized)
		return
	}
	if s.db == nil {
		http.Error(w, `{"error":"Database not configured"}`, http.StatusNotImplemented)
		return
	}

	statuses, err := s.db.ListVanityDomainStatusForUser(user.ID)
	if err != nil {
		http.Error(w, `{"error":"Failed to retrieve vanity domain status"}`, http.StatusInternalServerError)
		return
	}

	respondJSON(w, http.StatusOK, statuses)
}

// handleAdminListVanityDomainStatus is the admin-facing variant of
// handleListVanityDomainStatus, returning every domain's provisioning status regardless of
// which user requested it -- useful for troubleshooting on behalf of a user without needing
// them to share their own screen.
func (s *Server) handleAdminListVanityDomainStatus(w http.ResponseWriter, r *http.Request, actor string) {
	if s.db == nil {
		http.Error(w, `{"error":"Database not configured"}`, http.StatusNotImplemented)
		return
	}

	statuses, err := s.db.ListAllVanityDomainStatus()
	if err != nil {
		http.Error(w, `{"error":"Failed to retrieve vanity domain status"}`, http.StatusInternalServerError)
		return
	}

	respondJSON(w, http.StatusOK, statuses)
}

// handleAdminRetryVanityDomain re-runs the "add" hook for a domain, most useful after a
// failed stage: runVanityDomainHook's own StartVanityDomainAttempt call resets every stage
// timestamp for a fresh attempt, so this is safe to call on a domain in any state, not just
// a failed one. Runs in the background like every other call site -- the hook can take up
// to 2 minutes (nginx reload propagation + Certbot), so the response here only confirms the
// retry was queued, not that it succeeded; watch the status update via polling as usual.
func (s *Server) handleAdminRetryVanityDomain(w http.ResponseWriter, r *http.Request, actor string) {
	if s.db == nil {
		http.Error(w, `{"error":"Database not configured"}`, http.StatusNotImplemented)
		return
	}
	fullHost := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/admin/vanity-domain-status/"), "/retry")
	if fullHost == "" {
		http.Error(w, `{"error":"Missing domain"}`, http.StatusBadRequest)
		return
	}

	status, err := s.db.GetVanityDomainStatus(fullHost)
	if err != nil {
		http.Error(w, `{"error":"Failed to look up vanity domain status"}`, http.StatusInternalServerError)
		return
	}
	if status == nil {
		http.Error(w, `{"error":"No tracked status for this domain -- it will be created on the next real add attempt"}`, http.StatusNotFound)
		return
	}

	s.goTracked(func() { s.runVanityDomainHook("add", fullHost, status.UserID) })
	s.writeAudit(actor, "vanity_domain.retry", "vanity_domain", fullHost, "", r)
	respondJSON(w, http.StatusOK, map[string]string{"status": "retry queued"})
}

// handleAdminRemoveVanityDomain tears down a domain's nginx config and certificate (the same
// "remove" path a normal lease cleanup triggers) and clears its tracked status -- for a
// stuck or orphaned entry an admin wants to clear without waiting for the owning lease to
// naturally expire. Runs in the background like handleAdminRetryVanityDomain above.
func (s *Server) handleAdminRemoveVanityDomain(w http.ResponseWriter, r *http.Request, actor string) {
	if s.db == nil {
		http.Error(w, `{"error":"Database not configured"}`, http.StatusNotImplemented)
		return
	}
	fullHost := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/admin/vanity-domain-status/"), "/remove")
	if fullHost == "" {
		http.Error(w, `{"error":"Missing domain"}`, http.StatusBadRequest)
		return
	}

	status, err := s.db.GetVanityDomainStatus(fullHost)
	if err != nil {
		http.Error(w, `{"error":"Failed to look up vanity domain status"}`, http.StatusInternalServerError)
		return
	}
	if status == nil {
		http.Error(w, `{"error":"No tracked status for this domain"}`, http.StatusNotFound)
		return
	}

	s.goTracked(func() { s.runVanityDomainHook("remove", fullHost, status.UserID) })
	s.writeAudit(actor, "vanity_domain.removed", "vanity_domain", fullHost, "", r)
	respondJSON(w, http.StatusOK, map[string]string{"status": "removal queued"})
}

// handleCreateReservation reserves a subdomain for 7 days.
func (s *Server) handleCreateReservation(w http.ResponseWriter, r *http.Request) {
	user, err := s.getCurrentUser(r)
	if err != nil {
		http.Error(w, `{"error":"Unauthorized"}`, http.StatusUnauthorized)
		return
	}

	var req struct {
		Subdomain string `json:"subdomain"`
		Domain    string `json:"domain"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"Invalid request"}`, http.StatusBadRequest)
		return
	}

	res, err := s.portalService.CreateReservation(user, req.Subdomain, req.Domain, s.clientIP(r))
	if err != nil {
		respondWithError(w, err)
		return
	}

	s.sendSubdomainReservedEmail(user, req.Subdomain, req.Domain, res.ExpiresAt, r)

	s.writeAudit(user.Email, "reservation.created", "subdomain", fmt.Sprintf("%s.%s", req.Subdomain, req.Domain), "", r)
	respondJSON(w, http.StatusOK, res)
}

// handleCreateCustomDomain reserves a custom domain from the portal (#2222).
//
// Until this existed, a user who was not admin or owner could not obtain a custom domain at all:
// registration refused them with "Custom domains must be reserved in the portal prior to
// connecting" and no portal route created one. The refusal named a control that was never built.
func (s *Server) handleCreateCustomDomain(w http.ResponseWriter, r *http.Request) {
	user, err := s.getCurrentUser(r)
	if err != nil {
		http.Error(w, `{"error":"Unauthorized"}`, http.StatusUnauthorized)
		return
	}

	var req struct {
		Domain string `json:"domain"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"Invalid request"}`, http.StatusBadRequest)
		return
	}

	res, err := s.portalService.CreateCustomDomain(user, req.Domain, s.clientIP(r))
	if err != nil {
		respondWithError(w, err)
		return
	}

	s.writeAudit(user.Email, "custom_domain.created", "custom_domain", res.Domain, "", r)
	respondJSON(w, http.StatusOK, res)
}

// handleDeleteReservation deletes a reservation.
func (s *Server) handleDeleteReservation(w http.ResponseWriter, r *http.Request) {
	user, err := s.getCurrentUser(r)
	if err != nil {
		http.Error(w, `{"error":"Unauthorized"}`, http.StatusUnauthorized)
		return
	}

	idStr := strings.TrimPrefix(r.URL.Path, "/api/portal/reservations/")
	res, err := s.portalService.DeleteReservation(user, idStr, s.clientIP(r))
	if err != nil {
		respondWithError(w, err)
		return
	}

	// Custom domain reservations (Subdomain == "") no longer get their nginx vhost/certificate
	// torn down on ordinary tunnel disconnect (#1010) -- releasing the reservation here IS the
	// explicit action that should trigger that cleanup now, mirroring
	// handleAdminRemoveVanityDomain's admin-facing equivalent.
	if res != nil && res.Subdomain == "" {
		s.goTracked(func() { s.runVanityDomainHook("remove", res.Domain, res.UserID) })
	}

	if res != nil {
		subName := res.Subdomain
		if subName != "" {
			subName = fmt.Sprintf("%s.%s", res.Subdomain, res.Domain)
		} else {
			subName = res.Domain
		}
		s.writeAudit(user.Email, "reservation.deleted", "subdomain", subName, "", r)
	}

	respondJSON(w, http.StatusOK, map[string]string{"status": "success"})
}

// handleRequestExtension requests an extension for a reservation.
func (s *Server) handleRequestExtension(w http.ResponseWriter, r *http.Request) {
	user, err := s.getCurrentUser(r)
	if err != nil {
		http.Error(w, `{"error":"Unauthorized"}`, http.StatusUnauthorized)
		return
	}

	suffix := strings.TrimPrefix(r.URL.Path, "/api/portal/reservations/")
	parts := strings.Split(suffix, "/")
	if len(parts) == 0 {
		http.Error(w, `{"error":"Invalid reservation ID"}`, http.StatusBadRequest)
		return
	}

	res, err := s.portalService.RequestExtension(user, parts[0], s.clientIP(r))
	if err != nil {
		respondWithError(w, err)
		return
	}

	s.writeAudit(user.Email, "reservation.extension_requested", "subdomain", fmt.Sprintf("%s.%s", res.Subdomain, res.Domain), "", r)
	respondJSON(w, http.StatusOK, res)
}

// handlePromoteReservation promotes an active random tunnel lease to a reservation.
func (s *Server) handlePromoteReservation(w http.ResponseWriter, r *http.Request) {
	user, err := s.getCurrentUser(r)
	if err != nil {
		http.Error(w, `{"error":"Unauthorized"}`, http.StatusUnauthorized)
		return
	}

	var req struct {
		Subdomain string `json:"subdomain"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"Invalid request"}`, http.StatusBadRequest)
		return
	}

	req.Subdomain = strings.ToLower(strings.TrimSpace(req.Subdomain))
	if req.Subdomain == "" {
		http.Error(w, `{"error":"Subdomain is required"}`, http.StatusBadRequest)
		return
	}

	var activeLease *TunnelLease
	if s.registry != nil {
		leases := s.registry.ListLeases()
		for _, l := range leases {
			if l.UserID == user.ID && strings.EqualFold(l.SubdomainPrefix, req.Subdomain) {
				activeLease = l
				break
			}
		}
	}

	if activeLease == nil {
		http.Error(w, `{"error":"No active tunnel session found for this subdomain prefix"}`, http.StatusBadRequest)
		return
	}

	// Fall back to this gateway's own first configured domain rather than a hardcoded
	// one, so a self-hosted deployment never promotes a reservation onto someone
	// else's domain if FullHost is malformed.
	parts := strings.SplitN(activeLease.FullHost, ".", 2)
	domain := ""
	if len(parts) == 2 {
		domain = parts[1]
	} else if len(s.cfg.Domains) > 0 {
		domain = s.cfg.Domains[0]
	}
	if domain == "" {
		http.Error(w, `{"error":"Unable to determine the domain for this subdomain prefix"}`, http.StatusBadRequest)
		return
	}

	res, err := s.portalService.PromoteReservation(user, req.Subdomain, domain, s.clientIP(r))
	if err != nil {
		respondWithError(w, err)
		return
	}

	s.sendSubdomainReservedEmail(user, req.Subdomain, domain, res.ExpiresAt, r)

	s.writeAudit(user.Email, "reservation.promoted", "subdomain", fmt.Sprintf("%s.%s", req.Subdomain, domain), "", r)
	respondJSON(w, http.StatusOK, res)
}

// handleAdminListExtensions lists reservations requesting extension.
func (s *Server) handleAdminListExtensions(w http.ResponseWriter, r *http.Request, actor string) {
	list, err := s.portalService.AdminListExtensions()
	if err != nil {
		respondWithError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, list)
}

// handleAdminListSubdomains lists all registered subdomain reservations in the database with user emails.
func (s *Server) handleAdminListSubdomains(w http.ResponseWriter, r *http.Request, actor string) {
	if s.db == nil {
		http.Error(w, `{"error":"Database not configured"}`, http.StatusNotImplemented)
		return
	}

	reservations, err := s.db.ListAllSubdomainReservations()
	if err != nil {
		http.Error(w, `{"error":"Failed to retrieve subdomain reservations"}`, http.StatusInternalServerError)
		return
	}

	users, err := s.db.ListUsers()
	if err != nil {
		http.Error(w, `{"error":"Failed to retrieve users"}`, http.StatusInternalServerError)
		return
	}

	userMap := make(map[string]string)
	for _, u := range users {
		userMap[u.ID] = u.Email
	}

	type SubdomainResponse struct {
		ID                 int64      `json:"id"`
		UserID             string     `json:"user_id"`
		UserEmail          string     `json:"user_email"`
		Subdomain          string     `json:"subdomain"`
		Domain             string     `json:"domain"`
		ExpiresAt          *time.Time `json:"expires_at,omitempty"`
		ExtensionRequested bool       `json:"extension_requested"`
		Passcode           string     `json:"passcode"`
		WhitelistIPs       string     `json:"whitelist_ips"`
		AccessMode         string     `json:"access_mode"`
		ScanRequestBodies  bool       `json:"scan_request_bodies"`
		CreatedAt          time.Time  `json:"created_at"`
		UpdatedAt          time.Time  `json:"updated_at"`
	}

	resp := make([]SubdomainResponse, 0, len(reservations))
	for _, res := range reservations {
		email := userMap[res.UserID]
		if email == "" {
			email = unknownUserEmail
		}
		resp = append(resp, SubdomainResponse{
			ID:                 res.ID,
			UserID:             res.UserID,
			UserEmail:          email,
			Subdomain:          res.Subdomain,
			Domain:             res.Domain,
			ExpiresAt:          res.ExpiresAt,
			ExtensionRequested: res.ExtensionRequested,
			Passcode:           MaskPasscode(res.Passcode),
			WhitelistIPs:       res.WhitelistIPs,
			AccessMode:         res.AccessMode,
			ScanRequestBodies:  res.ScanRequestBodies,
			CreatedAt:          res.CreatedAt,
			UpdatedAt:          res.UpdatedAt,
		})
	}

	respondJSON(w, http.StatusOK, resp)
}

// handleAdminApproveExtension approves an extension request.
func (s *Server) handleAdminApproveExtension(w http.ResponseWriter, r *http.Request, actor string) {
	suffix := strings.TrimPrefix(r.URL.Path, "/api/admin/reservations/")
	parts := strings.Split(suffix, "/")
	if len(parts) == 0 {
		http.Error(w, `{"error":"Invalid reservation ID"}`, http.StatusBadRequest)
		return
	}

	var req struct {
		Days      int  `json:"days"`
		Permanent bool `json:"permanent"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"Invalid request"}`, http.StatusBadRequest)
		return
	}

	res, err := s.portalService.AdminApproveExtension(actor, parts[0], req.Days, req.Permanent, s.clientIP(r))
	if err != nil {
		respondWithError(w, err)
		return
	}

	user, err := s.db.GetUser(res.UserID)
	if err == nil && user != nil {
		s.sendExtensionApprovedEmail(user, res.Subdomain, res.Domain, res.ExpiresAt, r)
	}

	s.writeAudit(actor, "reservation.extension_approved", "subdomain", fmt.Sprintf("%s.%s", res.Subdomain, res.Domain), fmt.Sprintf("Days: %d, Permanent: %v", req.Days, req.Permanent), r)
	respondJSON(w, http.StatusOK, res)
}

// handleAdminDemoteReservation demotes a permanent reservation.
func (s *Server) handleAdminDemoteReservation(w http.ResponseWriter, r *http.Request, actor string) {
	suffix := strings.TrimPrefix(r.URL.Path, "/api/admin/reservations/")
	parts := strings.Split(suffix, "/")
	if len(parts) == 0 {
		http.Error(w, `{"error":"Invalid reservation ID"}`, http.StatusBadRequest)
		return
	}

	res, err := s.portalService.AdminDemoteReservation(actor, parts[0], s.clientIP(r))
	if err != nil {
		respondWithError(w, err)
		return
	}

	resOwner, err := s.db.GetUser(res.UserID)
	if err == nil && resOwner != nil {
		s.sendSubdomainDemotedEmail(resOwner, res.Subdomain, res.Domain, res.ExpiresAt, r)
	}

	s.writeAudit(actor, "reservation.demoted", "subdomain", fmt.Sprintf("%s.%s", res.Subdomain, res.Domain), "", r)
	respondJSON(w, http.StatusOK, res)
}

// handleAdminOverrideLimit overrides a user's maximum reservation limit.
func (s *Server) handleAdminOverrideLimit(w http.ResponseWriter, r *http.Request, actor string) {
	suffix := strings.TrimPrefix(r.URL.Path, "/api/admin/users/")
	parts := strings.Split(suffix, "/")
	if len(parts) < 2 || parts[1] != "limit" {
		http.Error(w, `{"error":"Invalid URL path"}`, http.StatusBadRequest)
		return
	}
	email, err := url.PathUnescape(parts[0])
	if err != nil {
		http.Error(w, `{"error":"Invalid user email"}`, http.StatusBadRequest)
		return
	}

	var req struct {
		MaxReservations *int `json:"max_reservations"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"Invalid request"}`, http.StatusBadRequest)
		return
	}

	user, err := s.portalService.AdminOverrideLimit(actor, email, req.MaxReservations, s.clientIP(r))
	if err != nil {
		if err == ErrNotFound {
			http.Error(w, `{"error":"User not found"}`, http.StatusNotFound)
			return
		}
		respondWithError(w, err)
		return
	}
	s.invalidateUserCache(user.Email)

	respondJSON(w, http.StatusOK, map[string]interface{}{
		"status":           "success",
		"max_reservations": user.MaxReservations,
	})
}

// handleAdminOverrideTunnelsLimit overrides a user's maximum active tunnels limit.
func (s *Server) handleAdminOverrideTunnelsLimit(w http.ResponseWriter, r *http.Request, actor string) {
	suffix := strings.TrimPrefix(r.URL.Path, "/api/admin/users/")
	parts := strings.Split(suffix, "/")
	if len(parts) < 2 || (parts[1] != "tunnels_limit" && parts[1] != "tunnels-limit") {
		http.Error(w, `{"error":"Invalid URL path"}`, http.StatusBadRequest)
		return
	}
	email, err := url.PathUnescape(parts[0])
	if err != nil {
		http.Error(w, `{"error":"Invalid user email"}`, http.StatusBadRequest)
		return
	}

	var req struct {
		MaxTunnels *int `json:"max_tunnels"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"Invalid request"}`, http.StatusBadRequest)
		return
	}

	user, err := s.portalService.AdminOverrideTunnelsLimit(actor, email, req.MaxTunnels, s.clientIP(r))
	if err != nil {
		if err == ErrNotFound {
			http.Error(w, `{"error":"User not found"}`, http.StatusNotFound)
			return
		}
		respondWithError(w, err)
		return
	}
	s.invalidateUserCache(user.Email)

	respondJSON(w, http.StatusOK, map[string]interface{}{
		"status":             "success",
		"max_active_tunnels": user.MaxTunnels,
	})
}

// handleGenerateSubdomain generates a random subdomain prefix.
func (s *Server) handleGenerateSubdomain(w http.ResponseWriter, r *http.Request) {
	_, err := s.getCurrentUser(r)
	if err != nil {
		http.Error(w, `{"error":"Unauthorized"}`, http.StatusUnauthorized)
		return
	}
	style := r.URL.Query().Get("style")
	sub := s.generateRandomSubdomainPrefix(style)
	respondJSON(w, http.StatusOK, map[string]string{"subdomain": sub})
}

type createInvitationRequest struct {
	Subdomain    string `json:"subdomain"`
	Domain       string `json:"domain"`
	Name         string `json:"name"`
	Email        string `json:"email"`
	ValidityDays int    `json:"validity_days"`
}

// handleListInvitations lists the current user's invitations, or all if admin.
func (s *Server) handleListInvitations(w http.ResponseWriter, r *http.Request) {
	user, err := s.getCurrentUser(r)
	if err != nil {
		http.Error(w, `{"error":"Unauthorized"}`, http.StatusUnauthorized)
		return
	}

	list, err := s.portalService.ListInvitations(user)
	if err != nil {
		respondWithError(w, err)
		return
	}

	respondJSON(w, http.StatusOK, list)
}

// handleCreateInvitation creates a new guest invitation.
func (s *Server) handleCreateInvitation(w http.ResponseWriter, r *http.Request) {
	user, err := s.getCurrentUser(r)
	if err != nil {
		http.Error(w, `{"error":"Unauthorized"}`, http.StatusUnauthorized)
		return
	}

	var req createInvitationRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"Invalid request JSON"}`, http.StatusBadRequest)
		return
	}

	scheme := "https"
	if r.TLS == nil {
		scheme = "http"
	}

	invite, claimURL, err := s.portalService.CreateInvitation(
		user, req.Subdomain, req.Domain, req.Name, req.Email, req.ValidityDays,
		s.clientIP(r), s.cfg.PortalURL, scheme, r.Host,
	)
	if err != nil {
		if err == ErrNotFound {
			http.Error(w, `{"error":"Subdomain reservation not found"}`, http.StatusNotFound)
			return
		}
		if err == ErrForbidden {
			http.Error(w, `{"error":"Forbidden: you do not own this subdomain"}`, http.StatusForbidden)
			return
		}
		respondWithError(w, err)
		return
	}

	respondJSON(w, http.StatusCreated, map[string]interface{}{
		"invitation": invite,
		"claim_url":  claimURL,
	})
}

// handleDeleteInvitation revokes/deletes an invitation.
func (s *Server) handleDeleteInvitation(w http.ResponseWriter, r *http.Request) {
	user, err := s.getCurrentUser(r)
	if err != nil {
		http.Error(w, `{"error":"Unauthorized"}`, http.StatusUnauthorized)
		return
	}

	idStr := strings.TrimPrefix(r.URL.Path, "/api/portal/invitations/")
	if err := s.portalService.DeleteInvitation(user, idStr, s.clientIP(r)); err != nil {
		if err == ErrInvalidRequest {
			http.Error(w, `{"error":"Invalid invitation ID"}`, http.StatusBadRequest)
			return
		}
		if err == ErrNotFound {
			http.Error(w, `{"error":"Invitation not found"}`, http.StatusNotFound)
			return
		}
		if err == ErrForbidden {
			http.Error(w, `{"error":"Forbidden: you do not own this invitation"}`, http.StatusForbidden)
			return
		}
		respondWithError(w, err)
		return
	}

	respondJSON(w, http.StatusOK, map[string]string{"status": "success"})
}

// handleClaimInvitation processes the invitation claim and downloads the PKCS#12 client cert bundle.
func (s *Server) handleClaimInvitation(w http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get("token")
	if token == "" {
		http.Error(w, "Missing claim token", http.StatusBadRequest)
		return
	}

	pfxPassword := r.URL.Query().Get("password")
	if pfxPassword == "" {
		pfxPassword = "tunnel"
	}

	pfxBytes, invite, err := s.portalService.ClaimInvitation(token, pfxPassword, s.clientIP(r))
	if err != nil {
		if err == ErrNotFound {
			http.Error(w, "Invalid or expired claim link", http.StatusNotFound)
			return
		}
		if invite != nil {
			if err.Error() == "invitation expired" {
				http.Error(w, "This invitation link has expired", http.StatusGone)
				return
			}
			if err.Error() == "invitation already claimed" {
				http.Error(w, "This invitation link has already been claimed", http.StatusConflict)
				return
			}
			if err.Error() == "server CA not initialized" {
				http.Error(w, "Server Root CA is not initialized", http.StatusInternalServerError)
				return
			}
		}
		slog.Info(fmt.Sprintf("[API] Failed to claim invitation: %v", err))
		http.Error(w, "Failed to sign client certificate or database error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/x-pkcs12")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%s-guest.p12", invite.Subdomain))
	w.Header().Set("Content-Length", strconv.Itoa(len(pfxBytes)))
	if _, err := w.Write(pfxBytes); err != nil {
		log.Printf("[Warning] Failed to write response: %v", err)
	}
}

// handleCSRSignInvitation handles a guest-generated CSR and returns the signed certificate PEM.
func (s *Server) handleCSRSignInvitation(w http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get("token")
	if token == "" {
		http.Error(w, "Missing invitation token", http.StatusBadRequest)
		return
	}

	var bodyBytes []byte
	if r.Body != nil {
		defer r.Body.Close() //nolint:errcheck
		var err error
		bodyBytes, err = io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "Failed to read request body", http.StatusBadRequest)
			return
		}
	}
	if len(bodyBytes) == 0 {
		http.Error(w, "Empty CSR payload", http.StatusBadRequest)
		return
	}

	certBytes, invite, err := s.portalService.CSRSignInvitation(token, bodyBytes, s.clientIP(r))
	if err != nil {
		if err == ErrNotFound {
			http.Error(w, "Invalid or expired invitation token", http.StatusNotFound)
			return
		}
		if invite != nil {
			if err.Error() == "invitation expired" {
				http.Error(w, "This invitation link has expired", http.StatusGone)
				return
			}
			if err.Error() == "invitation already claimed" {
				http.Error(w, "This invitation has already been claimed", http.StatusConflict)
				return
			}
			if err.Error() == "server CA not initialized" {
				http.Error(w, "Server Root CA is not initialized", http.StatusInternalServerError)
				return
			}
		}
		slog.Info(fmt.Sprintf("[API] Failed to sign CSR: %v", err))
		http.Error(w, fmt.Sprintf("Failed to sign CSR or database error: %v", err), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/x-pem-file")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%s-guest.crt", invite.Subdomain))
	w.Header().Set("Content-Length", strconv.Itoa(len(certBytes)))
	if _, err := w.Write(certBytes); err != nil {
		log.Printf("[Warning] Failed to write response: %v", err)
	}
}

type updateAccessControlRequest struct {
	Subdomain    string `json:"subdomain"`
	Domain       string `json:"domain"`
	Passcode     string `json:"passcode"`
	WhitelistIPs string `json:"whitelist_ips"`
	AccessMode   string `json:"access_mode"`
	// ScanRequestBodies is a pointer so an absent field means "leave it as it is" (#2691). The
	// client Inspector and the V1 portal post only the three fields above; with a plain bool,
	// every save from either would silently switch a tunnel's opt-in back off.
	ScanRequestBodies *bool `json:"scan_request_bodies,omitempty"`
}

// handleUpdateReservationAccessControl dynamically updates passcode and whitelist settings on the gateway.
func (s *Server) handleUpdateReservationAccessControl(w http.ResponseWriter, r *http.Request) {
	user, err := s.getCurrentUserOrToken(r)
	if err != nil {
		http.Error(w, `{"error":"Unauthorized"}`, http.StatusUnauthorized)
		return
	}

	var req updateAccessControlRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"Invalid request JSON"}`, http.StatusBadRequest)
		return
	}

	req.Subdomain = strings.TrimSpace(strings.ToLower(req.Subdomain))
	req.Domain = strings.TrimSpace(strings.ToLower(req.Domain))
	req.AccessMode = strings.TrimSpace(strings.ToLower(req.AccessMode))

	if req.Subdomain == "" || req.Domain == "" {
		http.Error(w, `{"error":"Missing subdomain or domain"}`, http.StatusBadRequest)
		return
	}

	// Every mode the UIs offer. They all sent public/passcode/whitelist and were all rejected,
	// so access control could not be set from the client Inspector or from either portal
	// (#2098). The API now speaks the same vocabulary as the things calling it.
	switch req.AccessMode {
	case "", "and", "or", "public", "passcode", "whitelist":
	default:
		http.Error(w,
			`{"error":"Access mode must be one of: public, passcode, whitelist, or, and"}`,
			http.StatusBadRequest)
		return
	}

	if err := s.portalService.UpdateReservationAccessControl(user, req.Subdomain, req.Domain, req.AccessMode, req.Passcode, req.WhitelistIPs, req.ScanRequestBodies, s.clientIP(r)); err != nil {
		if err == ErrNotFound {
			http.Error(w, `{"error":"Reservation not found"}`, http.StatusNotFound)
			return
		}
		if err == ErrForbidden {
			http.Error(w, `{"error":"Forbidden: you do not own this reservation"}`, http.StatusForbidden)
			return
		}
		respondWithError(w, err)
		return
	}

	// The proxy reads access control from the lease, so an edit has to reach the live leases or
	// it would not take effect until the client next reconnected -- which for turning a
	// passcode *on* means the tunnel stays open in the meantime (#1329).
	//
	// The stored passcode is what VerifyPasscode compares against, so it is forwarded exactly
	// as registration already forwards it; this adds no new exposure.
	stored, _ := s.reservationAccessControls(req.Subdomain, req.Domain)
	updated := s.registry.ApplyAccessControlsForSubdomain(req.Subdomain, stored)
	s.BroadcastAccessControlUpdate(req.Subdomain, stored)
	slog.Info(fmt.Sprintf("[Portal] Access control for %s.%s applied to %d local lease(s) and broadcast to edges",
		req.Subdomain, req.Domain, updated))

	s.writeAudit(user.Email, "reservation.access_control_updated", "subdomain", fmt.Sprintf("%s.%s", req.Subdomain, req.Domain),
		fmt.Sprintf("AccessMode: %s, ScanRequestBodies: %t", req.AccessMode, stored.ScanRequestBodies), r)
	respondJSON(w, http.StatusOK, map[string]string{"status": "success"})
}

type updateHeadersRequest struct {
	Subdomain string `json:"subdomain"`
	Domain    string `json:"domain"`
	// AddedHeaders replaces the whole map: the original form, kept for API callers. The portals
	// send Set/Remove instead (#2530), because they hold header names, not values.
	AddedHeaders map[string]string `json:"added_headers"`
	leaseHeaderPatch
}

// handleUpdateReservationHeaders edits the injected headers of an active tunnel, on whichever
// gateway holds it (#2530).
func (s *Server) handleUpdateReservationHeaders(w http.ResponseWriter, r *http.Request) {
	user, err := s.getCurrentUserOrToken(r)
	if err != nil {
		http.Error(w, `{"error":"Unauthorized"}`, http.StatusUnauthorized)
		return
	}

	var req updateHeadersRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"Invalid request JSON"}`, http.StatusBadRequest)
		return
	}

	req.Subdomain = strings.TrimSpace(strings.ToLower(req.Subdomain))
	req.Domain = strings.TrimSpace(strings.ToLower(req.Domain))
	if req.Subdomain == "" || req.Domain == "" {
		http.Error(w, `{"error":"Missing subdomain or domain"}`, http.StatusBadRequest)
		return
	}

	patching := !req.empty()
	if patching {
		if err := req.validate(); err != nil {
			respondJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
	} else if err := validateLeaseHeaders(req.AddedHeaders); err != nil {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	fullHost := fmt.Sprintf("%s.%s", req.Subdomain, req.Domain)
	if lease, exists := s.registry.GetLease(fullHost); exists {
		if !canEditLease(user.ID, user.Role, lease.UserID) {
			http.Error(w, `{"error":"Forbidden: you do not own this tunnel"}`, http.StatusForbidden)
			return
		}
		var err error
		if patching {
			err = s.registry.PatchLeaseHeaders(fullHost, req.leaseHeaderPatch)
		} else {
			err = s.registry.UpdateLeaseHeaders(fullHost, req.AddedHeaders)
		}
		if err != nil {
			respondWithError(w, ErrInternalError)
			return
		}
	} else if el, onEdge := s.findEdgeLease(fullHost); onEdge {
		if !canEditLease(user.ID, user.Role, el.UserID) {
			http.Error(w, `{"error":"Forbidden: you do not own this tunnel"}`, http.StatusForbidden)
			return
		}
		frame := ControlMessage{Type: edgeFrameLeaseHeadersPatch, FullHost: el.FullHost, HeaderSet: req.Set, HeaderRemove: req.Remove}
		if !patching {
			frame = ControlMessage{Type: "lease_headers", Subdomain: el.FullHost, Headers: req.AddedHeaders}
		}
		if !s.sendEdgeControl(el.NodeID, frame) {
			respondJSON(w, http.StatusBadGateway, map[string]string{"error": "The gateway serving this tunnel (" + el.NodeID + ") is not reachable right now; nothing was changed."})
			return
		}
		s.updateEdgeLease(fullHost, func(l *EdgeLease) {
			if patching {
				l.AddedHeaderNames = req.applyToNames(l.AddedHeaderNames)
			} else {
				l.AddedHeaderNames = sortedHeaderNames(req.AddedHeaders)
			}
		})
	} else {
		http.Error(w, `{"error":"Active tunnel not found"}`, http.StatusNotFound)
		return
	}
	s.goTracked(s.BroadcastTelemetry)

	_ = s.db.WriteAuditEntry(&db.AuditEntry{ //nolint:errcheck
		ActorID:    user.Email,
		Action:     "lease.headers_updated",
		TargetType: "lease",
		TargetID:   fullHost,
		Details:    "Custom headers updated dynamically",
		IPAddress:  s.clientIP(r),
		CreatedAt:  time.Now(),
	})

	respondJSON(w, http.StatusOK, map[string]string{"status": "success"})
}

type EdgeActionRequest struct {
	NodeID   string `json:"node_id"`
	Action   string `json:"action"` // "restart", "maintenance_enable", "maintenance_disable", "kick_tunnels"
	Reason   string `json:"reason,omitempty"`
	Duration int    `json:"duration,omitempty"`
}

func (s *Server) handleEdgeAction(w http.ResponseWriter, r *http.Request) {
	user, err := s.getCurrentUser(r)
	if err != nil {
		http.Error(w, `{"error":"Unauthorized"}`, http.StatusUnauthorized)
		return
	}

	if user.Role != "admin" && user.Role != "owner" {
		http.Error(w, `{"error":"Forbidden"}`, http.StatusForbidden)
		return
	}

	var req EdgeActionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"Invalid request JSON"}`, http.StatusBadRequest)
		return
	}

	if req.NodeID == "" {
		http.Error(w, `{"error":"Missing node_id"}`, http.StatusBadRequest)
		return
	}

	actor := user.Email
	if actor == "" {
		actor = user.ID
	}

	switch req.Action {
	case "restart":
		err = s.SendEdgeRestart(req.NodeID)
		s.writeAudit(actor, "edge.restart", "node", req.NodeID, "Triggered regional daemon restart", r)
	case "maintenance_enable":
		reason := req.Reason
		if reason == "" {
			reason = "Administrative Maintenance"
		}
		duration := req.Duration
		if duration <= 0 {
			duration = 30
		}
		err = s.SendEdgeMaintenance(req.NodeID, "enable", duration, reason)
		s.writeAudit(actor, "edge.maintenance", "node", req.NodeID, fmt.Sprintf("Enabled soft maintenance: %s (%d mins)", reason, duration), r)
	case "maintenance_disable":
		err = s.SendEdgeMaintenance(req.NodeID, "disable", 0, "")
		s.writeAudit(actor, "edge.maintenance", "node", req.NodeID, "Disabled soft maintenance", r)
	case "kick_tunnels":
		err = s.SendEdgeKickAll(req.NodeID)
		s.writeAudit(actor, "edge.kick_tunnels", "node", req.NodeID, "Kicked all active tunnels", r)
	default:
		http.Error(w, `{"error":"Unknown action"}`, http.StatusBadRequest)
		return
	}

	if err != nil {
		slog.Info(fmt.Sprintf("[API] Failed to perform edge action %s on %s: %v", req.Action, req.NodeID, err))
		respondJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	respondJSON(w, http.StatusOK, map[string]string{"status": "success"})
}

// handleAdminOverridePreferredDomain overrides a user's preferred domain.
func (s *Server) handleAdminOverridePreferredDomain(w http.ResponseWriter, r *http.Request, actor string) {
	suffix := strings.TrimPrefix(r.URL.Path, "/api/admin/users/")
	parts := strings.Split(suffix, "/")
	if len(parts) < 2 || parts[1] != "preferred-domain" {
		http.Error(w, `{"error":"Invalid URL path"}`, http.StatusBadRequest)
		return
	}
	email, err := url.PathUnescape(parts[0])
	if err != nil {
		http.Error(w, `{"error":"Invalid user email"}`, http.StatusBadRequest)
		return
	}

	var req struct {
		PreferredDomain string `json:"preferred_domain"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"Invalid request"}`, http.StatusBadRequest)
		return
	}

	user, err := s.portalService.AdminOverridePreferredDomain(actor, email, req.PreferredDomain, s.clientIP(r))
	if err != nil {
		if err == ErrNotFound {
			http.Error(w, `{"error":"User not found"}`, http.StatusNotFound)
			return
		}
		http.Error(w, `{"error":"Failed to update user"}`, http.StatusInternalServerError)
		return
	}

	s.writeAudit(actor, "user.updated", "user", user.Email, "Preferred domain updated to "+req.PreferredDomain, r)

	respondJSON(w, http.StatusOK, user)
}

// handleAdminGetSystemSettings retrieves the current system settings.
func (s *Server) handleAdminGetSystemSettings(w http.ResponseWriter, r *http.Request, actor string) {
	rule := s.cfg.DomainAllocationRule
	defaultDomain := s.cfg.DefaultDomain
	maintPagePath := ""

	if s.db != nil {
		if dbRule, err := s.db.GetAdminSetting("domain_allocation_rule"); err == nil && dbRule != "" {
			rule = dbRule
		}
		if dbDef, err := s.db.GetAdminSetting("default_domain"); err == nil && dbDef != "" {
			defaultDomain = dbDef
		}
		if dbMaintPath, err := s.db.GetAdminSetting("maintenance_page_path"); err == nil {
			maintPagePath = dbMaintPath
		}
	}

	vanityPath, vanityEnabled := s.getVanityDomainHookConfig()

	respondJSON(w, http.StatusOK, map[string]interface{}{
		"domain_allocation_rule":    rule,
		"default_domain":            defaultDomain,
		"maintenance_page_path":     maintPagePath,
		"vanity_domain_hook_path":   vanityPath,
		"enable_vanity_domain_hook": vanityEnabled,
	})
}

// handleAdminUpdateSystemSettings updates the system settings.
func (s *Server) handleAdminUpdateSystemSettings(w http.ResponseWriter, r *http.Request, actor string, role string) {
	var req struct {
		DomainAllocationRule   string `json:"domain_allocation_rule"`
		DefaultDomain          string `json:"default_domain"`
		MaintenancePagePath    string `json:"maintenance_page_path"`
		VanityDomainHookPath   string `json:"vanity_domain_hook_path"`
		EnableVanityDomainHook bool   `json:"enable_vanity_domain_hook"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"Invalid request"}`, http.StatusBadRequest)
		return
	}

	// 1. Gating to System Owner
	oldPath, oldEnabled := s.getVanityDomainHookConfig()
	isPathModified := req.VanityDomainHookPath != oldPath
	isEnabledModified := req.EnableVanityDomainHook != oldEnabled

	if role != "owner" && (isPathModified || isEnabledModified) {
		http.Error(w, `{"error":"Only the System Owner is authorized to modify vanity domain hook configurations"}`, http.StatusForbidden)
		return
	}

	// 2. Validate path if modified and not empty
	if isPathModified && req.VanityDomainHookPath != "" {
		if !filepath.IsAbs(req.VanityDomainHookPath) {
			http.Error(w, `{"error":"Vanity domain hook script path must be an absolute path"}`, http.StatusBadRequest)
			return
		}

		cleanPath := filepath.Clean(req.VanityDomainHookPath)

		// Restrict to trusted folders (only on non-Windows platforms to avoid test blocks)
		if runtime.GOOS != "windows" {
			if !strings.HasPrefix(cleanPath, "/usr/local/bin/") && !strings.HasPrefix(cleanPath, "/etc/lfr-tunneld/") {
				http.Error(w, `{"error":"Vanity domain hook script must reside under /usr/local/bin/ or /etc/lfr-tunneld/"}`, http.StatusBadRequest)
				return
			}
		}

		// Check script file status and execution bits
		info, err := os.Stat(cleanPath)
		if err != nil {
			http.Error(w, `{"error":"Vanity domain hook script path does not exist on disk"}`, http.StatusBadRequest)
			return
		}
		if info.IsDir() {
			http.Error(w, `{"error":"Vanity domain hook path must point to a file, not a directory"}`, http.StatusBadRequest)
			return
		}
		if runtime.GOOS != "windows" {
			if info.Mode().Perm()&0111 == 0 {
				http.Error(w, `{"error":"Vanity domain hook script must have execute permissions"}`, http.StatusBadRequest)
				return
			}
		}
	}

	if s.db != nil {
		if err := s.db.SetAdminSetting("domain_allocation_rule", req.DomainAllocationRule); err != nil {
			http.Error(w, `{"error":"Failed to save domain allocation rule"}`, http.StatusInternalServerError)
			return
		}
		if err := s.db.SetAdminSetting("default_domain", req.DefaultDomain); err != nil {
			http.Error(w, `{"error":"Failed to save default domain"}`, http.StatusInternalServerError)
			return
		}
		if err := s.db.SetAdminSetting("maintenance_page_path", req.MaintenancePagePath); err != nil {
			http.Error(w, `{"error":"Failed to save maintenance page path"}`, http.StatusInternalServerError)
			return
		}
		if err := s.db.SetAdminSetting("vanity_domain_hook_path", req.VanityDomainHookPath); err != nil {
			http.Error(w, `{"error":"Failed to save vanity domain hook path"}`, http.StatusInternalServerError)
			return
		}
		if err := s.db.SetAdminSetting("enable_vanity_domain_hook", strconv.FormatBool(req.EnableVanityDomainHook)); err != nil {
			http.Error(w, `{"error":"Failed to save enable vanity domain hook state"}`, http.StatusInternalServerError)
			return
		}
		auditMsg := fmt.Sprintf("Updated Domain Allocation Rule to %s, Default Domain to %s, Maintenance Page Path to %s, Vanity Domain Hook Path to %s, Enable Vanity Domain Hook to %v",
			req.DomainAllocationRule, req.DefaultDomain, req.MaintenancePagePath, req.VanityDomainHookPath, req.EnableVanityDomainHook)
		s.writeAudit(actor, "system.settings.updated", "system", "all", auditMsg, r)
	}

	respondJSON(w, http.StatusOK, req)
}

// Viewing another user's Personal Usage (#1294).
//
// An admin answering "why is this user's bandwidth spiking" could see the global top-users
// table and then had nowhere to click: the analytics endpoint always reported the caller's own
// figures. This makes the subject selectable, without turning it into a session mode -- it is a
// read of one report, so it is a query parameter, and cannot leak into any other page's
// behaviour the way View As (#1225) deliberately does.

// analyticsSubject resolves whose figures to report.
//
// A non-admin passing someone else's user_id gets their OWN figures rather than an error. That
// is deliberate: refusing would answer "does this user exist", turning the parameter into an
// enumeration oracle on an endpoint any authenticated user can reach. Ignoring it tells them
// nothing they did not already know.
func (s *Server) analyticsSubject(r *http.Request, caller *db.User, isAdmin bool) (*db.User, error) {
	requested := strings.TrimSpace(r.URL.Query().Get("user_id"))
	if requested == "" || !isAdmin || requested == caller.ID {
		return caller, nil
	}

	subject, err := s.db.GetUser(requested)
	if err != nil || subject == nil {
		// Only an admin reaches here, and an admin may know a user does not exist.
		return nil, fmt.Errorf("no such user: %s", requested)
	}
	return subject, nil
}

// auditAnalyticsView records that one person read another's usage.
//
// Reading someone else's figures is exactly the sort of access that should leave a trail, and
// the admin audit log already exists for it. Recorded on the read rather than on the UI action,
// so a request made with curl is logged the same as one made by clicking.
func (s *Server) auditAnalyticsView(actor, subject *db.User, r *http.Request) {
	// A failed audit write is worth saying out loud rather than discarding: the entry is the
	// only record that this access happened, and a trail with silent gaps is worse than one
	// known to be incomplete.
	if err := s.db.WriteAuditEntry(&db.AuditEntry{
		ActorID:    actor.Email,
		Action:     "analytics.viewed_user",
		TargetType: "user",
		TargetID:   subject.ID,
		Details:    fmt.Sprintf("Viewed personal usage analytics for %s", subject.Email),
		IPAddress:  s.clientIP(r),
		CreatedAt:  time.Now(),
	}); err != nil {
		slog.Error(fmt.Sprintf("[Audit] Could not record that %s viewed %s's analytics: %v",
			actor.Email, subject.Email, err))
	}
}

// displayName is the friendliest name available for a user, falling back to the email so the
// UI never has to render an empty label.
func displayName(u *db.User) string {
	if name := strings.TrimSpace(u.PreferredName); name != "" {
		return name
	}
	full := strings.TrimSpace(strings.TrimSpace(u.FirstName) + " " + strings.TrimSpace(u.LastName))
	if full != "" {
		return full
	}
	return u.Email
}
