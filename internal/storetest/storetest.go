// Package storetest is a conformance suite every fleet.Store must pass. It
// runs against the in-memory store always and against PostgreSQL in CI.
package storetest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/honestke/fleettrack/internal/fleet"
	"github.com/honestke/fleettrack/internal/geo"
)

func id() string { return uuid.Must(uuid.NewV7()).String() }

// Run exercises store. Each run creates fresh organisations, so a shared
// database is fine.
func Run(t *testing.T, store fleet.Store) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)

	orgA, orgB := fleet.Org{ID: id(), Name: "Org A", CreatedAt: now}, fleet.Org{ID: id(), Name: "Org B", CreatedAt: now}
	must(t, store.CreateOrg(ctx, orgA))
	must(t, store.CreateOrg(ctx, orgB))

	t.Run("tokens", func(t *testing.T) {
		tok := fleet.APIToken{ID: id(), OrgID: orgA.ID, Name: "t", Scope: fleet.ScopeRead, Hash: "hash-" + id(), CreatedAt: now}
		must(t, store.CreateToken(ctx, tok))
		got, err := store.TokenByHash(ctx, tok.Hash)
		must(t, err)
		if got.ID != tok.ID || got.Scope != fleet.ScopeRead || got.RevokedAt != nil {
			t.Fatalf("got %+v", got)
		}
		if _, err := store.TokenByHash(ctx, "nope"); !errors.Is(err, fleet.ErrNotFound) {
			t.Fatalf("unknown hash: %v", err)
		}
		if err := store.RevokeToken(ctx, orgB.ID, tok.ID, now); !errors.Is(err, fleet.ErrNotFound) {
			t.Fatalf("another org revoked the token: %v", err)
		}
		must(t, store.RevokeToken(ctx, orgA.ID, tok.ID, now))
		got, _ = store.TokenByHash(ctx, tok.Hash)
		if got.RevokedAt == nil {
			t.Fatal("token not revoked")
		}
		list, err := store.ListTokens(ctx, orgB.ID)
		must(t, err)
		if len(list) != 0 {
			t.Fatal("org B lists org A's tokens")
		}
	})

	veh := fleet.Vehicle{ID: id(), OrgID: orgA.ID, Plate: "KAA 001A", Kind: "matatu", SpeedLimitKmh: 80, CreatedAt: now}
	must(t, store.CreateVehicle(ctx, veh))

	t.Run("vehicles", func(t *testing.T) {
		dup := veh
		dup.ID, dup.Plate = id(), "kaa 001a"
		if err := store.CreateVehicle(ctx, dup); !errors.Is(err, fleet.ErrConflict) {
			t.Fatalf("duplicate plate: %v", err)
		}
		other := veh
		other.ID, other.OrgID = id(), orgB.ID
		must(t, store.CreateVehicle(ctx, other)) // the same plate in another org is fine
		if _, err := store.GetVehicle(ctx, orgB.ID, veh.ID); !errors.Is(err, fleet.ErrNotFound) {
			t.Fatalf("cross-org read: %v", err)
		}
		if _, err := store.GetVehicle(ctx, orgA.ID, "not-a-uuid"); !errors.Is(err, fleet.ErrNotFound) {
			t.Fatalf("malformed id: %v", err)
		}
		list, err := store.ListVehicles(ctx, orgA.ID)
		must(t, err)
		if len(list) != 1 || list[0].Plate != veh.Plate {
			t.Fatalf("list = %+v", list)
		}
	})

	dev := fleet.Device{ID: "dev_" + id(), OrgID: orgA.ID, VehicleID: veh.ID, SealedSecret: "k1.sealed", CreatedAt: now}
	must(t, store.CreateDevice(ctx, dev))

	t.Run("devices and nonces", func(t *testing.T) {
		got, err := store.GetDevice(ctx, dev.ID)
		must(t, err)
		if got.SealedSecret != dev.SealedSecret || got.VehicleID != veh.ID {
			t.Fatalf("got %+v", got)
		}
		fresh, err := store.RememberNonce(ctx, dev.ID, "n-1", now.Add(time.Minute))
		must(t, err)
		again, err := store.RememberNonce(ctx, dev.ID, "n-1", now.Add(time.Minute))
		must(t, err)
		if !fresh || again {
			t.Fatalf("nonce: fresh=%v again=%v", fresh, again)
		}
		if err := store.RevokeDevice(ctx, orgB.ID, dev.ID, now); !errors.Is(err, fleet.ErrNotFound) {
			t.Fatalf("cross-org revoke: %v", err)
		}
	})

	t.Run("positions and state", func(t *testing.T) {
		var ps []fleet.Position
		for i := range 5 {
			ps = append(ps, fleet.Position{OrgID: orgA.ID, VehicleID: veh.ID, DeviceID: dev.ID,
				Point: geo.Point{Lat: -1.28 + float64(i)*0.001, Lon: 36.82}, At: now.Add(time.Duration(i-10) * time.Second),
				SpeedKmh: 40, Heading: 90, Ignition: true, ReceivedAt: now})
		}
		must(t, store.SavePositions(ctx, ps))
		track, err := store.Track(ctx, orgA.ID, veh.ID, now.Add(-time.Hour), now, 3)
		must(t, err)
		if len(track) != 3 || !track[0].At.Equal(ps[0].At) || track[0].Lat != ps[0].Lat {
			t.Fatalf("track = %+v", track)
		}
		if track, _ := store.Track(ctx, orgB.ID, veh.ID, now.Add(-time.Hour), now, 10); len(track) != 0 {
			t.Fatal("org B reads org A's track")
		}

		last := ps[4]
		st := fleet.VehicleState{VehicleID: veh.ID, OrgID: orgA.ID, Last: &last,
			InsideFences: map[string]bool{"f1": true}, OverspeedStreak: 2, LastAlertAt: map[string]time.Time{"overspeed": now}}
		must(t, store.SaveState(ctx, st))
		got, err := store.GetState(ctx, orgA.ID, veh.ID)
		must(t, err)
		if got.Last == nil || got.Last.Lat != last.Lat || !got.InsideFences["f1"] || got.OverspeedStreak != 2 || !got.LastAlertAt["overspeed"].Equal(now) {
			t.Fatalf("state = %+v", got)
		}
		if _, err := store.GetState(ctx, orgB.ID, veh.ID); !errors.Is(err, fleet.ErrNotFound) {
			t.Fatalf("cross-org state: %v", err)
		}

		near, err := store.Near(ctx, orgA.ID, geo.Point{Lat: last.Lat + 0.002, Lon: last.Lon}, 500)
		must(t, err)
		if len(near) != 1 {
			t.Fatalf("near (500 m) = %d", len(near))
		}
		far, err := store.Near(ctx, orgA.ID, geo.Point{Lat: last.Lat + 0.1, Lon: last.Lon}, 500)
		must(t, err)
		if len(far) != 0 {
			t.Fatalf("near (11 km away) = %d", len(far))
		}

		silent, err := store.SilentSince(ctx, now.Add(time.Second))
		must(t, err)
		if !containsVehicle(silent, veh.ID) {
			t.Fatal("vehicle should count as silent")
		}
		got.Offline = true
		must(t, store.SaveState(ctx, got))
		silent, _ = store.SilentSince(ctx, now.Add(time.Second))
		if containsVehicle(silent, veh.ID) {
			t.Fatal("offline vehicle listed again")
		}
	})

	t.Run("geofences", func(t *testing.T) {
		g := fleet.Geofence{ID: id(), OrgID: orgA.ID, Name: "Depot", AlertOnEnter: true, CreatedAt: now,
			Polygon: geo.Polygon{{Lat: -1.27, Lon: 36.83}, {Lat: -1.27, Lon: 36.84}, {Lat: -1.26, Lon: 36.84}}}
		must(t, store.CreateGeofence(ctx, g))
		list, err := store.ListGeofences(ctx, orgA.ID)
		must(t, err)
		if len(list) != 1 || len(list[0].Polygon) != 3 || !list[0].AlertOnEnter {
			t.Fatalf("list = %+v", list)
		}
		if err := store.DeleteGeofence(ctx, orgB.ID, g.ID); !errors.Is(err, fleet.ErrNotFound) {
			t.Fatalf("cross-org delete: %v", err)
		}
		must(t, store.DeleteGeofence(ctx, orgA.ID, g.ID))
	})

	t.Run("alerts", func(t *testing.T) {
		a := fleet.Alert{ID: id(), OrgID: orgA.ID, VehicleID: veh.ID, Kind: fleet.AlertOverspeed, Message: "fast",
			Details: map[string]any{"speedKmh": 101.0}, At: now}
		must(t, store.CreateAlert(ctx, a))
		open, err := store.ListAlerts(ctx, orgA.ID, true, 10)
		must(t, err)
		if len(open) != 1 || open[0].Details["speedKmh"] != 101.0 {
			t.Fatalf("open = %+v", open)
		}
		if err := store.AckAlert(ctx, orgB.ID, a.ID, now); !errors.Is(err, fleet.ErrNotFound) {
			t.Fatalf("cross-org ack: %v", err)
		}
		must(t, store.AckAlert(ctx, orgA.ID, a.ID, now))
		open, _ = store.ListAlerts(ctx, orgA.ID, true, 10)
		all, _ := store.ListAlerts(ctx, orgA.ID, false, 10)
		if len(open) != 0 || len(all) != 1 {
			t.Fatalf("open=%d all=%d", len(open), len(all))
		}
	})
}

func containsVehicle(sts []fleet.VehicleState, id string) bool {
	for _, s := range sts {
		if s.VehicleID == id {
			return true
		}
	}
	return false
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
