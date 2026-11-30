package client

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
)

// ListReservedSubdomains returns the subdomain names the token's user holds a live reservation
// for, sorted and without duplicates (the same name reserved on two domains is one name here).
// Custom-domain reservations, which have no subdomain, and expired ones are left out.
//
// It exists for #2616: a client started with no subdomain asks for the machine's hostname, and a
// gateway that requires names to be reserved first refuses that. The names returned here are the
// ones the user can actually connect with.
//
// The gateway serving tunnels may be a regional edge, which holds no reservations and answers 421
// naming the control plane. That answer is followed once. As with CheckSubdomain, the token goes
// only in the Authorization header, never in the URL.
func ListReservedSubdomains(serverURL, token string) ([]string, error) {
	names, err := listReservedSubdomains(serverURL, token)
	if gwErr, ok := err.(*GatewayError); ok && gwErr.Status == http.StatusMisdirectedRequest && gwErr.ControlPlane != "" {
		return listReservedSubdomains(gwErr.ControlPlane, token)
	}
	return names, err
}

// reservationsNow is the clock expiry is judged against. A variable so tests can fix it.
var reservationsNow = time.Now

func listReservedSubdomains(serverURL, token string) ([]string, error) {
	base := strings.TrimRight(serverURL, "/")
	req, err := http.NewRequest(http.MethodGet, base+"/api/portal/reservations", nil)
	if err != nil {
		return nil, fmt.Errorf("could not build the request for %s: %w", base, err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")

	resp, err := checkSubdomainClient.Do(req)
	if err != nil {
		return nil, &UnreachableError{ServerURL: base, Err: err}
	}
	defer closeCheckSubdomainBody(resp.Body)

	// Bounded: a user's reservations are a few kilobytes at most.
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return nil, &UnreachableError{ServerURL: base, Err: err}
	}

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized:
		return nil, ErrTokenRefused
	default:
		var refusal struct {
			Error        string `json:"error"`
			ControlPlane string `json:"control_plane"`
		}
		if json.Unmarshal(body, &refusal) != nil {
			refusal.Error = ""
		}
		return nil, &GatewayError{Status: resp.StatusCode, Message: refusal.Error, ControlPlane: refusal.ControlPlane}
	}

	var list struct {
		Reservations []struct {
			Subdomain string     `json:"subdomain"`
			ExpiresAt *time.Time `json:"expires_at"`
		} `json:"reservations"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, fmt.Errorf("the gateway's list of reservations could not be read: %w", err)
	}
	now := reservationsNow()
	seen := map[string]bool{}
	var names []string
	for _, r := range list.Reservations {
		name := strings.ToLower(strings.TrimSpace(r.Subdomain))
		if name == "" || seen[name] {
			continue
		}
		if r.ExpiresAt != nil && !r.ExpiresAt.After(now) {
			continue
		}
		seen[name] = true
		names = append(names, name)
	}
	sort.Strings(names)
	return names, nil
}
