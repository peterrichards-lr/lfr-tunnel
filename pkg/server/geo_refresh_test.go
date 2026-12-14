package server

import (
	"fmt"
	"os"
	"testing"

	"lfr-tunnel/pkg/geo"
	"lfr-tunnel/pkg/geo/geotest"
)

// #2679: the monthly refresh renames a new database over the live file and signals. The same path
// with different bytes must be picked up on SIGHUP, without a restart and without discarding the
// period's in-memory user sets.

// replaceAt renames a freshly written database carrying record over path, as the refresh script
// does: write elsewhere, then an atomic rename, never an in-place overwrite.
func replaceAt(t *testing.T, path string, record map[string]any) {
	t.Helper()
	fresh := geotest.WriteMMDB(t, record)
	if err := os.Rename(fresh, path); err != nil {
		t.Fatalf("renaming the refreshed database into place: %v", err)
	}
}

func servingDigest(srv *Server) string {
	srv.geoMu.RLock()
	defer srv.geoMu.RUnlock()
	return srv.geoDiagnosis.SHA256
}

func bucketCount(t *testing.T, srv *Server, bucket string) int {
	t.Helper()
	srv.withGeoAggregator(func(a *geo.Aggregator) {
		if err := a.Flush(); err != nil {
			t.Fatalf("flushing the aggregator in force: %v", err)
		}
	})
	for _, b := range locationsFor(t, srv).Buckets {
		if b.Bucket == bucket {
			return b.Count
		}
	}
	return 0
}

func observeUsers(srv *Server, from, to int) {
	for i := from; i < to; i++ {
		srv.observeGeoLocation(fmt.Sprintf("refresh-user-%d@example.com", i), "8.8.8.8")
	}
}

// The new file is what answers afterwards. Without the refresh, SIGHUP on an unchanged path was a
// no-op and the old file went on answering until a restart.
func TestReloadServesARefreshedFileAtTheSamePath(t *testing.T) {
	running := geoSource{Path: geotest.WriteMMDB(t, map[string]any{"country": map[string]any{"iso_code": "SE"}}),
		Provider: string(geo.ProviderDBIP)}
	srv := syntheticServer(t, running)
	before := servingDigest(srv)
	if before == "" {
		t.Fatal("PREMISE: no digest recorded for the database opened at startup")
	}

	replaceAt(t, running.Path, map[string]any{"country": map[string]any{"iso_code": "NO"}})
	if err := srv.ReloadGeoDatabase(writeConfig(t, geoConfigYAML(running))); err != nil {
		t.Fatalf("reloading after a refresh: %v", err)
	}

	want, err := geo.FileSHA256(running.Path)
	if err != nil {
		t.Fatal(err)
	}
	if got := servingDigest(srv); got != want || got == before {
		t.Errorf("serving digest %s after the refresh; want the new file's %s (was %s)", got, want, before)
	}
	observeUsers(srv, 0, geo.DefaultThreshold)
	if n := bucketCount(t, srv, "NO"); n != geo.DefaultThreshold {
		t.Errorf("NO bucket = %d after the refresh; the refreshed file maps 8.8.8.8 to NO, so want %d",
			n, geo.DefaultThreshold)
	}
}

// The period survives: users seen before the refresh still count towards the threshold after it.
// A rebuild -- what a path change does -- starts a fresh aggregator, so three users before and two
// after would each stay below the threshold of five and nothing would ever be recorded.
func TestReloadOfARefreshedFileKeepsThePeriod(t *testing.T) {
	running := geoSource{Path: geotest.WriteMMDB(t, map[string]any{"country": map[string]any{"iso_code": "SE"}}),
		Provider: string(geo.ProviderDBIP)}
	srv := syntheticServer(t, running)
	serving := openAggregator(t, srv)

	observeUsers(srv, 0, 3)
	// Different bytes, same answer, so only the period's bookkeeping decides the outcome.
	replaceAt(t, running.Path, map[string]any{
		"country":   map[string]any{"iso_code": "SE"},
		"continent": map[string]any{"code": "EU"},
	})
	if err := srv.ReloadGeoDatabase(writeConfig(t, geoConfigYAML(running))); err != nil {
		t.Fatalf("reloading after a refresh: %v", err)
	}
	if openAggregator(t, srv) != serving {
		t.Error("the refresh rebuilt the aggregator, discarding this period's in-memory user sets")
	}
	observeUsers(srv, 3, geo.DefaultThreshold)
	if n := bucketCount(t, srv, "SE"); n != geo.DefaultThreshold {
		t.Errorf("SE bucket = %d; users seen on either side of the refresh must count together (want %d)",
			n, geo.DefaultThreshold)
	}
}

// Identical bytes under a new inode -- a re-download of the same release -- is not a change.
func TestReloadOfIdenticalBytesIsANoOp(t *testing.T) {
	running := geoSource{Path: geotest.WriteMMDB(t, map[string]any{"country": map[string]any{"iso_code": "SE"}}),
		Provider: string(geo.ProviderDBIP)}
	srv := syntheticServer(t, running)
	serving, before := openAggregator(t, srv), servingDigest(srv)

	// A byte-for-byte copy under a new inode. Not a second WriteMMDB of the same record: the
	// fixture encoder ranges over Go maps, so two writes of one record need not be identical bytes.
	data, err := os.ReadFile(running.Path)
	if err != nil {
		t.Fatal(err)
	}
	copyPath := running.Path + ".new"
	if err := os.WriteFile(copyPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(copyPath, running.Path); err != nil {
		t.Fatal(err)
	}
	if err := srv.ReloadGeoDatabase(writeConfig(t, geoConfigYAML(running))); err != nil {
		t.Fatalf("reloading identical bytes: %v", err)
	}
	if openAggregator(t, srv) != serving || servingDigest(srv) != before {
		t.Error("identical bytes were treated as a change")
	}
}

// A refreshed file that does not open leaves the previous one serving, and says so with an error
// the refresh script can act on (it restores its backup).
func TestReloadOfABrokenRefreshKeepsThePreviousFileServing(t *testing.T) {
	running := geoSource{Path: geotest.WriteMMDB(t, map[string]any{"country": map[string]any{"iso_code": "SE"}}),
		Provider: string(geo.ProviderDBIP)}
	srv := syntheticServer(t, running)
	before := servingDigest(srv)

	broken := running.Path + ".new"
	if err := os.WriteFile(broken, []byte("not an mmdb at all"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(broken, running.Path); err != nil {
		t.Fatal(err)
	}
	if err := srv.ReloadGeoDatabase(writeConfig(t, geoConfigYAML(running))); err == nil {
		t.Error("a refresh that did not open was reported as success")
	}
	if got := servingDigest(srv); got != before {
		t.Errorf("serving digest moved to %s after a refresh that did not open", got)
	}
	observeUsers(srv, 0, geo.DefaultThreshold)
	if n := bucketCount(t, srv, "SE"); n != geo.DefaultThreshold {
		t.Errorf("SE bucket = %d; the previous file should still be answering (want %d)", n, geo.DefaultThreshold)
	}
}
