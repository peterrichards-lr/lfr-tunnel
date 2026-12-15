package server

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"lfr-tunnel/pkg/db"

	"github.com/gorilla/websocket"
)

var upgrader = websocket.Upgrader{
	ReadBufferSize:  1024,
	WriteBufferSize: 1024,
	CheckOrigin: func(r *http.Request) bool {
		// Secure by default, but allow all hosts for web portal dashboard connections
		return true
	},
}

type wsClient struct {
	server *Server
	conn   *websocket.Conn
	userID string
	role   string
	email  string
	send   chan []byte
	done   chan struct{}
	once   sync.Once
}

func (c *wsClient) close() {
	c.once.Do(func() {
		close(c.done)
		if c.conn != nil {
			_ = c.conn.Close() //nolint:errcheck
		}
	})
}

func (c *wsClient) readPump() {
	defer func() {
		c.server.unregisterWSClient(c)
		c.close()
	}()
	c.conn.SetReadLimit(512)
	_ = c.conn.SetReadDeadline(time.Now().Add(60 * time.Second)) //nolint:errcheck
	c.conn.SetPongHandler(func(string) error {
		_ = c.conn.SetReadDeadline(time.Now().Add(60 * time.Second)) //nolint:errcheck
		return nil
	})
	for {
		_, _, err := c.conn.ReadMessage()
		if err != nil {
			break
		}
	}
}

func (c *wsClient) writePump() {
	ticker := time.NewTicker(30 * time.Second)
	defer func() {
		ticker.Stop()
		c.close()
	}()
	for {
		select {
		case <-c.done:
			return
		case msg := <-c.send:
			_ = c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second)) //nolint:errcheck
			w, err := c.conn.NextWriter(websocket.TextMessage)
			if err != nil {
				return
			}
			if _, err := w.Write(msg); err != nil {
				return
			}
			if err := w.Close(); err != nil {
				return
			}
		case <-ticker.C:
			_ = c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second)) //nolint:errcheck
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

func (s *Server) registerWSClient(c *wsClient) {
	s.wsMutex.Lock()
	s.wsClients[c] = true
	s.wsMutex.Unlock()
}

func (s *Server) unregisterWSClient(c *wsClient) {
	s.wsMutex.Lock()
	delete(s.wsClients, c)
	s.wsMutex.Unlock()
}

// handleTelemetryWS upgrades connection and manages live telemetry streaming.
func (s *Server) handleTelemetryWS(w http.ResponseWriter, r *http.Request) {
	user, err := s.getCurrentUser(r)
	if err != nil {
		http.Error(w, `{"error":"Unauthorized"}`, http.StatusUnauthorized)
		return
	}

	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		slog.Info(fmt.Sprintf("[WS] Upgrade error: %v", err))
		return
	}

	client := &wsClient{
		server: s,
		conn:   conn,
		userID: user.ID,
		role:   user.Role,
		email:  user.Email,
		send:   make(chan []byte, 256),
		done:   make(chan struct{}),
	}

	s.registerWSClient(client)

	go client.writePump()
	go client.readPump()

	// Initial immediate push
	s.pushUserTelemetry(client)
}

// sortedHeaderNames reduces a custom-header map to its NAMES, in a stable order.
//
// The portal's tunnel details panel asks "is anything being injected into this tunnel's
// requests?", and the names answer it. The values do not belong in this payload: the user
// chooses them, "-header Authorization=Bearer ..." is an ordinary use, and an admin or owner
// receives every tunnel on the system here, not only their own. That is precisely the shape of
// #2137, where this same feed carried session tokens and Basic Auth credentials.
//
// Sorted because it is built from a map and Go randomises map iteration deliberately -- the
// defect that made every portal table reshuffle on each frame (#2143). Nil in, nil out, so a
// tunnel with no custom headers omits the key rather than sending an empty array.
func sortedHeaderNames(headers map[string]string) []string {
	if len(headers) == 0 {
		return nil
	}
	names := make([]string, 0, len(headers))
	for name := range headers {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func (s *Server) getUserTelemetryData(user *db.User, sessionToken string, systemWide bool) map[string]interface{} {
	var activeLeases []map[string]interface{}
	if s.registry != nil {
		leases := s.registry.ListLeases()
		for _, l := range leases {
			if l.UserID == user.ID || (systemWide && (user.Role == "admin" || user.Role == "owner")) {
				var passcode, whitelistIPs, accessMode string
				var scanRequestBodies bool
				if s.db != nil {
					parts := strings.SplitN(l.FullHost, ".", 2)
					if len(parts) == 2 {
						domain := parts[1]
						res, err := s.db.GetSubdomainReservationByName(l.SubdomainPrefix, domain)
						if err == nil && res != nil {
							// MASKED. res.Passcode is the stored bcrypt hash, and this map
							// goes over a WebSocket to the browser -- for every tunnel on the
							// system when the viewer is an admin or owner (#2135). The
							// reservations API has masked it since #2101; this path was
							// missed. Nothing renders the field today, which is why it went
							// unnoticed, and is not a reason to keep sending it.
							passcode = MaskPasscode(res.Passcode)
							whitelistIPs = res.WhitelistIPs
							accessMode = res.AccessMode
							scanRequestBodies = res.ScanRequestBodies
						}
					}
				}

				activeLeases = append(activeLeases, map[string]interface{}{
					"launch_flags":        l.LaunchFlags,
					"launch_overrides":    l.LaunchOverrides,
					"added_header_names":  sortedHeaderNames(l.AddedHeaders),
					"subdomain_prefix":    l.SubdomainPrefix,
					"full_host":           l.FullHost,
					"status":              l.Status,
					"bytes_in":            atomic.LoadUint64(&l.BytesIn),
					"bytes_out":           atomic.LoadUint64(&l.BytesOut),
					"rate_limit":          l.RateLimit,
					"user_id":             l.UserID,
					"client_ip":           l.ClientIP,
					"created_at":          l.CreatedAt,
					"node_id":             l.NodeID,
					"visitor_ips":         l.GetActiveVisitorIPs(s.cfg.VisitorTimeout),
					"passcode":            passcode,
					"whitelist_ips":       whitelistIPs,
					"access_mode":         accessMode,
					"scan_request_bodies": scanRequestBodies,
				})
			}
		}
	}

	s.edgeLeasesMu.Lock()
	for userID, userLeasesList := range s.edgeLeases {
		for _, el := range userLeasesList {
			if userID == user.ID || (systemWide && (user.Role == "admin" || user.Role == "owner")) {
				var passcode, whitelistIPs, accessMode string
				var scanRequestBodies bool
				if s.db != nil {
					parts := strings.SplitN(el.FullHost, ".", 2)
					if len(parts) == 2 {
						domain := parts[1]
						res, err := s.db.GetSubdomainReservationByName(el.Subdomain, domain)
						if err == nil && res != nil {
							// Masked, exactly as the local-lease block above. This is the
							// EDGE-hosted copy of the same payload, and it leaked the same
							// bcrypt hash (#2135). Found by the guard after the first one was
							// fixed -- the two blocks are duplicated, so a fix applied to one
							// reads as complete while half the fleet still leaks.
							passcode = MaskPasscode(res.Passcode)
							whitelistIPs = res.WhitelistIPs
							accessMode = res.AccessMode
							scanRequestBodies = res.ScanRequestBodies
						}
					}
				}

				activeLeases = append(activeLeases, map[string]interface{}{
					"launch_flags":        el.LaunchFlags,
					"launch_overrides":    el.LaunchOverrides,
					"added_header_names":  el.AddedHeaderNames,
					"subdomain_prefix":    el.Subdomain,
					"full_host":           el.FullHost,
					"status":              "up",
					"bytes_in":            el.BytesIn,
					"bytes_out":           el.BytesOut,
					"rate_limit":          0,
					"user_id":             el.UserID,
					"client_ip":           el.ClientIP,
					"created_at":          el.CreatedAt,
					"node_id":             el.NodeID,
					"visitor_ips":         []string{},
					"passcode":            passcode,
					"whitelist_ips":       whitelistIPs,
					"access_mode":         accessMode,
					"scan_request_bodies": scanRequestBodies,
				})
			}
		}
	}
	s.edgeLeasesMu.Unlock()

	// Both sources above are maps, and Go randomises map iteration deliberately -- so without
	// this the portal tables reshuffled on every frame, with no sort key anyone could name
	// (#2143). Sorted here, once, so local and edge leases interleave by host rather than
	// arriving as two arbitrary blocks.
	sort.Slice(activeLeases, func(i, j int) bool {
		hostI, _ := activeLeases[i]["full_host"].(string)
		hostJ, _ := activeLeases[j]["full_host"].(string)
		return hostI < hostJ
	})

	resp := map[string]interface{}{
		"id":                  user.ID,
		"email":               user.Email,
		"first_name":          user.FirstName,
		"last_name":           user.LastName,
		"preferred_name":      user.PreferredName,
		"role":                user.Role,
		"status":              user.Status,
		"timezone":            user.Timezone,
		"auth_method":         user.AuthMethod,
		"theme_preference":    user.ThemePreference,
		"language_preference": user.LanguagePreference,
		"notification_prefs":  user.NotificationPrefs,
		"last_login_ip":       user.LastLoginIP,
		"tunnels":             activeLeases,
		"totp_enabled":        user.TOTPEnabled,
		"last_client_version": user.LastClientVersion,
		"last_client_os":      user.LastClientOS,
	}

	if sessionToken != "" {
		if sessionData, ok := s.sessionStore().loadPortalSession(sessionToken); ok {
			if sessionData.PreviousLoginAt != nil {
				resp["last_login_at"] = *sessionData.PreviousLoginAt
			}
			if sessionData.KilledPreviousSession {
				resp["killed_previous_session"] = true
				// Unset it so the UI only alerts once
				sessionData.KilledPreviousSession = false
				s.sessionStore().storePortalSession(sessionToken, sessionData)
			}
		}
	}

	s.broadcastMutex.RLock()
	resp["broadcast_message"] = s.broadcastMessage
	s.broadcastMutex.RUnlock()

	s.targetedMutex.RLock()
	if tm, ok := s.targetedMessages[user.ID]; ok && tm != "" {
		resp["targeted_message"] = tm
	}
	s.targetedMutex.RUnlock()

	s.maintMutex.RLock()
	isMaint := s.maintenanceMode
	maintScheduled := s.maintScheduledAt
	s.maintMutex.RUnlock()

	maintModeStr := "false"
	var secondsLeft int
	if isMaint {
		maintModeStr = "true"
	} else if !maintScheduled.IsZero() && time.Now().Before(maintScheduled) {
		maintModeStr = "pending"
		secondsLeft = int(time.Until(maintScheduled).Seconds())
	}
	resp["maintenance_mode"] = maintModeStr
	if maintModeStr == "pending" {
		resp["maintenance_seconds_left"] = secondsLeft
	}

	resp["iron_curtain"] = s.nginxManager.IsActive()

	return resp
}

func (s *Server) getCachedUser(email string) (*db.User, error) {
	email = strings.ToLower(email)
	if val, ok := s.userCache.Load(email); ok {
		return val.(*db.User), nil
	}
	u, err := s.db.GetUserByEmail(email)
	if err == nil {
		s.userCache.Store(email, u)
	}
	return u, err
}

func (s *Server) invalidateUserCache(email string) {
	if email != "" {
		s.userCache.Delete(strings.ToLower(email))
	}
}

func (s *Server) pushUserTelemetry(c *wsClient) {
	var u *db.User
	var err error
	if s.db != nil {
		u, err = s.getCachedUser(c.email)
	}
	if err != nil || u == nil {
		// Fallback for owner / artificial user
		if s.cfg.Owner.UserID != "" && strings.EqualFold(c.email, s.cfg.Owner.UserID) {
			u = &db.User{
				ID:        s.cfg.Owner.UserID,
				Email:     c.email,
				FirstName: s.cfg.Owner.Name,
				Role:      "owner",
			}
		} else {
			return
		}
	}

	data := s.getUserTelemetryData(u, "", true)
	payload := map[string]interface{}{
		"type": "telemetry",
		"data": data,
	}

	msg, err := json.Marshal(payload)
	if err != nil {
		return
	}

	select {
	case <-c.done:
		return
	case c.send <- msg:
	default:
		// Client is slow, drop connection
		c.close()
	}
}

// BroadcastTelemetry triggers immediate push to all websockets.
func (s *Server) BroadcastTelemetry() {
	s.wsMutex.RLock()
	defer s.wsMutex.RUnlock()
	for client := range s.wsClients {
		s.goTracked(func() { s.pushUserTelemetry(client) })
	}
}

// PushUserTelemetryByID triggers telemetry push to a specific user.
func (s *Server) PushUserTelemetryByID(userID string) {
	s.wsMutex.RLock()
	defer s.wsMutex.RUnlock()
	for client := range s.wsClients {
		if client.userID == userID {
			s.goTracked(func() { s.pushUserTelemetry(client) })
		}
	}
}

// StartTelemetryTicker starts the periodic broadcast loop.
func (s *Server) StartTelemetryTicker() {
	// Tracked: a tick reads the database to build each client's payload, and a tick landing
	// on Stop would otherwise still be reading it after the handle closed (#1833). Returns on
	// s.ctx.Done, which Stop cancels before it waits.
	s.goTracked(func() {
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-s.ctx.Done():
				return
			case <-ticker.C:
				s.BroadcastTelemetry()
			}
		}
	})
}
