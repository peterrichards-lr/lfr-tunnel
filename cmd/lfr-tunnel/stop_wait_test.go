package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"lfr-tunnel/pkg/config"
)

// A stopping tunnel deregisters first and cancels its session only once that returns, so -stop has
// to wait longer than the deregistration on every platform. On macOS and Linux it waited 2s against
// a 3s deregistration, and force-killed every tunnel whose gateway was slow to answer (#2714).
func TestStopWaitsCoverTheDeregistration(t *testing.T) {
	if unixStopWait <= deregisterTimeout {
		t.Errorf("-stop waits %s on macOS/Linux, no longer than the %s deregistration it has to outlast", unixStopWait, deregisterTimeout)
	}
	if windowsStopWait <= stopRequestPoll+deregisterTimeout {
		t.Errorf("-stop waits %s on Windows, no longer than one %s poll plus the %s deregistration", windowsStopWait, stopRequestPoll, deregisterTimeout)
	}
}

// Stopping the client while a failover registration is in flight must end that registration, not
// wait out registerTimeout (20s) against a gateway that accepted the connection and went quiet.
func TestFailoverAbandonsAnInFlightRegistrationWhenStopped(t *testing.T) {
	resetCooldowns(t)
	shortenBackoff(t)

	arrived := make(chan struct{}, 1)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/healthz" {
			w.WriteHeader(http.StatusOK)
			return
		}
		select {
		case arrived <- struct{}{}:
		default:
		}
		// A gateway that never answers the registration. Released by the test, not by
		// r.Context(): net/http only notices the client hanging up once the body has been read.
		<-release
	}))
	// Cleanups run last-registered first: release the handler, then Close, which waits for it.
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	stubRegions(t, map[string]string{"a": srv.URL})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := make(chan bool, 1)
	go func() {
		cfg := &config.ClientConfig{ServerURL: srv.URL, AuthToken: "t"}
		_, ok, _ := reregisterAcrossRegions(ctx, cfg, nil, "sub", nil)
		out <- ok
	}()

	select {
	case <-arrived:
	case <-time.After(10 * time.Second):
		t.Fatal("the registration never reached the gateway")
	}
	cancel()

	select {
	case ok := <-out:
		if ok {
			t.Error("a stopped failover must not report success")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("failover sat out the in-flight registration after the client was stopped")
	}
}
