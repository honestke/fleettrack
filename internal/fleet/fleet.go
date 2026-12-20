// Package fleet defines FleetTrack's domain types and the storage contract.
package fleet

import (
	"context"
	"errors"
	"time"

	"github.com/honestke/fleettrack/internal/geo"
)

var (
	ErrNotFound = errors.New("not found")
	ErrConflict = errors.New("already exists")
)

type Org struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"createdAt"`
}

// Scope is what an API token may do. Each scope includes the ones below it.
type Scope string

const (
	ScopeRead  Scope = "read"
	ScopeWrite Scope = "write"
	ScopeAdmin Scope = "admin"
)

func (s Scope) Valid() bool { return s == ScopeRead || s == ScopeWrite || s == ScopeAdmin }

// Allows reports whether a token with scope s may act at level need.
func (s Scope) Allows(need Scope) bool {
	rank := map[Scope]int{ScopeRead: 1, ScopeWrite: 2, ScopeAdmin: 3}
	return rank[s] >= rank[need] && rank[need] > 0
}

type APIToken struct {
	ID        string     `json:"id"`
	OrgID     string     `json:"orgId"`
	Name      string     `json:"name"`
	Scope     Scope      `json:"scope"`
	Hash      string     `json:"-"`
	CreatedAt time.Time  `json:"createdAt"`
	RevokedAt *time.Time `json:"revokedAt,omitempty"`
}

type Vehicle struct {
	ID            string    `json:"id"`
	OrgID         string    `json:"orgId"`
	Plate         string    `json:"plate"`
	Kind          string    `json:"kind"`
	SpeedLimitKmh int       `json:"speedLimitKmh"`
	CreatedAt     time.Time `json:"createdAt"`
}

// Device is a GPS tracker fitted to a vehicle. Its shared secret is stored
// encrypted (SealedSecret) and is shown to the operator only once.
type Device struct {
	ID           string     `json:"id"`
	OrgID        string     `json:"orgId"`
	VehicleID    string     `json:"vehicleId"`
	SealedSecret string     `json:"-"`
	CreatedAt    time.Time  `json:"createdAt"`
	RevokedAt    *time.Time `json:"revokedAt,omitempty"`
}

type Position struct {
	OrgID     string `json:"-"`
	VehicleID string `json:"vehicleId"`
	DeviceID  string `json:"deviceId"`
	geo.Point
	At         time.Time `json:"at"`
	SpeedKmh   float64   `json:"speedKmh"`
	Heading    float64   `json:"heading"`
	Ignition   bool      `json:"ignition"`
	ReceivedAt time.Time `json:"receivedAt"`
}

// VehicleState is the latest known state of a vehicle, kept for live views and
// for detecting changes (entering a fence, sustained speeding, going offline).
type VehicleState struct {
	VehicleID       string               `json:"vehicleId"`
	OrgID           string               `json:"-"`
	Last            *Position            `json:"last,omitempty"`
	InsideFences    map[string]bool      `json:"insideFences"`
	OverspeedStreak int                  `json:"-"`
	LastAlertAt     map[string]time.Time `json:"-"`
	Offline         bool                 `json:"offline"`
}

type Geofence struct {
	ID           string      `json:"id"`
	OrgID        string      `json:"orgId"`
	Name         string      `json:"name"`
	Polygon      geo.Polygon `json:"polygon"`
	AlertOnEnter bool        `json:"alertOnEnter"`
	AlertOnExit  bool        `json:"alertOnExit"`
	CreatedAt    time.Time   `json:"createdAt"`
}

type AlertKind string

const (
	AlertOverspeed     AlertKind = "overspeed"
	AlertGeofenceEnter AlertKind = "geofence_enter"
	AlertGeofenceExit  AlertKind = "geofence_exit"
	AlertOffline       AlertKind = "offline"
	AlertTamper        AlertKind = "tamper"
)

type Alert struct {
	ID             string         `json:"id"`
	OrgID          string         `json:"orgId"`
	VehicleID      string         `json:"vehicleId"`
	Kind           AlertKind      `json:"kind"`
	Message        string         `json:"message"`
	Details        map[string]any `json:"details,omitempty"`
	At             time.Time      `json:"at"`
	AcknowledgedAt *time.Time     `json:"acknowledgedAt,omitempty"`
}

// Store is everything FleetTrack persists. Every method that reads or changes
// an organisation's data takes the org id and must filter by it: a record from
// another organisation is reported as ErrNotFound, never returned.
type Store interface {
	CreateOrg(ctx context.Context, o Org) error
	CreateToken(ctx context.Context, t APIToken) error
	TokenByHash(ctx context.Context, hash string) (APIToken, error)
	ListTokens(ctx context.Context, orgID string) ([]APIToken, error)
	RevokeToken(ctx context.Context, orgID, id string, at time.Time) error

	CreateVehicle(ctx context.Context, v Vehicle) error
	GetVehicle(ctx context.Context, orgID, id string) (Vehicle, error)
	ListVehicles(ctx context.Context, orgID string) ([]Vehicle, error)

	CreateDevice(ctx context.Context, d Device) error
	// GetDevice looks a device up by id alone: devices authenticate before
	// their organisation is known.
	GetDevice(ctx context.Context, id string) (Device, error)
	RevokeDevice(ctx context.Context, orgID, id string, at time.Time) error
	// RememberNonce records a device nonce and reports false if it was already seen.
	RememberNonce(ctx context.Context, deviceID, nonce string, expires time.Time) (bool, error)

	SavePositions(ctx context.Context, ps []Position) error
	Track(ctx context.Context, orgID, vehicleID string, from, to time.Time, limit int) ([]Position, error)

	GetState(ctx context.Context, orgID, vehicleID string) (VehicleState, error)
	SaveState(ctx context.Context, s VehicleState) error
	ListStates(ctx context.Context, orgID string) ([]VehicleState, error)
	// SilentSince lists online vehicles (in every org) last heard from before t.
	SilentSince(ctx context.Context, t time.Time) ([]VehicleState, error)
	Near(ctx context.Context, orgID string, p geo.Point, radiusM float64) ([]VehicleState, error)

	CreateGeofence(ctx context.Context, g Geofence) error
	ListGeofences(ctx context.Context, orgID string) ([]Geofence, error)
	DeleteGeofence(ctx context.Context, orgID, id string) error

	CreateAlert(ctx context.Context, a Alert) error
	ListAlerts(ctx context.Context, orgID string, openOnly bool, limit int) ([]Alert, error)
	AckAlert(ctx context.Context, orgID, id string, at time.Time) error

	Ping(ctx context.Context) error
}
