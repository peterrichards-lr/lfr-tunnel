package main

import (
	"strings"
	"testing"

	"lfr-tunnel/pkg/client"
)

// TestGatewayAccessControlLine covers #2698: the console reports what the gateway enforces, one
// case per mode, never the passcode, and nothing at all for a gateway that reports nothing.
func TestGatewayAccessControlLine(t *testing.T) {
	const mask = "********"
	for _, c := range []struct {
		name     string
		resp     *client.RegisterResponse
		want     string
		reported bool
	}{
		{"older gateway reports nothing", &client.RegisterResponse{}, "", false},
		{"nil response", nil, "", false},
		{"public", &client.RegisterResponse{AccessMode: "public"}, "Public (anyone with the URL can reach it)", true},
		{"passcode", &client.RegisterResponse{AccessMode: "passcode", Passcode: mask}, "Passcode", true},
		{"whitelist", &client.RegisterResponse{AccessMode: "whitelist", WhitelistIPs: "203.0.113.0/24,198.51.100.7"}, "IP whitelist (203.0.113.0/24, 198.51.100.7)", true},
		{"and", &client.RegisterResponse{AccessMode: "and", Passcode: mask, WhitelistIPs: "203.0.113.0/24"}, "Passcode AND IP whitelist (203.0.113.0/24)", true},
		{"or with both", &client.RegisterResponse{AccessMode: "or", Passcode: mask, WhitelistIPs: "203.0.113.0/24"}, "Passcode OR IP whitelist (203.0.113.0/24)", true},
		{"or with passcode only", &client.RegisterResponse{AccessMode: "or", Passcode: mask}, "Passcode", true},
		{"or with neither is public", &client.RegisterResponse{AccessMode: "or"}, "Public (anyone with the URL can reach it)", true},
		// The case the old console got wrong: a passcode is stored, but whitelist mode does not
		// apply it, so it must not be reported.
		{"whitelist mode ignores a stored passcode", &client.RegisterResponse{AccessMode: "whitelist", Passcode: mask, WhitelistIPs: "203.0.113.0/24"}, "IP whitelist (203.0.113.0/24)", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, ok := gatewayAccessControlLine(c.resp)
			if got != c.want || ok != c.reported {
				t.Errorf("got (%q, %v), want (%q, %v)", got, ok, c.want, c.reported)
			}
			if strings.Contains(got, mask) {
				t.Errorf("the line carries the passcode mask: %q", got)
			}
		})
	}
}
