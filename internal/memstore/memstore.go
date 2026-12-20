// Package memstore is an in-memory fleet.Store for tests and demos.
package memstore

import (
	"context"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/honestke/fleettrack/internal/fleet"
	"github.com/honestke/fleettrack/internal/geo"
)

type Store struct {
	mu        sync.RWMutex
	orgs      map[string]fleet.Org
	tokens    map[string]fleet.APIToken // by id
	vehicles  map[string]fleet.Vehicle
	devices   map[string]fleet.Device
	nonces    map[string]time.Time
	positions map[string][]fleet.Position // by vehicle id
	states    map[string]fleet.VehicleState
	fences    map[string]fleet.Geofence
	alerts    []fleet.Alert
}

var _ fleet.Store = (*Store)(nil)

func New() *Store {
	return &Store{
		orgs: map[string]fleet.Org{}, tokens: map[string]fleet.APIToken{}, vehicles: map[string]fleet.Vehicle{},
		devices: map[string]fleet.Device{}, nonces: map[string]time.Time{}, positions: map[string][]fleet.Position{},
		states: map[string]fleet.VehicleState{}, fences: map[string]fleet.Geofence{},
	}
}

func (s *Store) Ping(context.Context) error { return nil }

func (s *Store) CreateOrg(_ context.Context, o fleet.Org) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.orgs[o.ID]; ok {
		return fleet.ErrConflict
	}
	s.orgs[o.ID] = o
	return nil
}

func (s *Store) CreateToken(_ context.Context, t fleet.APIToken) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tokens[t.ID] = t
	return nil
}

func (s *Store) TokenByHash(_ context.Context, hash string) (fleet.APIToken, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, t := range s.tokens {
		if t.Hash == hash {
			return t, nil
		}
	}
	return fleet.APIToken{}, fleet.ErrNotFound
}

func (s *Store) ListTokens(_ context.Context, orgID string) ([]fleet.APIToken, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []fleet.APIToken
	for _, t := range s.tokens {
		if t.OrgID == orgID {
			out = append(out, t)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

func (s *Store) RevokeToken(_ context.Context, orgID, id string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tokens[id]
	if !ok || t.OrgID != orgID {
		return fleet.ErrNotFound
	}
	if t.RevokedAt == nil {
		t.RevokedAt = &at
		s.tokens[id] = t
	}
	return nil
}

func (s *Store) CreateVehicle(_ context.Context, v fleet.Vehicle) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, other := range s.vehicles {
		if other.OrgID == v.OrgID && strings.EqualFold(other.Plate, v.Plate) {
			return fleet.ErrConflict
		}
	}
	s.vehicles[v.ID] = v
	return nil
}

func (s *Store) GetVehicle(_ context.Context, orgID, id string) (fleet.Vehicle, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v, ok := s.vehicles[id]
	if !ok || v.OrgID != orgID {
		return fleet.Vehicle{}, fleet.ErrNotFound
	}
	return v, nil
}

func (s *Store) ListVehicles(_ context.Context, orgID string) ([]fleet.Vehicle, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []fleet.Vehicle
	for _, v := range s.vehicles {
		if v.OrgID == orgID {
			out = append(out, v)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Plate < out[j].Plate })
	return out, nil
}

func (s *Store) CreateDevice(_ context.Context, d fleet.Device) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.devices[d.ID]; ok {
		return fleet.ErrConflict
	}
	s.devices[d.ID] = d
	return nil
}

func (s *Store) GetDevice(_ context.Context, id string) (fleet.Device, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	d, ok := s.devices[id]
	if !ok {
		return fleet.Device{}, fleet.ErrNotFound
	}
	return d, nil
}

func (s *Store) RevokeDevice(_ context.Context, orgID, id string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.devices[id]
	if !ok || d.OrgID != orgID {
		return fleet.ErrNotFound
	}
	if d.RevokedAt == nil {
		d.RevokedAt = &at
		s.devices[id] = d
	}
	return nil
}

func (s *Store) RememberNonce(_ context.Context, deviceID, nonce string, expires time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for k, exp := range s.nonces {
		if exp.Before(now) {
			delete(s.nonces, k)
		}
	}
	key := deviceID + "\x00" + nonce
	if _, seen := s.nonces[key]; seen {
		return false, nil
	}
	s.nonces[key] = expires
	return true, nil
}

func (s *Store) SavePositions(_ context.Context, ps []fleet.Position) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range ps {
		s.positions[p.VehicleID] = append(s.positions[p.VehicleID], p)
	}
	return nil
}

func (s *Store) Track(_ context.Context, orgID, vehicleID string, from, to time.Time, limit int) ([]fleet.Position, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []fleet.Position
	for _, p := range s.positions[vehicleID] {
		if p.OrgID == orgID && !p.At.Before(from) && p.At.Before(to) {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func copyState(st fleet.VehicleState) fleet.VehicleState {
	st.InsideFences = cloneMap(st.InsideFences)
	st.LastAlertAt = cloneMap(st.LastAlertAt)
	if st.Last != nil {
		last := *st.Last
		st.Last = &last
	}
	return st
}

func cloneMap[V any](m map[string]V) map[string]V {
	out := make(map[string]V, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func (s *Store) GetState(_ context.Context, orgID, vehicleID string) (fleet.VehicleState, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	st, ok := s.states[vehicleID]
	if !ok || st.OrgID != orgID {
		return fleet.VehicleState{}, fleet.ErrNotFound
	}
	return copyState(st), nil
}

func (s *Store) SaveState(_ context.Context, st fleet.VehicleState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.states[st.VehicleID] = copyState(st)
	return nil
}

func (s *Store) ListStates(_ context.Context, orgID string) ([]fleet.VehicleState, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []fleet.VehicleState
	for _, st := range s.states {
		if st.OrgID == orgID {
			out = append(out, copyState(st))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].VehicleID < out[j].VehicleID })
	return out, nil
}

func (s *Store) SilentSince(_ context.Context, t time.Time) ([]fleet.VehicleState, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []fleet.VehicleState
	for _, st := range s.states {
		if !st.Offline && st.Last != nil && st.Last.ReceivedAt.Before(t) {
			out = append(out, copyState(st))
		}
	}
	return out, nil
}

func (s *Store) Near(_ context.Context, orgID string, p geo.Point, radiusM float64) ([]fleet.VehicleState, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []fleet.VehicleState
	for _, st := range s.states {
		if st.OrgID == orgID && st.Last != nil && geo.DistanceM(p, st.Last.Point) <= radiusM {
			out = append(out, copyState(st))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return geo.DistanceM(p, out[i].Last.Point) < geo.DistanceM(p, out[j].Last.Point)
	})
	return out, nil
}

func (s *Store) CreateGeofence(_ context.Context, g fleet.Geofence) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	g.Polygon = slices.Clone(g.Polygon)
	s.fences[g.ID] = g
	return nil
}

func (s *Store) ListGeofences(_ context.Context, orgID string) ([]fleet.Geofence, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []fleet.Geofence
	for _, g := range s.fences {
		if g.OrgID == orgID {
			out = append(out, g)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (s *Store) DeleteGeofence(_ context.Context, orgID, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	g, ok := s.fences[id]
	if !ok || g.OrgID != orgID {
		return fleet.ErrNotFound
	}
	delete(s.fences, id)
	return nil
}

func (s *Store) CreateAlert(_ context.Context, a fleet.Alert) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.alerts = append(s.alerts, a)
	return nil
}

func (s *Store) ListAlerts(_ context.Context, orgID string, openOnly bool, limit int) ([]fleet.Alert, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []fleet.Alert
	for i := len(s.alerts) - 1; i >= 0 && len(out) < limit; i-- {
		a := s.alerts[i]
		if a.OrgID == orgID && (!openOnly || a.AcknowledgedAt == nil) {
			out = append(out, a)
		}
	}
	return out, nil
}

func (s *Store) AckAlert(_ context.Context, orgID, id string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, a := range s.alerts {
		if a.ID == id && a.OrgID == orgID {
			if a.AcknowledgedAt == nil {
				s.alerts[i].AcknowledgedAt = &at
			}
			return nil
		}
	}
	return fleet.ErrNotFound
}
