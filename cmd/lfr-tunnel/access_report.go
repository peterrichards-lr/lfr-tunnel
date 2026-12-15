package main

import (
	"strings"

	"lfr-tunnel/pkg/client"
)

// gatewayAccessControlLine describes the access control the GATEWAY reports it is enforcing for
// this tunnel, read from the registration response (#2698).
//
// The console used to print only the local -passcode / -whitelist-ips flags, before registering:
// a reservation protected from the portal printed nothing and looked public, and -passcode on a
// whitelist-mode reservation printed "Passcode Protection is ENABLED" for a passcode the gateway
// does not apply. The response has carried the stored mode, whitelist and masked passcode since
// #2130 (relayed by edges since #2139), and the Inspector already shows them -- so does this now.
//
// ok is false when the gateway reported nothing, which is what an older gateway does; the caller
// then says nothing rather than guess. The passcode itself is never part of the line: the response
// carries only a mask, and whether one is set is all that is shown.
func gatewayAccessControlLine(resp *client.RegisterResponse) (line string, ok bool) {
	if resp == nil || (resp.AccessMode == "" && resp.WhitelistIPs == "" && resp.Passcode == "") {
		return "", false
	}
	ips := strings.TrimSpace(resp.WhitelistIPs)
	whitelist := "IP whitelist"
	if ips != "" {
		whitelist += " (" + strings.Join(strings.Fields(strings.ReplaceAll(ips, ",", " ")), ", ") + ")"
	}
	switch strings.ToLower(strings.TrimSpace(resp.AccessMode)) {
	case "public":
		return "Public (anyone with the URL can reach it)", true
	case "passcode":
		return "Passcode", true
	case "whitelist":
		return whitelist, true
	case "and":
		return "Passcode AND " + whitelist, true
	default:
		// "or", and an empty mode, which the gateway treats as "or": either factor admits, and
		// with only one set, that one is required.
		switch {
		case resp.Passcode != "" && ips != "":
			return "Passcode OR " + whitelist, true
		case resp.Passcode != "":
			return "Passcode", true
		case ips != "":
			return whitelist, true
		default:
			return "Public (anyone with the URL can reach it)", true
		}
	}
}
