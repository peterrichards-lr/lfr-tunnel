package server

import (
	"net/http"
	"sort"
)

// Where a reserved name comes from (#2669). The portal shows built-in names muted and
// configured ones in the normal text colour, so an operator can see at a glance what
// reserved_subdomains: added.
const (
	reservedSourceBuiltIn = "built-in"
	reservedSourceConfig  = "config"
)

type reservedSubdomainEntry struct {
	Name   string `json:"name"`
	Source string `json:"source"`
}

type reservedSubdomainsView struct {
	// True when reserved_subdomains: is set in this gateway's config, so it replaces the
	// built-in list rather than the built-in list applying.
	Configured bool                     `json:"configured"`
	Names      []reservedSubdomainEntry `json:"names"`
	// Built-in names the configured list leaves out. They are NOT reserved; the portal shows
	// them so an operator sees the names a tunnel can now claim, which otherwise only appear
	// in a warning in the startup log.
	NotReservedDefaults []string `json:"not_reserved_defaults"`
}

// reservedSubdomainsViewFor builds the view from the list the gateway enforces. Reading the
// registry rather than the config is deliberate: it is the list central actually checks and
// sends to every edge.
func reservedSubdomainsViewFor(enforced []string, configured bool) reservedSubdomainsView {
	view := reservedSubdomainsView{
		Configured:          configured,
		Names:               make([]reservedSubdomainEntry, 0, len(enforced)),
		NotReservedDefaults: []string{},
	}
	inForce := make(map[string]bool, len(enforced))
	for _, name := range enforced {
		inForce[name] = true
		source := reservedSourceConfig
		if defaultReservedSubdomains[name] {
			source = reservedSourceBuiltIn
		}
		view.Names = append(view.Names, reservedSubdomainEntry{Name: name, Source: source})
	}
	for name := range defaultReservedSubdomains {
		if !inForce[name] {
			view.NotReservedDefaults = append(view.NotReservedDefaults, name)
		}
	}
	sort.Slice(view.Names, func(i, j int) bool { return view.Names[i].Name < view.Names[j].Name })
	sort.Strings(view.NotReservedDefaults)
	return view
}

// GET /api/admin/reserved-subdomains (#2669).
func (s *Server) handleAdminReservedSubdomains(w http.ResponseWriter, _ *http.Request) {
	if s.registry == nil {
		http.Error(w, `{"error":"The reserved subdomain list is not available on this node"}`, http.StatusServiceUnavailable)
		return
	}
	respondJSON(w, http.StatusOK, reservedSubdomainsViewFor(
		s.registry.ReservedSubdomains(),
		s.cfg.ReservedSubdomains != nil,
	))
}
