package server

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"golang.org/x/time/rate"
)

// getRateLimiter retrieves or creates a rate limiter for an IP.
func (s *Server) getRateLimiter(ip string) *rate.Limiter {
	s.rlMutex.Lock()
	defer s.rlMutex.Unlock()
	entry, exists := s.rateLimiters[ip]
	if !exists {
		// 10 requests per second, burst of 20
		entry = &ipLimiter{
			limiter:  rate.NewLimiter(rate.Limit(10), 20),
			lastSeen: time.Now(),
		}
		s.rateLimiters[ip] = entry
	} else {
		entry.lastSeen = time.Now()
	}
	return entry.limiter
}

// recordViolation counts one refused request against an address and returns the running total
// within the decay window (#1327).
//
// The decay is applied on read rather than only by the cleaner: the cleaner runs every ten
// minutes, so between ticks a stale count would still be live, and the ban it triggers is
// permanent. Checking the age here means the count that decides a ban is always the recent one,
// whatever the cleaner has or has not got to yet.
func (s *Server) recordViolation(ip string) int {
	s.vMutex.Lock()
	defer s.vMutex.Unlock()

	now := time.Now()
	entry, exists := s.violations[ip]
	if !exists || now.Sub(entry.lastSeen) > violationWindow {
		// Either the first violation from this address, or the previous run of them is old
		// enough to have expired. Both start a fresh count.
		entry = &ipViolations{}
		s.violations[ip] = entry
	}
	entry.count++
	entry.lastSeen = now
	return entry.count
}

// startRateLimiterCleaner runs a background routine that periodically prunes stale IP rate limiters.
func (s *Server) startRateLimiterCleaner(ctx context.Context) {
	ticker := time.NewTicker(10 * time.Minute)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				now := time.Now()

				s.rlMutex.Lock()
				for ip, entry := range s.rateLimiters {
					if now.Sub(entry.lastSeen) > violationWindow {
						delete(s.rateLimiters, ip)
					}
				}
				s.rlMutex.Unlock()

				// Violations are pruned on the same ticker and the same window as the limiters
				// they belong to. Without this the map held one entry per address that had ever
				// tripped the limiter, for the life of the process -- on an internet-facing
				// gateway under routine background scanning, that only ever grows.
				s.vMutex.Lock()
				for ip, entry := range s.violations {
					if now.Sub(entry.lastSeen) > violationWindow {
						delete(s.violations, ip)
					}
				}
				s.vMutex.Unlock()
			}
		}
	}()
}

// refuseOverAPIRateLimit enforces the per-address limit on the gateway's own API, with the
// auto-ban behind it, and reports whether it answered the request. Only for the gateway's own
// hosts (#2732): it used to run before the host was known, so a tunnelled site's /api/ paths --
// a Liferay site's /api/jsonws, an app's own REST API -- were held to the gateway's 10 requests a
// second per visitor, and a busy visitor could be auto-banned from the whole fleet for using the
// site they were sent to. A tunnel is limited by its own per-tunnel rate limit instead.
func (s *Server) refuseOverAPIRateLimit(w http.ResponseWriter, r *http.Request, ip string) bool {
	if !strings.HasPrefix(r.URL.Path, "/api/") || s.cfg.DisableAPIRateLimit {
		return false
	}
	limiter := s.getRateLimiter(ip)
	if limiter.Allow() {
		return false
	}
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
			return true
		}
	}

	w.Header().Set("Retry-After", "1")
	http.Error(w, "Too Many Requests", http.StatusTooManyRequests)
	return true
}
