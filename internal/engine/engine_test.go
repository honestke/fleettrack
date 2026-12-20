package engine

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/honestke/fleettrack/internal/fleet"
	"github.com/honestke/fleettrack/internal/geo"
	"github.com/honestke/fleettrack/internal/hub"
	"github.com/honestke/fleettrack/internal/memstore"
)

type fixture struct {
	t      *testing.T
	store  *memstore.Store
	hub    *hub.Hub
	eng    *Engine
	now    time.Time
	device fleet.Device
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{t: t, store: memstore.New(), hub: hub.New(), now: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}
	ctx := context.Background()
	must(t, f.store.CreateOrg(ctx, fleet.Org{ID: "org-1", Name: "Kiambu Sacco"}))
	must(t, f.store.CreateVehicle(ctx, fleet.Vehicle{ID: "veh-1", OrgID: "org-1", Plate: "KDA 123A", Kind: "matatu", SpeedLimitKmh: 80}))
	f.device = fleet.Device{ID: "dev-1", OrgID: "org-1", VehicleID: "veh-1"}
	must(t, f.store.CreateDevice(ctx, f.device))
	f.eng = New(f.store, f.hub, DefaultConfig(), func() time.Time { return f.now }, slog.New(slog.NewTextHandler(io.Discard, nil)))
	return f
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// at returns a report at the fixture clock plus offset.
func (f *fixture) at(offset time.Duration, lat, lon, speed float64) Report {
	return Report{Lat: lat, Lon: lon, At: f.now.Add(offset).UnixMilli(), SpeedKmh: speed, Ignition: true}
}

func (f *fixture) ingest(points ...Report) Result {
	f.t.Helper()
	res, err := f.eng.Ingest(context.Background(), f.device, Batch{Points: points})
	must(f.t, err)
	return res
}

func (f *fixture) alerts(kind fleet.AlertKind) []fleet.Alert {
	all, _ := f.store.ListAlerts(context.Background(), "org-1", false, 100)
	var out []fleet.Alert
	for _, a := range all {
		if a.Kind == kind {
			out = append(out, a)
		}
	}
	return out
}

// Thika Road, heading north out of the city.
const lat0, lon0 = -1.2600, 36.8400

func TestAcceptsAndTracksPositions(t *testing.T) {
	f := newFixture(t)
	res := f.ingest(f.at(-20*time.Second, lat0, lon0, 40), f.at(-10*time.Second, lat0+0.0010, lon0+0.0005, 45))
	if res.Accepted != 2 || res.Rejected != 0 {
		t.Fatalf("result = %+v", res)
	}
	st, err := f.store.GetState(context.Background(), "org-1", "veh-1")
	must(t, err)
	if st.Last == nil || st.Last.Lat != lat0+0.0010 {
		t.Fatalf("state should hold the newest fix, got %+v", st.Last)
	}
}

func TestSortsBatchesByTime(t *testing.T) {
	f := newFixture(t)
	f.ingest(f.at(-10*time.Second, lat0+0.001, lon0, 40), f.at(-20*time.Second, lat0, lon0, 40))
	st, _ := f.store.GetState(context.Background(), "org-1", "veh-1")
	if st.Last.Lat != lat0+0.001 {
		t.Fatal("the latest fix by time, not by arrival order, should win")
	}
}

func TestRejectsInvalidFixes(t *testing.T) {
	f := newFixture(t)
	res := f.ingest(
		f.at(-time.Minute, 0, 0, 10),           // null island
		f.at(-time.Minute, lat0, lon0, 400),    // speed
		f.at(10*time.Minute, lat0, lon0, 10),   // future
		f.at(-30*24*time.Hour, lat0, lon0, 10), // too old
		f.at(-time.Minute, 95, lon0, 10),       // latitude
	)
	if res.Accepted != 0 || res.Rejected != 5 {
		t.Fatalf("result = %+v", res)
	}
}

func TestRejectsEmptyAndHugeBatches(t *testing.T) {
	f := newFixture(t)
	if _, err := f.eng.Ingest(context.Background(), f.device, Batch{}); err != ErrBatch {
		t.Fatalf("empty batch: %v", err)
	}
	big := make([]Report, MaxBatch+1)
	if _, err := f.eng.Ingest(context.Background(), f.device, Batch{Points: big}); err != ErrBatch {
		t.Fatalf("huge batch: %v", err)
	}
}

func TestDetectsSpoofedJump(t *testing.T) {
	f := newFixture(t)
	f.ingest(f.at(-20*time.Second, lat0, lon0, 40))
	// 50 km in 10 seconds.
	res := f.ingest(f.at(-10*time.Second, lat0+0.45, lon0, 40))
	if res.Rejected != 1 {
		t.Fatalf("jump should be rejected: %+v", res)
	}
	if n := len(f.alerts(fleet.AlertTamper)); n != 1 {
		t.Fatalf("want 1 tamper alert, got %d", n)
	}
	st, _ := f.store.GetState(context.Background(), "org-1", "veh-1")
	if st.Last.Lat != lat0 {
		t.Fatal("a spoofed fix must not move the vehicle")
	}
}

func TestOverspeedIsDebouncedAndCooledDown(t *testing.T) {
	f := newFixture(t)
	step := func(i int, speed float64) Report {
		return f.at(time.Duration(i-60)*time.Second, lat0+float64(i)*0.0002, lon0, speed)
	}
	f.ingest(step(0, 95)) // one reading over: no alert
	if n := len(f.alerts(fleet.AlertOverspeed)); n != 0 {
		t.Fatalf("a single reading should not alert, got %d", n)
	}
	f.ingest(step(1, 96), step(2, 97), step(3, 98)) // sustained: exactly one alert
	if n := len(f.alerts(fleet.AlertOverspeed)); n != 1 {
		t.Fatalf("want 1 alert, got %d", n)
	}
	f.ingest(step(4, 60), step(5, 95), step(6, 95)) // again within cooldown: still one
	if n := len(f.alerts(fleet.AlertOverspeed)); n != 1 {
		t.Fatalf("cooldown should suppress, got %d", n)
	}
}

func TestGeofenceEnterAndExit(t *testing.T) {
	f := newFixture(t)
	depot := fleet.Geofence{ID: "fence-1", OrgID: "org-1", Name: "Githurai depot", AlertOnEnter: true, AlertOnExit: true,
		Polygon: geo.Polygon{
			{Lat: lat0 + 0.010, Lon: lon0 - 0.005}, {Lat: lat0 + 0.010, Lon: lon0 + 0.005},
			{Lat: lat0 + 0.020, Lon: lon0 + 0.005}, {Lat: lat0 + 0.020, Lon: lon0 - 0.005},
		}}
	must(t, f.store.CreateGeofence(context.Background(), depot))

	f.ingest(f.at(-6*time.Minute, lat0, lon0, 30))       // outside: baseline, no alert
	f.ingest(f.at(-4*time.Minute, lat0+0.015, lon0, 30)) // inside
	f.ingest(f.at(-2*time.Minute, lat0+0.016, lon0, 10)) // still inside
	f.ingest(f.at(-1*time.Second, lat0+0.025, lon0, 30)) // outside

	enter, exit := f.alerts(fleet.AlertGeofenceEnter), f.alerts(fleet.AlertGeofenceExit)
	if len(enter) != 1 || len(exit) != 1 {
		t.Fatalf("want 1 enter and 1 exit, got %d and %d", len(enter), len(exit))
	}
	if enter[0].Message != "KDA 123A entered Githurai depot" {
		t.Fatalf("message = %q", enter[0].Message)
	}
}

func TestOutOfOrderFixesAreKeptButDoNotMoveTheVehicle(t *testing.T) {
	f := newFixture(t)
	f.ingest(f.at(-10*time.Second, lat0+0.001, lon0, 40))
	res := f.ingest(f.at(-30*time.Second, lat0, lon0, 40), f.at(-10*time.Second, lat0+0.001, lon0, 40))
	if res.Accepted != 1 || res.Rejected != 1 {
		t.Fatalf("want late fix kept and duplicate rejected: %+v", res)
	}
	track, _ := f.store.Track(context.Background(), "org-1", "veh-1", f.now.Add(-time.Hour), f.now, 100)
	if len(track) != 2 {
		t.Fatalf("track should hold both fixes, got %d", len(track))
	}
	st, _ := f.store.GetState(context.Background(), "org-1", "veh-1")
	if st.Last.Lat != lat0+0.001 {
		t.Fatal("late fix moved the vehicle backwards")
	}
}

func TestOfflineAlertFiresOnceAndClearsOnReport(t *testing.T) {
	f := newFixture(t)
	f.ingest(f.at(-time.Second, lat0, lon0, 30))
	f.now = f.now.Add(11 * time.Minute)
	n, err := f.eng.CheckOffline(context.Background())
	must(t, err)
	if n != 1 {
		t.Fatalf("want 1 vehicle offline, got %d", n)
	}
	n, _ = f.eng.CheckOffline(context.Background())
	if n != 0 {
		t.Fatal("offline alert should fire once")
	}
	f.ingest(f.at(-time.Second, lat0+0.001, lon0, 30))
	st, _ := f.store.GetState(context.Background(), "org-1", "veh-1")
	if st.Offline {
		t.Fatal("a new report should bring the vehicle back online")
	}
}

func TestPublishesLiveEventsToTheOrgOnly(t *testing.T) {
	f := newFixture(t)
	mine, stop1 := f.hub.Subscribe("org-1")
	defer stop1()
	other, stop2 := f.hub.Subscribe("org-2")
	defer stop2()

	f.ingest(f.at(-time.Second, lat0, lon0, 30))
	select {
	case e := <-mine:
		if e.Type != "position" {
			t.Fatalf("event type %q", e.Type)
		}
	case <-time.After(time.Second):
		t.Fatal("no live event")
	}
	select {
	case e := <-other:
		t.Fatalf("another org received %+v", e)
	default:
	}
}
