package server

import (
	"context"
	"lfr-tunnel/pkg/config"
	"net/http/httptest"
	"testing"
)

// No test here may recover() a nil-pointer fault on purpose (#2708). On windows/amd64 a
// recovered hardware exception can corrupt the stack on some Intel CI hosts (golang/go#81238)
// and crash the whole pkg/server run. Test a handler through a real Server instead.

func TestHandleAdminListTokens_Failures(t *testing.T) {
	s := &Server{}
	req := httptest.NewRequest("GET", "/api/admin/tokens", nil)
	w := httptest.NewRecorder()
	s.handleAdminListTokens(w, req, "")
}

func TestHandleAdminDeleteToken_Failures(t *testing.T) {
	s := &Server{}
	req := httptest.NewRequest("DELETE", "/api/admin/tokens/1", nil)
	w := httptest.NewRecorder()
	s.handleAdminDeleteToken(w, req, "")
}

func TestHandleAdminExtendToken_Failures(t *testing.T) {
	s := &Server{}
	req := httptest.NewRequest("POST", "/api/admin/tokens/1/extend", nil)
	w := httptest.NewRecorder()
	s.handleAdminExtendToken(w, req, "")
}

func TestHandleAdminBlacklist_Failures(t *testing.T) {
	s := &Server{}
	req := httptest.NewRequest("GET", "/api/admin/blacklist", nil)
	w := httptest.NewRecorder()
	s.handleAdminBlacklist(w, req, "")
}

func TestHandleAdminAuditLog_Failures(t *testing.T) {
	s := &Server{}
	req := httptest.NewRequest("GET", "/api/admin/audit", nil)
	w := httptest.NewRecorder()
	s.handleAdminAuditLog(w, req, "")
}

func TestHandleAdminPatchUser_Failures(t *testing.T) {
	s := &Server{}
	req := httptest.NewRequest("PATCH", "/api/admin/users/1", nil)
	w := httptest.NewRecorder()
	s.handleAdminPatchUser(w, req, "", "")
}

func TestStartRateLimiterCleaner_Failures(t *testing.T) {
	s := &Server{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.startRateLimiterCleaner(ctx)
}

func TestCheckExpiringReservations_Failures(t *testing.T) {
	s := &Server{
		cfg: &config.ServerConfig{},
	}
	s.checkExpiringReservations()
}
