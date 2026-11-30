package main

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"lfr-tunnel/pkg/client"
	"lfr-tunnel/pkg/config"
)

// #2616: a client started with no -subdomain and no `subdomain` in its config asks for the
// machine's hostname. A gateway that requires names to be reserved first (the user's role cannot
// auto-reserve) refuses that with a 403, so the tunnel never started -- while the startup summary
// said the name was "(auto-assigned)".
//
// The hostname stays the first choice: a user who reserved it, or whose role may auto-reserve,
// keeps the stable URL they have today. Only when the gateway refuses it for exactly that reason
// does the client look at the user's own reservations:
//
//   - exactly one: use it, and say so;
//   - several: list them and ask for one with -subdomain;
//   - none: say to reserve one in the portal.
//
// Never a gateway-assigned random name: it is not reserved, so after a failover the client could
// not get it back and the public URL would change mid-session.
//
// An explicit -subdomain or a configured one is never replaced. That refusal stays an error.

// implicitSubdomain is the hostname-derived name this process asked for, or "" when the subdomain
// was given or configured. Set once in main, before anything else reads it.
var implicitSubdomain string

// reserveFirstRefusal is the gateway's message for a name that must be reserved before use
// (pkg/server/registration_policy.go, subdomainMustBeReserved). Matched exactly, as the token
// refusal is: it is the one string that identifies this refusal and no other 403.
const reserveFirstRefusal = "Custom subdomains must be reserved in the portal prior to connecting"

// listReservedSubdomains is the gateway call, a variable so tests can answer it.
var listReservedSubdomains = client.ListReservedSubdomains

// hostnameSubdomain derives the name a client with no subdomain asks for. Unchanged behaviour,
// moved out of main so it can be tested.
func hostnameSubdomain(hostname string, err error) string {
	if err != nil || hostname == "" {
		return "se-dev"
	}
	sub := strings.ToLower(hostname)
	if idx := strings.Index(sub, "."); idx != -1 {
		sub = sub[:idx]
	}
	sub = strings.ReplaceAll(sub, " ", "-")
	return strings.ReplaceAll(sub, "_", "-")
}

// isReserveFirstRefusal reports whether err is the gateway refusing a name only because it is not
// reserved for this user.
func isReserveFirstRefusal(err error) bool {
	var regErr *client.RegistrationError
	return errors.As(err, &regErr) && regErr.StatusCode == http.StatusForbidden && regErr.Message == reserveFirstRefusal
}

// reservedSubdomainFallback decides what to do after the hostname was refused as unreserved. It
// returns the reserved name to register with, or "" and the advice to print instead.
func reservedSubdomainFallback(cfg *config.ClientConfig, hostnameSub string) (string, []string) {
	portal := portalURLForAdvice(cfg, "")
	names, err := listReservedSubdomains(cfg.ServerURL, cfg.AuthToken)
	if err != nil {
		return "", []string{
			fmt.Sprintf("[Client] No subdomain was given, so this machine's name '%s' was asked for, and it is not reserved for you.", hostnameSub),
			fmt.Sprintf("[Client] Your reserved subdomains could not be read (%v).", err),
			fmt.Sprintf("[Client] Run again with -subdomain <a name you have reserved>, or reserve one in the portal: %s", portal),
		}
	}
	switch len(names) {
	case 1:
		return names[0], nil
	case 0:
		return "", []string{
			fmt.Sprintf("[Client] No subdomain was given, so this machine's name '%s' was asked for, and it is not reserved for you.", hostnameSub),
			fmt.Sprintf("[Client] You have no reserved subdomains. Reserve one in the portal, then run with -subdomain <name> or set `subdomain:` in the config file: %s", portal),
		}
	default:
		return "", []string{
			fmt.Sprintf("[Client] No subdomain was given, so this machine's name '%s' was asked for, and it is not reserved for you.", hostnameSub),
			fmt.Sprintf("[Client] You have reserved: %s. Choose one with -subdomain <name>, or set `subdomain:` in the config file.", strings.Join(names, ", ")),
		}
	}
}

// subdomainSummary is the startup summary's subdomain line: what is actually asked for, and why.
func subdomainSummary(configured, implicit string) string {
	if configured != "" {
		return configured
	}
	if implicit != "" {
		return implicit + " (this machine's name; if it is not reserved for you, your one reserved subdomain is used)"
	}
	return "(none)"
}

// registerWithReservedFallback is the startup registration. When sub is only the machine's name
// and the gateway refuses it as unreserved, it registers with the user's one reserved subdomain
// instead, or replaces the advice with what to do. It returns the subdomain it ended up with.
//
// Startup only: failover and failback re-register with whatever this settled on, so a tunnel
// that started on the reserved name keeps it.
func registerWithReservedFallback(cfg *config.ClientConfig, portMappings []client.PortMapping, sub string, addedHeaders map[string]string) (*client.RegisterResponse, string, *registrationFailure) {
	regResp, failure := attemptRegistration(cfg, portMappings, sub, addedHeaders)
	if failure == nil || implicitSubdomain == "" || sub != implicitSubdomain || cfg.CustomDomain != "" || !isReserveFirstRefusal(failure.err) {
		return regResp, sub, failure
	}
	reserved, advice := reservedSubdomainFallback(cfg, sub)
	if reserved == "" {
		failure.advice = advice
		return nil, sub, failure
	}
	slog.Info(fmt.Sprintf("[Client] This machine's name '%s' is not reserved for you, so your reserved subdomain '%s' is used. Pass -subdomain to choose another.", sub, reserved))
	regResp, failure = attemptRegistration(cfg, portMappings, reserved, addedHeaders)
	return regResp, reserved, failure
}
