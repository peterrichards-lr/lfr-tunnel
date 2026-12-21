package main

import (
	"context"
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
// auto-reserve) refused that with a 403, so the tunnel never started -- while the startup summary
// said the name was "(auto-assigned)".
//
// #2619: the user's own reservations are looked at FIRST, so a user whose machine name is not
// reserved does not pay for a refused registration on every start:
//
//   - the machine's name is one of them: use it;
//   - exactly one reservation: use it, and say so;
//   - none, or several without the machine's name: ask for the machine's name as before (a role
//     that may auto-reserve still gets it), and if that is refused as unreserved, say what to do
//     -- reserve one, or choose one with -subdomain;
//   - the list cannot be read: ask for the machine's name, exactly as before.
//
// Never a gateway-assigned random name: it is not reserved, so after a failover the client could
// not get it back and the public URL would change mid-session.
//
// An explicit -subdomain, a configured one, and a custom domain are never replaced, and the list
// is not read for them.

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

// reservationLookup is the outcome of reading the user's reservations: the names, or why they
// could not be read.
type reservationLookup struct {
	names []string
	err   error
}

// chooseImplicitSubdomain picks the name to ask for first, from the user's reservations.
func chooseImplicitSubdomain(hostnameSub string, found reservationLookup) string {
	if found.err != nil {
		return hostnameSub
	}
	for _, n := range found.names {
		if n == hostnameSub {
			return hostnameSub
		}
	}
	if len(found.names) == 1 {
		return found.names[0]
	}
	return hostnameSub
}

// unreservedAdvice is what to print when the machine's name was refused as unreserved and no
// reservation could stand in for it.
func unreservedAdvice(cfg *config.ClientConfig, hostnameSub string, found reservationLookup) []string {
	portal := portalURLForAdvice(cfg, "")
	first := fmt.Sprintf("[Client] No subdomain was given, so this machine's name '%s' was asked for, and it is not reserved for you.", hostnameSub)
	switch {
	case found.err != nil:
		return []string{
			first,
			fmt.Sprintf("[Client] Your reserved subdomains could not be read (%v).", found.err),
			fmt.Sprintf("[Client] Run again with -subdomain <a name you have reserved>, or reserve one in the portal: %s", portal),
		}
	case len(found.names) == 0:
		return []string{
			first,
			fmt.Sprintf("[Client] You have no reserved subdomains. Reserve one in the portal, then run with -subdomain <name> or set `subdomain:` in the config file: %s", portal),
		}
	default:
		return []string{
			first,
			fmt.Sprintf("[Client] You have reserved: %s. Choose one with -subdomain <name>, or set `subdomain:` in the config file.", strings.Join(found.names, ", ")),
		}
	}
}

// subdomainSummary is the startup summary's subdomain line: what is actually asked for, and why.
func subdomainSummary(configured, implicit string) string {
	if configured != "" {
		return configured
	}
	if implicit != "" {
		return implicit + " (this machine's name, unless it is not one of your reservations and you hold exactly one other)"
	}
	return "(none)"
}

// registerWithReservedFallback is the startup registration. When sub is only the machine's name,
// the user's reservations decide the name to ask for first (#2619), and a refusal of an
// unreserved machine name is explained from them. It returns the subdomain it registered with.
//
// Startup only: failover and failback re-register with whatever this settled on, so a tunnel
// that started on the reserved name keeps it.
func registerWithReservedFallback(cfg *config.ClientConfig, portMappings []client.PortMapping, sub string, addedHeaders map[string]string) (*client.RegisterResponse, string, *registrationFailure) {
	if implicitSubdomain == "" || sub != implicitSubdomain || cfg.CustomDomain != "" {
		regResp, failure := attemptRegistration(context.Background(), cfg, portMappings, sub, addedHeaders)
		return regResp, sub, failure
	}

	var found reservationLookup
	found.names, found.err = listReservedSubdomains(cfg.ServerURL, cfg.AuthToken)
	chosen := chooseImplicitSubdomain(sub, found)
	if chosen != sub {
		slog.Info(fmt.Sprintf("[Client] Using your reserved subdomain '%s': this machine's name '%s' is not one of your reservations. Pass -subdomain to choose another.", chosen, sub))
	}

	regResp, failure := attemptRegistration(context.Background(), cfg, portMappings, chosen, addedHeaders)
	if failure != nil && chosen == sub && isReserveFirstRefusal(failure.err) {
		failure.advice = unreservedAdvice(cfg, sub, found)
	}
	return regResp, chosen, failure
}
