// Package engine turns raw device reports into positions, vehicle state and
// alerts. Both the HTTP and the MQTT ingest paths feed it.
package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/honestke/fleettrack/internal/fleet"
	"github.com/honestke/fleettrack/internal/geo"
	"github.com/honestke/fleettrack/internal/hub"
)

// Report is one GPS fix as a device sends it.
type Report struct {
	Lat      float64 `json:"lat"`
	Lon      float64 `json:"lon"`
	At       int64   `json:"at"` // unix milliseconds
	SpeedKmh float64 `json:"speedKmh"`
	Heading  float64 `json:"heading"`
	Ignition bool    `json:"ignition"`
}

// Batch is the body of an ingest request or MQTT message.
type Batch struct {
	Points []Report `json:"points"`
}

const MaxBatch = 500

type Config struct {
	// Faster than this between two fixes is physically implausible for a road
	// vehicle, so the fix is treated as spoofed or a GPS glitch.
	MaxPlausibleKmh float64
	// Consecutive fixes above the limit before an overspeed alert, so one noisy
	// reading does not raise an alert.
	OverspeedStreak int
	// The same alert for the same vehicle is not raised again within this time.
	AlertCooldown time.Duration
	// A vehicle not heard from for this long is reported offline.
	OfflineAfter time.Duration
	// Fixes older than this are refused.
	MaxAge time.Duration
}

func DefaultConfig() Config {
	return Config{
		MaxPlausibleKmh: 250,
		OverspeedStreak: 2,
		AlertCooldown:   5 * time.Minute,
		OfflineAfter:    10 * time.Minute,
		MaxAge:          7 * 24 * time.Hour,
	}
}

// Publisher delivers live events. *hub.Hub publishes within this process;
// pgstore.Notifier publishes to every replica.
type Publisher interface {
	Publish(orgID string, e hub.Event)
}

type Engine struct {
	store fleet.Store
	hub   Publisher
	cfg   Config
	now   func() time.Time
	log   *slog.Logger
	locks sync.Map // vehicle id → *sync.Mutex
}

func New(store fleet.Store, h Publisher, cfg Config, now func() time.Time, log *slog.Logger) *Engine {
	if now == nil {
		now = time.Now
	}
	return &Engine{store: store, hub: h, cfg: cfg, now: now, log: log}
}

// Result says how many fixes were kept and why others were not.
type Result struct {
	Accepted int      `json:"accepted"`
	Rejected int      `json:"rejected"`
	Reasons  []string `json:"reasons,omitempty"`
}

var ErrBatch = errors.New("a batch must hold between 1 and 500 points")

// Ingest validates and applies a batch from an authenticated device.
func (e *Engine) Ingest(ctx context.Context, dev fleet.Device, b Batch) (Result, error) {
	if len(b.Points) == 0 || len(b.Points) > MaxBatch {
		return Result{}, ErrBatch
	}
	vehicle, err := e.store.GetVehicle(ctx, dev.OrgID, dev.VehicleID)
	if err != nil {
		return Result{}, fmt.Errorf("device %s: vehicle: %w", dev.ID, err)
	}

	mu := e.lock(vehicle.ID)
	mu.Lock()
	defer mu.Unlock()

	now := e.now()
	var res Result
	reject := func(reason string) {
		res.Rejected++
		if len(res.Reasons) < 10 {
			res.Reasons = append(res.Reasons, reason)
		}
	}

	reports := append([]Report(nil), b.Points...)
	sort.SliceStable(reports, func(i, j int) bool { return reports[i].At < reports[j].At })

	state, err := e.store.GetState(ctx, vehicle.OrgID, vehicle.ID)
	if errors.Is(err, fleet.ErrNotFound) {
		state = fleet.VehicleState{VehicleID: vehicle.ID, OrgID: vehicle.OrgID}
	} else if err != nil {
		return Result{}, err
	}
	if state.InsideFences == nil {
		state.InsideFences = map[string]bool{}
	}
	if state.LastAlertAt == nil {
		state.LastAlertAt = map[string]time.Time{}
	}
	fences, err := e.store.ListGeofences(ctx, vehicle.OrgID)
	if err != nil {
		return Result{}, err
	}

	var positions []fleet.Position
	var alerts []fleet.Alert
	var live []fleet.Position

	for _, r := range reports {
		p := fleet.Position{
			OrgID: vehicle.OrgID, VehicleID: vehicle.ID, DeviceID: dev.ID,
			Point: geo.Point{Lat: r.Lat, Lon: r.Lon}, At: time.UnixMilli(r.At).UTC(),
			SpeedKmh: r.SpeedKmh, Heading: r.Heading, Ignition: r.Ignition, ReceivedAt: now,
		}
		if why := validate(p, now, e.cfg.MaxAge); why != "" {
			reject(why)
			continue
		}

		// Older than what we already have: keep it for the history, but it must
		// not move the vehicle backwards on the live map.
		if state.Last != nil && !p.At.After(state.Last.At) {
			if p.At.Equal(state.Last.At) {
				reject("duplicate timestamp")
				continue
			}
			positions = append(positions, p)
			res.Accepted++
			continue
		}

		if state.Last != nil {
			hours := p.At.Sub(state.Last.At).Hours()
			implied := geo.DistanceM(state.Last.Point, p.Point) / 1000 / hours
			if implied > e.cfg.MaxPlausibleKmh {
				reject(fmt.Sprintf("implausible jump (%.0f km/h)", implied))
				if a, ok := e.alert(&state, fleet.AlertTamper, p.At,
					fmt.Sprintf("%s reported a jump of %.1f km in %s: GPS spoofing or a faulty tracker",
						vehicle.Plate, geo.DistanceM(state.Last.Point, p.Point)/1000, p.At.Sub(state.Last.At).Round(time.Second)),
					map[string]any{"impliedKmh": math.Round(implied), "lat": p.Lat, "lon": p.Lon}); ok {
					alerts = append(alerts, a)
				}
				continue
			}
		}

		// Overspeed, debounced.
		if vehicle.SpeedLimitKmh > 0 && p.SpeedKmh > float64(vehicle.SpeedLimitKmh) {
			state.OverspeedStreak++
			if state.OverspeedStreak >= e.cfg.OverspeedStreak {
				if a, ok := e.alert(&state, fleet.AlertOverspeed, p.At,
					fmt.Sprintf("%s at %.0f km/h (limit %d)", vehicle.Plate, p.SpeedKmh, vehicle.SpeedLimitKmh),
					map[string]any{"speedKmh": p.SpeedKmh, "limitKmh": vehicle.SpeedLimitKmh, "lat": p.Lat, "lon": p.Lon}); ok {
					alerts = append(alerts, a)
				}
			}
		} else {
			state.OverspeedStreak = 0
		}

		// Geofence transitions.
		for _, f := range fences {
			inside := f.Polygon.Contains(p.Point)
			was, known := state.InsideFences[f.ID]
			state.InsideFences[f.ID] = inside
			if !known || was == inside {
				continue // first sighting sets the baseline; no event
			}
			kind, verb, want := fleet.AlertGeofenceExit, "left", f.AlertOnExit
			if inside {
				kind, verb, want = fleet.AlertGeofenceEnter, "entered", f.AlertOnEnter
			}
			if want {
				alerts = append(alerts, newAlert(vehicle.OrgID, vehicle.ID, kind, p.At,
					fmt.Sprintf("%s %s %s", vehicle.Plate, verb, f.Name), map[string]any{"geofenceId": f.ID}))
			}
		}
		for id := range state.InsideFences {
			if !hasFence(fences, id) {
				delete(state.InsideFences, id)
			}
		}

		last := p
		state.Last = &last
		state.Offline = false
		positions = append(positions, p)
		live = append(live, p)
		res.Accepted++
	}

	if len(positions) > 0 {
		if err := e.store.SavePositions(ctx, positions); err != nil {
			return Result{}, err
		}
	}
	for _, a := range alerts {
		if err := e.store.CreateAlert(ctx, a); err != nil {
			return Result{}, err
		}
	}
	if err := e.store.SaveState(ctx, state); err != nil {
		return Result{}, err
	}

	if e.hub != nil {
		for _, p := range live {
			e.hub.Publish(vehicle.OrgID, hub.Event{Type: "position", Data: p})
		}
		for _, a := range alerts {
			e.hub.Publish(vehicle.OrgID, hub.Event{Type: "alert", Data: a})
		}
	}
	return res, nil
}

// CheckOffline raises an offline alert for each vehicle that has gone quiet.
// Run it on a ticker.
func (e *Engine) CheckOffline(ctx context.Context) (int, error) {
	now := e.now()
	silent, err := e.store.SilentSince(ctx, now.Add(-e.cfg.OfflineAfter))
	if err != nil {
		return 0, err
	}
	n := 0
	for _, st := range silent {
		mu := e.lock(st.VehicleID)
		mu.Lock()
		// Re-read under the lock: a report may have arrived since.
		cur, err := e.store.GetState(ctx, st.OrgID, st.VehicleID)
		if err == nil && !cur.Offline && cur.Last != nil && cur.Last.ReceivedAt.Before(now.Add(-e.cfg.OfflineAfter)) {
			cur.Offline = true
			a := newAlert(cur.OrgID, cur.VehicleID, fleet.AlertOffline, now,
				fmt.Sprintf("No signal for %s", now.Sub(cur.Last.ReceivedAt).Round(time.Minute)),
				map[string]any{"lastSeen": cur.Last.ReceivedAt, "lat": cur.Last.Lat, "lon": cur.Last.Lon})
			if err = e.store.CreateAlert(ctx, a); err == nil {
				err = e.store.SaveState(ctx, cur)
			}
			if err == nil {
				n++
				if e.hub != nil {
					e.hub.Publish(cur.OrgID, hub.Event{Type: "alert", Data: a})
				}
			}
		}
		mu.Unlock()
		if err != nil && !errors.Is(err, fleet.ErrNotFound) {
			return n, err
		}
	}
	return n, nil
}

// RunOfflineChecks checks every interval until ctx ends.
func (e *Engine) RunOfflineChecks(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if n, err := e.CheckOffline(ctx); err != nil {
				e.log.Error("offline check failed", "err", err)
			} else if n > 0 {
				e.log.Info("vehicles went offline", "count", n)
			}
		}
	}
}

func (e *Engine) lock(vehicleID string) *sync.Mutex {
	m, _ := e.locks.LoadOrStore(vehicleID, &sync.Mutex{})
	return m.(*sync.Mutex)
}

// alert creates an alert unless the same kind fired for this vehicle within the cooldown.
func (e *Engine) alert(st *fleet.VehicleState, kind fleet.AlertKind, at time.Time, msg string, details map[string]any) (fleet.Alert, bool) {
	if last, ok := st.LastAlertAt[string(kind)]; ok && at.Sub(last) < e.cfg.AlertCooldown {
		return fleet.Alert{}, false
	}
	st.LastAlertAt[string(kind)] = at
	return newAlert(st.OrgID, st.VehicleID, kind, at, msg, details), true
}

func newAlert(orgID, vehicleID string, kind fleet.AlertKind, at time.Time, msg string, details map[string]any) fleet.Alert {
	return fleet.Alert{
		ID: uuid.Must(uuid.NewV7()).String(), OrgID: orgID, VehicleID: vehicleID,
		Kind: kind, Message: msg, Details: details, At: at,
	}
}

func validate(p fleet.Position, now time.Time, maxAge time.Duration) string {
	switch {
	case !p.Point.Valid():
		return "invalid coordinates"
	case math.IsNaN(p.SpeedKmh) || p.SpeedKmh < 0 || p.SpeedKmh > 300:
		return "speed out of range"
	case math.IsNaN(p.Heading) || p.Heading < 0 || p.Heading > 360:
		return "heading out of range"
	case p.At.After(now.Add(2 * time.Minute)):
		return "timestamp in the future"
	case p.At.Before(now.Add(-maxAge)):
		return "timestamp too old"
	}
	return ""
}

func hasFence(fences []fleet.Geofence, id string) bool {
	for _, f := range fences {
		if f.ID == id {
			return true
		}
	}
	return false
}
