package server

import (
	"strings"
	"testing"

	chserver "github.com/jpillora/chisel/server"
)

func TestRegistryRegister(t *testing.T) {
	// Initialize real Chisel server for integration test
	chiselServer, err := chserver.NewServer(&chserver.Config{
		Reverse: true,
	})
	if err != nil {
		t.Fatalf("failed to create chisel server: %v", err)
	}

	reg := NewRegistry(chiselServer)

	domains := []string{"liferay.com", "liferay-tunnel.com"}
	ports := []PortMapping{
		{LocalPort: 8080},
		{LocalPort: 3000, NameSuffix: "assets"},
	}

	// Register
	token, remotes, err := reg.Register("test-user", "alpha-se", ports, domains, 0, "127.0.0.1", "", nil)
	if err != nil {
		t.Fatalf("failed to register: %v", err)
	}

	if token == "" {
		t.Error("expected non-empty session token")
	}

	// 2 ports requested -> we expect 2 remotes returned
	if len(remotes) != 2 {
		t.Errorf("expected 2 remotes, got %d", len(remotes))
	}

	// Verify remotes format (e.g. "R:10001:localhost:8080")
	for _, remote := range remotes {
		if !strings.HasPrefix(remote, "R:") {
			t.Errorf("unexpected remote format: %s", remote)
		}
	}

	// Verify leases are present in registry
	lease1, exists1 := reg.GetLease("alpha-se.liferay.com")
	if !exists1 {
		t.Error("expected alpha-se.liferay.com to exist")
	}

	lease2, exists2 := reg.GetLease("alpha-se-assets.liferay-tunnel.com")
	if !exists2 {
		t.Error("expected alpha-se-assets.liferay-tunnel.com to exist")
	}

	if lease1.LocalPort == lease2.LocalPort {
		t.Errorf("expected different local ports for different targets, got %d for both", lease1.LocalPort)
	}
}

func TestRegistryDuplicateSubdomain(t *testing.T) {
	chiselServer, _err := chserver.NewServer(&chserver.Config{Reverse: true})
	_ = _err //nolint:errcheck
	reg := NewRegistry(chiselServer)
	domains := []string{"liferay.com"}

	_, _, err := reg.Register("test-user", "beta-se", []PortMapping{{LocalPort: 8080}}, domains, 0, "127.0.0.1", "", nil)
	if err != nil {
		t.Fatalf("first registration failed: %v", err)
	}

	_, _, err = reg.Register("test-user-2", "beta-se", []PortMapping{{LocalPort: 8080}}, domains, 0, "127.0.0.1", "", nil)
	if err == nil {
		t.Error("expected second registration with same subdomain to fail")
	}
}

func TestRegistryCleanup(t *testing.T) {
	chiselServer, _err := chserver.NewServer(&chserver.Config{Reverse: true})
	_ = _err //nolint:errcheck
	reg := NewRegistry(chiselServer)
	domains := []string{"liferay.com"}

	token, _, err := reg.Register("test-user", "gamma-se", []PortMapping{{LocalPort: 8080}}, domains, 0, "127.0.0.1", "", nil)
	if err != nil {
		t.Fatalf("registration failed: %v", err)
	}

	// Verify it exists
	_, exists := reg.GetLease("gamma-se.liferay.com")
	if !exists {
		t.Fatal("expected lease to exist")
	}

	// Clean up
	reg.CleanLease(token)

	// Verify it is gone
	_, exists = reg.GetLease("gamma-se.liferay.com")
	if exists {
		t.Error("expected lease to be cleaned up")
	}
}

func TestRegistryValidation(t *testing.T) {
	chiselServer, _err := chserver.NewServer(&chserver.Config{Reverse: true})
	_ = _err //nolint:errcheck
	reg := NewRegistry(chiselServer)
	domains := []string{"liferay.com"}
	ports := []PortMapping{{LocalPort: 8080}}

	tests := []struct {
		subdomain  string
		shouldPass bool
	}{
		{"valid-sub", true},
		{"ok123", true},
		{"a", false},           // Too short
		{"invalid_sub", false}, // Has underscore
		{"sub-", false},        // Ends with hyphen
		{"-sub", false},        // Starts with hyphen
		{"www", false},         // Reserved
		{"admin", false},       // Reserved
		{"api", false},         // Reserved
		{"portal", false},      // Reserved
	}

	for _, tt := range tests {
		_, _, err := reg.Register("test-user", tt.subdomain, ports, domains, 0, "127.0.0.1", "", nil)
		if tt.shouldPass && err != nil {
			t.Errorf("expected subdomain %s to pass, but got error: %v", tt.subdomain, err)
		}
		if !tt.shouldPass && err == nil {
			t.Errorf("expected subdomain %s to be rejected, but it succeeded", tt.subdomain)
		}
	}
}

func TestRegistryCheckSubdomain(t *testing.T) {
	chiselServer, _err := chserver.NewServer(&chserver.Config{Reverse: true})
	_ = _err //nolint:errcheck
	reg := NewRegistry(chiselServer)
	domains := []string{"liferay.com"}

	// Verify an empty prefix
	available, reason := reg.CheckSubdomain("", domains)
	if available || reason != "empty subdomain" {
		t.Errorf("expected empty subdomain check to fail, got available=%v, reason=%q", available, reason)
	}

	// Verify short prefix
	available, reason = reg.CheckSubdomain("ab", domains)
	if available || !strings.Contains(reason, "length") {
		t.Errorf("expected short subdomain check to fail, got available=%v, reason=%q", available, reason)
	}

	// Verify reserved name
	available, reason = reg.CheckSubdomain("admin", domains)
	if available || !strings.Contains(reason, "reserved") {
		t.Errorf("expected reserved subdomain check to fail, got available=%v, reason=%q", available, reason)
	}

	// #2667: memory.lfr-demo.se is a non-tunnel hostname, so neither a lease nor a
	// reservation may claim it.
	available, reason = reg.CheckSubdomain("memory", domains)
	if available || !strings.Contains(reason, "reserved") {
		t.Errorf("expected memory to be reserved, got available=%v, reason=%q", available, reason)
	}
	if reg.isValidSubdomain("Memory") {
		t.Error("expected isValidSubdomain to refuse memory (any case) as reserved")
	}

	// Verify invalid characters
	available, reason = reg.CheckSubdomain("foo_bar", domains)
	if available || !strings.Contains(reason, "invalid characters") {
		t.Errorf("expected invalid chars check to fail, got available=%v, reason=%q", available, reason)
	}

	// Verify valid and free subdomain
	available, reason = reg.CheckSubdomain("alpha-se", domains)
	if !available || reason != "" {
		t.Errorf("expected alpha-se to be available, got available=%v, reason=%q", available, reason)
	}

	// Register the subdomain
	_, _, err := reg.Register("test-user", "alpha-se", []PortMapping{{LocalPort: 8080}}, domains, 0, "127.0.0.1", "", nil)
	if err != nil {
		t.Fatalf("registration failed: %v", err)
	}

	// Verify it is now taken
	available, reason = reg.CheckSubdomain("alpha-se", domains)
	if available || !strings.Contains(reason, "already taken") {
		t.Errorf("expected registered subdomain to be taken, got available=%v, reason=%q", available, reason)
	}
}

func TestRegistryGenerateSuggestions(t *testing.T) {
	chiselServer, _err := chserver.NewServer(&chserver.Config{Reverse: true})
	_ = _err //nolint:errcheck
	reg := NewRegistry(chiselServer)
	domains := []string{"liferay.com"}

	// Check suggestions for valid prefix that is taken
	_, _, _ = reg.Register("test-user", "alpha-se", []PortMapping{{LocalPort: 8080}}, domains, 0, "127.0.0.1", "", nil) //nolint:errcheck

	suggestions := reg.GenerateSuggestions("alpha-se", domains)
	if len(suggestions) != 3 {
		t.Errorf("expected 3 suggestions, got %d: %v", len(suggestions), suggestions)
	}

	// Ensure suggestions do not contain the registered one
	for _, sugg := range suggestions {
		if sugg == "alpha-se" {
			t.Errorf("suggestion list should not contain taken subdomain: %s", sugg)
		}
		// Validate that the suggestion is actually reported as available
		available, _ := reg.CheckSubdomain(sugg, domains)
		if !available {
			t.Errorf("suggested subdomain %s should be available", sugg)
		}
	}
}
