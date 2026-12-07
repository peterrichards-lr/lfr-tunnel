package client

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ClientState represents the static configuration and process metadata of a running tunnel.
type ClientState struct {
	PID           int      `json:"pid"`
	InspectorPort int      `json:"inspector_port"`
	InspectorURL  string   `json:"inspector_url"`
	Subdomain     string   `json:"subdomain"`
	PublicURLs    []string `json:"public_urls"`
	Ports         []int    `json:"ports"`
	StartTime     string   `json:"start_time"`
	Region        string   `json:"region,omitempty"`
	ServerURL     string   `json:"server_url,omitempty"`
}

// StatusOutput represents the combined output returned by the status-json flag.
type StatusOutput struct {
	Running         bool     `json:"running"`
	PID             int      `json:"pid,omitempty"`
	InspectorPort   int      `json:"inspector_port,omitempty"`
	InspectorURL    string   `json:"inspector_url,omitempty"`
	Subdomain       string   `json:"subdomain,omitempty"`
	PublicURLs      []string `json:"public_urls,omitempty"`
	Ports           []int    `json:"ports,omitempty"`
	StartTime       string   `json:"start_time,omitempty"`
	Region          string   `json:"region,omitempty"`
	ServerURL       string   `json:"server_url,omitempty"`
	ConnectionState string   `json:"connection_state,omitempty"`
	Status          string   `json:"status,omitempty"`
	BytesIn         int64    `json:"bytes_in,omitempty"`
	BytesOut        int64    `json:"bytes_out,omitempty"`
	RequestsTotal   int64    `json:"requests_total,omitempty"`
}

// GetStateFilePath returns the absolute path to a subdomain-specific state file.
func GetStateFilePath(subdomain string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(home, ".lfr-tunnel")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	safeSub := strings.ReplaceAll(subdomain, "/", "-")
	safeSub = strings.ReplaceAll(safeSub, "\\", "-")
	return filepath.Join(dir, fmt.Sprintf("lfr-tunnel-%s.state", safeSub)), nil
}

// WriteState serializes and saves the ClientState into the subdomain-specific file.
func WriteState(subdomain string, state *ClientState) error {
	path, err := GetStateFilePath(subdomain)
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0600)
}

// FindStateByPID returns the state file written by the tunnel process pid, or nil if that process
// has not written one. A tunnel writes its state only after the gateway accepted its registration,
// so a match means "registered". Matched by PID rather than by file name because the name is keyed
// on the subdomain the GATEWAY assigned, which can differ from the one requested (#2573).
func FindStateByPID(pid int) *ClientState {
	if pid <= 0 {
		return nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	dir := filepath.Join(home, ".lfr-tunnel")
	files, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	for _, f := range files {
		if f.IsDir() || !strings.HasPrefix(f.Name(), "lfr-tunnel-") || !strings.HasSuffix(f.Name(), ".state") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, f.Name()))
		if err != nil {
			continue
		}
		var cs ClientState
		if json.Unmarshal(data, &cs) != nil || cs.PID != pid {
			continue
		}
		return &cs
	}
	return nil
}

// DeleteState deletes the subdomain-specific state file.
func DeleteState(subdomain string) {
	path, err := GetStateFilePath(subdomain)
	if err == nil {
		_ = os.Remove(path) //nolint:errcheck
	}
}

// QueryStatusJSON queries the state file and the active Inspector HTTP API to return the live JSON status.
func QueryStatusJSON(statePath string, isRunningFunc func(int) bool) ([]byte, error) {
	data, err := os.ReadFile(statePath)
	if err != nil {
		return json.Marshal(StatusOutput{Running: false})
	}

	var state ClientState
	if err := json.Unmarshal(data, &state); err != nil {
		return json.Marshal(StatusOutput{Running: false})
	}

	if isRunningFunc != nil && !isRunningFunc(state.PID) {
		_ = os.Remove(statePath) //nolint:errcheck
		return json.Marshal(StatusOutput{Running: false})
	}

	out := StatusOutput{
		Running:         true,
		PID:             state.PID,
		InspectorPort:   state.InspectorPort,
		InspectorURL:    state.InspectorURL,
		Subdomain:       state.Subdomain,
		PublicURLs:      state.PublicURLs,
		Ports:           state.Ports,
		StartTime:       state.StartTime,
		ConnectionState: "unknown",
		Status:          "starting",
	}

	// Fetch live details from Inspector API with short timeout
	client := &http.Client{Timeout: 300 * time.Millisecond}
	resp, err := client.Get(fmt.Sprintf("%s/api/info", state.InspectorURL))
	if err == nil {
		defer resp.Body.Close() //nolint:errcheck
		if resp.StatusCode == http.StatusOK {
			var info struct {
				Status     string `json:"status"`
				Connection struct {
					State string `json:"state"`
				} `json:"connection"`
				Traffic struct {
					BytesIn       int64 `json:"bytes_in"`
					BytesOut      int64 `json:"bytes_out"`
					RequestsTotal int64 `json:"requests_total"`
				} `json:"traffic"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&info); err == nil {
				out.Status = info.Status
				out.ConnectionState = info.Connection.State
				out.BytesIn = info.Traffic.BytesIn
				out.BytesOut = info.Traffic.BytesOut
				out.RequestsTotal = info.Traffic.RequestsTotal
			}
		}
	}

	return json.MarshalIndent(out, "", "  ")
}

// IsPIDRunning checks if a process with the given PID is currently active.
//
// It must not start a process. The tray polls it every second, and since #2610 the tray has no
// console on Windows, so the `tasklist` this used to run there opened a new console window on
// every poll (#2644). pidRunning asks the OS directly instead.
func IsPIDRunning(pid int) bool {
	if pid <= 0 {
		return false
	}
	return pidRunning(pid)
}

// RunningTunnel returns the state of another lfr-tunnel process on this machine that is live and
// serving subdomain, or nil when there is none.
//
// A second copy for the same name re-registers it, which hands it the first copy's lease, and
// on Windows it cannot rotate the logs the first copy holds open, so it runs without them
// (#2650). -background refused this through its PID file, but a foreground run writes none.
//
// Live means the state file's process is running AND its Inspector answers. The PID alone is
// not enough: a state file left by a crashed run can name a PID the OS has since given to an
// unrelated program, and that must not stop anyone starting a tunnel.
func RunningTunnel(subdomain string) *ClientState {
	if subdomain == "" {
		return nil
	}
	path, err := GetStateFilePath(subdomain)
	if err != nil {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var cs ClientState
	if json.Unmarshal(data, &cs) != nil || cs.PID <= 0 || cs.PID == os.Getpid() {
		return nil
	}
	if !IsPIDRunning(cs.PID) || !inspectorAnswers(cs.InspectorURL) {
		return nil
	}
	return &cs
}

// inspectorAnswers reports whether an Inspector is serving at inspectorURL.
func inspectorAnswers(inspectorURL string) bool {
	if inspectorURL == "" {
		return false
	}
	c := &http.Client{Timeout: 500 * time.Millisecond}
	resp, err := c.Get(inspectorURL + "/api/info")
	if err != nil {
		return false
	}
	defer resp.Body.Close() //nolint:errcheck
	return resp.StatusCode == http.StatusOK
}
