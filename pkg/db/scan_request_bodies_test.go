package db

import (
	"testing"
	"time"
)

// TestReservation_ScanRequestBodiesRoundTrips covers #2691's column through every query that
// reads a reservation: it defaults to false, survives an update to true and back, and comes back
// from the single-row, by-name and list queries alike. A query left reading the old column list
// would scan it as false and silently switch the opt-in off.
func TestReservation_ScanRequestBodiesRoundTrips(t *testing.T) {
	database := setupTestDB(t)
	if err := database.CreateUser(&User{ID: "u-scan", Email: "scan@liferay.com", Role: "user", Status: "approved"}); err != nil {
		t.Fatal(err)
	}
	exp := time.Now().Add(24 * time.Hour)
	res := &SubdomainReservation{UserID: "u-scan", Subdomain: "scan", Domain: "lfr-demo.se", ExpiresAt: &exp, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err := database.CreateSubdomainReservation(res); err != nil {
		t.Fatal(err)
	}

	read := func(want bool, when string) {
		t.Helper()
		byName, err := database.GetSubdomainReservationByName("scan", "lfr-demo.se")
		if err != nil || byName == nil {
			t.Fatalf("%s: by name: %v", when, err)
		}
		if byName.ScanRequestBodies != want {
			t.Errorf("%s: by name = %v, want %v", when, byName.ScanRequestBodies, want)
		}
		byID, err := database.GetSubdomainReservation(byName.ID)
		if err != nil || byID == nil || byID.ScanRequestBodies != want {
			t.Errorf("%s: by id = %+v (err %v), want %v", when, byID, err, want)
		}
		list, err := database.ListSubdomainReservationsByUserID("u-scan")
		if err != nil || len(list) != 1 || list[0].ScanRequestBodies != want {
			t.Errorf("%s: by user = %+v (err %v), want one row with %v", when, list, err, want)
		}
		all, err := database.ListAllSubdomainReservations()
		if err != nil || len(all) != 1 || all[0].ScanRequestBodies != want {
			t.Errorf("%s: all = %+v (err %v), want one row with %v", when, all, err, want)
		}
	}

	read(false, "new reservation")

	row, err := database.GetSubdomainReservationByName("scan", "lfr-demo.se")
	if err != nil {
		t.Fatal(err)
	}
	row.ScanRequestBodies = true
	if err := database.UpdateSubdomainReservation(row); err != nil {
		t.Fatal(err)
	}
	read(true, "after opting in")

	row.ScanRequestBodies = false
	if err := database.UpdateSubdomainReservation(row); err != nil {
		t.Fatal(err)
	}
	read(false, "after opting out")
}
