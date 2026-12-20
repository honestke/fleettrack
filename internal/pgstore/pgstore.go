// Package pgstore is the PostgreSQL + PostGIS implementation of fleet.Store.
package pgstore

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/honestke/fleettrack/internal/fleet"
	"github.com/honestke/fleettrack/internal/geo"
)

//go:embed migrations/*.sql
var migrations embed.FS

type Store struct{ db *pgxpool.Pool }

var _ fleet.Store = (*Store)(nil)

func Open(ctx context.Context, url string) (*Store, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, err
	}
	cfg.MaxConns = 20
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	// The database may still be starting (a fresh container, a failover):
	// retry for up to a minute before giving up.
	deadline := time.Now().Add(time.Minute)
	for wait := 500 * time.Millisecond; ; wait = min(wait*2, 5*time.Second) {
		err = pool.Ping(ctx)
		if err == nil {
			return &Store{db: pool}, nil
		}
		if time.Now().Add(wait).After(deadline) {
			pool.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			pool.Close()
			return nil, ctx.Err()
		case <-time.After(wait):
		}
	}
}

func (s *Store) Close() { s.db.Close() }

func (s *Store) Ping(ctx context.Context) error { return s.db.Ping(ctx) }

// Migrate applies pending migrations under an advisory lock, so several
// replicas starting at once do not race.
func (s *Store) Migrate(ctx context.Context) error {
	conn, err := s.db.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock(727274)"); err != nil {
		return err
	}
	defer conn.Exec(context.Background(), "SELECT pg_advisory_unlock(727274)") //nolint:errcheck

	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (name text PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		return err
	}
	names, err := fs.Glob(migrations, "migrations/*.sql")
	if err != nil {
		return err
	}
	sort.Strings(names)
	for _, name := range names {
		var done bool
		if err := conn.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE name = $1)", name).Scan(&done); err != nil {
			return err
		}
		if done {
			continue
		}
		body, err := migrations.ReadFile(name)
		if err != nil {
			return err
		}
		err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, string(body)); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
			_, err := tx.Exec(ctx, "INSERT INTO schema_migrations (name) VALUES ($1)", name)
			return err
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func mapErr(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return fleet.ErrNotFound
	}
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		switch pg.Code {
		case "23505":
			return fleet.ErrConflict
		case "22P02", "23503": // malformed uuid, missing parent: the record does not exist for this caller
			return fleet.ErrNotFound
		}
	}
	return err
}

func exactlyOne(tag pgconn.CommandTag, err error) error {
	if err != nil {
		return mapErr(err)
	}
	if tag.RowsAffected() == 0 {
		return fleet.ErrNotFound
	}
	return nil
}

// --- orgs and tokens ---------------------------------------------------------

func (s *Store) CreateOrg(ctx context.Context, o fleet.Org) error {
	_, err := s.db.Exec(ctx, "INSERT INTO orgs (id, name, created_at) VALUES ($1, $2, $3)", o.ID, o.Name, o.CreatedAt)
	return mapErr(err)
}

func (s *Store) CreateToken(ctx context.Context, t fleet.APIToken) error {
	_, err := s.db.Exec(ctx, `INSERT INTO api_tokens (id, org_id, name, scope, hash, created_at) VALUES ($1, $2, $3, $4, $5, $6)`,
		t.ID, t.OrgID, t.Name, t.Scope, t.Hash, t.CreatedAt)
	return mapErr(err)
}

const tokenCols = "id, org_id, name, scope, hash, created_at, revoked_at"

func scanToken(row pgx.Row) (fleet.APIToken, error) {
	var t fleet.APIToken
	err := row.Scan(&t.ID, &t.OrgID, &t.Name, &t.Scope, &t.Hash, &t.CreatedAt, &t.RevokedAt)
	return t, mapErr(err)
}

func (s *Store) TokenByHash(ctx context.Context, hash string) (fleet.APIToken, error) {
	return scanToken(s.db.QueryRow(ctx, "SELECT "+tokenCols+" FROM api_tokens WHERE hash = $1", hash))
}

func (s *Store) ListTokens(ctx context.Context, orgID string) ([]fleet.APIToken, error) {
	rows, err := s.db.Query(ctx, "SELECT "+tokenCols+" FROM api_tokens WHERE org_id = $1 ORDER BY created_at", orgID)
	if err != nil {
		return nil, mapErr(err)
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (fleet.APIToken, error) { return scanToken(r) })
}

func (s *Store) RevokeToken(ctx context.Context, orgID, id string, at time.Time) error {
	return exactlyOne(s.db.Exec(ctx,
		"UPDATE api_tokens SET revoked_at = coalesce(revoked_at, $3) WHERE org_id = $1 AND id = $2", orgID, id, at))
}

// --- vehicles and devices ---------------------------------------------------

const vehicleCols = "id, org_id, plate, kind, speed_limit_kmh, created_at"

func scanVehicle(row pgx.Row) (fleet.Vehicle, error) {
	var v fleet.Vehicle
	err := row.Scan(&v.ID, &v.OrgID, &v.Plate, &v.Kind, &v.SpeedLimitKmh, &v.CreatedAt)
	return v, mapErr(err)
}

func (s *Store) CreateVehicle(ctx context.Context, v fleet.Vehicle) error {
	_, err := s.db.Exec(ctx, "INSERT INTO vehicles ("+vehicleCols+") VALUES ($1, $2, $3, $4, $5, $6)",
		v.ID, v.OrgID, v.Plate, v.Kind, v.SpeedLimitKmh, v.CreatedAt)
	return mapErr(err)
}

func (s *Store) GetVehicle(ctx context.Context, orgID, id string) (fleet.Vehicle, error) {
	return scanVehicle(s.db.QueryRow(ctx, "SELECT "+vehicleCols+" FROM vehicles WHERE org_id = $1 AND id = $2", orgID, id))
}

func (s *Store) ListVehicles(ctx context.Context, orgID string) ([]fleet.Vehicle, error) {
	rows, err := s.db.Query(ctx, "SELECT "+vehicleCols+" FROM vehicles WHERE org_id = $1 ORDER BY plate", orgID)
	if err != nil {
		return nil, mapErr(err)
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (fleet.Vehicle, error) { return scanVehicle(r) })
}

func (s *Store) CreateDevice(ctx context.Context, d fleet.Device) error {
	_, err := s.db.Exec(ctx, `INSERT INTO devices (id, org_id, vehicle_id, sealed_secret, created_at) VALUES ($1, $2, $3, $4, $5)`,
		d.ID, d.OrgID, d.VehicleID, d.SealedSecret, d.CreatedAt)
	return mapErr(err)
}

func (s *Store) GetDevice(ctx context.Context, id string) (fleet.Device, error) {
	var d fleet.Device
	err := s.db.QueryRow(ctx, `SELECT id, org_id, vehicle_id, sealed_secret, created_at, revoked_at FROM devices WHERE id = $1`, id).
		Scan(&d.ID, &d.OrgID, &d.VehicleID, &d.SealedSecret, &d.CreatedAt, &d.RevokedAt)
	return d, mapErr(err)
}

func (s *Store) RevokeDevice(ctx context.Context, orgID, id string, at time.Time) error {
	return exactlyOne(s.db.Exec(ctx,
		"UPDATE devices SET revoked_at = coalesce(revoked_at, $3) WHERE org_id = $1 AND id = $2", orgID, id, at))
}

func (s *Store) RememberNonce(ctx context.Context, deviceID, nonce string, expires time.Time) (bool, error) {
	// Housekeeping is cheap with the expiry index; doing it here avoids a cron job.
	if _, err := s.db.Exec(ctx, "DELETE FROM device_nonces WHERE expires_at < now()"); err != nil {
		return false, err
	}
	tag, err := s.db.Exec(ctx,
		"INSERT INTO device_nonces (device_id, nonce, expires_at) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING", deviceID, nonce, expires)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// --- positions and state -----------------------------------------------------

func (s *Store) SavePositions(ctx context.Context, ps []fleet.Position) error {
	_, err := s.db.CopyFrom(ctx, pgx.Identifier{"positions"},
		// geom is a generated column, computed by PostgreSQL from lat and lon.
		[]string{"org_id", "vehicle_id", "device_id", "at", "lat", "lon", "speed_kmh", "heading", "ignition", "received_at"},
		pgx.CopyFromSlice(len(ps), func(i int) ([]any, error) {
			p := ps[i]
			return []any{p.OrgID, p.VehicleID, p.DeviceID, p.At, p.Lat, p.Lon, float32(p.SpeedKmh), float32(p.Heading), p.Ignition, p.ReceivedAt}, nil
		}))
	return mapErr(err)
}

func (s *Store) Track(ctx context.Context, orgID, vehicleID string, from, to time.Time, limit int) ([]fleet.Position, error) {
	rows, err := s.db.Query(ctx, `SELECT org_id, vehicle_id, device_id, lat, lon, at, speed_kmh, heading, ignition, received_at
		FROM positions WHERE org_id = $1 AND vehicle_id = $2 AND at >= $3 AND at < $4 ORDER BY at LIMIT $5`,
		orgID, vehicleID, from, to, limit)
	if err != nil {
		return nil, mapErr(err)
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (fleet.Position, error) {
		var p fleet.Position
		var speed, heading float32
		err := r.Scan(&p.OrgID, &p.VehicleID, &p.DeviceID, &p.Lat, &p.Lon, &p.At, &speed, &heading, &p.Ignition, &p.ReceivedAt)
		p.SpeedKmh, p.Heading = float64(speed), float64(heading)
		return p, err
	})
}

const stateCols = "vehicle_id, org_id, last, inside_fences, overspeed_streak, last_alert_at, offline"

func scanState(row pgx.Row) (fleet.VehicleState, error) {
	var st fleet.VehicleState
	var last, inside, alerts []byte
	if err := row.Scan(&st.VehicleID, &st.OrgID, &last, &inside, &st.OverspeedStreak, &alerts, &st.Offline); err != nil {
		return st, mapErr(err)
	}
	if len(last) > 0 && string(last) != "null" {
		st.Last = &fleet.Position{}
		if err := json.Unmarshal(last, st.Last); err != nil {
			return st, err
		}
		st.Last.OrgID = st.OrgID
	}
	if err := json.Unmarshal(inside, &st.InsideFences); err != nil {
		return st, err
	}
	return st, json.Unmarshal(alerts, &st.LastAlertAt)
}

func (s *Store) GetState(ctx context.Context, orgID, vehicleID string) (fleet.VehicleState, error) {
	return scanState(s.db.QueryRow(ctx, "SELECT "+stateCols+" FROM vehicle_states WHERE org_id = $1 AND vehicle_id = $2", orgID, vehicleID))
}

func (s *Store) SaveState(ctx context.Context, st fleet.VehicleState) error {
	last, _ := json.Marshal(st.Last)
	inside, _ := json.Marshal(orEmpty(st.InsideFences))
	alerts, _ := json.Marshal(orEmpty(st.LastAlertAt))
	var lat, lon, received any
	if st.Last != nil {
		lat, lon, received = st.Last.Lat, st.Last.Lon, st.Last.ReceivedAt
	}
	_, err := s.db.Exec(ctx, `INSERT INTO vehicle_states
		(vehicle_id, org_id, last, last_geom, last_received_at, inside_fences, overspeed_streak, last_alert_at, offline)
		VALUES ($1, $2, $3, ST_SetSRID(ST_MakePoint($5::float8, $4::float8), 4326)::geography, $6, $7, $8, $9, $10)
		ON CONFLICT (vehicle_id) DO UPDATE SET last = EXCLUDED.last, last_geom = EXCLUDED.last_geom,
		  last_received_at = EXCLUDED.last_received_at, inside_fences = EXCLUDED.inside_fences,
		  overspeed_streak = EXCLUDED.overspeed_streak, last_alert_at = EXCLUDED.last_alert_at, offline = EXCLUDED.offline
		WHERE vehicle_states.org_id = EXCLUDED.org_id`,
		st.VehicleID, st.OrgID, last, lat, lon, received, inside, st.OverspeedStreak, alerts, st.Offline)
	return mapErr(err)
}

func orEmpty[V any](m map[string]V) map[string]V {
	if m == nil {
		return map[string]V{}
	}
	return m
}

func (s *Store) listStates(ctx context.Context, where string, args ...any) ([]fleet.VehicleState, error) {
	rows, err := s.db.Query(ctx, "SELECT "+stateCols+" FROM vehicle_states WHERE "+where, args...)
	if err != nil {
		return nil, mapErr(err)
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (fleet.VehicleState, error) { return scanState(r) })
}

func (s *Store) ListStates(ctx context.Context, orgID string) ([]fleet.VehicleState, error) {
	return s.listStates(ctx, "org_id = $1 ORDER BY vehicle_id", orgID)
}

func (s *Store) SilentSince(ctx context.Context, t time.Time) ([]fleet.VehicleState, error) {
	return s.listStates(ctx, "NOT offline AND last_received_at < $1 LIMIT 1000", t)
}

func (s *Store) Near(ctx context.Context, orgID string, p geo.Point, radiusM float64) ([]fleet.VehicleState, error) {
	return s.listStates(ctx, `org_id = $1
		AND ST_DWithin(last_geom, ST_SetSRID(ST_MakePoint($3, $2), 4326)::geography, $4)
		ORDER BY ST_Distance(last_geom, ST_SetSRID(ST_MakePoint($3, $2), 4326)::geography) LIMIT 200`,
		orgID, p.Lat, p.Lon, radiusM)
}

// --- geofences and alerts ---------------------------------------------------

func polygonGeoJSON(pg geo.Polygon) string {
	var b strings.Builder
	b.WriteString(`{"type":"Polygon","coordinates":[[`)
	for _, p := range pg {
		fmt.Fprintf(&b, "[%f,%f],", p.Lon, p.Lat)
	}
	fmt.Fprintf(&b, "[%f,%f]]]}", pg[0].Lon, pg[0].Lat) // close the ring
	return b.String()
}

func (s *Store) CreateGeofence(ctx context.Context, g fleet.Geofence) error {
	poly, _ := json.Marshal(g.Polygon)
	_, err := s.db.Exec(ctx, `INSERT INTO geofences (id, org_id, name, polygon, area, alert_on_enter, alert_on_exit, created_at)
		VALUES ($1, $2, $3, $4, ST_GeomFromGeoJSON($5)::geography, $6, $7, $8)`,
		g.ID, g.OrgID, g.Name, poly, polygonGeoJSON(g.Polygon), g.AlertOnEnter, g.AlertOnExit, g.CreatedAt)
	return mapErr(err)
}

func (s *Store) ListGeofences(ctx context.Context, orgID string) ([]fleet.Geofence, error) {
	rows, err := s.db.Query(ctx, `SELECT id, org_id, name, polygon, alert_on_enter, alert_on_exit, created_at
		FROM geofences WHERE org_id = $1 ORDER BY name`, orgID)
	if err != nil {
		return nil, mapErr(err)
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (fleet.Geofence, error) {
		var g fleet.Geofence
		var poly []byte
		if err := r.Scan(&g.ID, &g.OrgID, &g.Name, &poly, &g.AlertOnEnter, &g.AlertOnExit, &g.CreatedAt); err != nil {
			return g, err
		}
		return g, json.Unmarshal(poly, &g.Polygon)
	})
}

func (s *Store) DeleteGeofence(ctx context.Context, orgID, id string) error {
	return exactlyOne(s.db.Exec(ctx, "DELETE FROM geofences WHERE org_id = $1 AND id = $2", orgID, id))
}

func (s *Store) CreateAlert(ctx context.Context, a fleet.Alert) error {
	details, _ := json.Marshal(a.Details)
	_, err := s.db.Exec(ctx, `INSERT INTO alerts (id, org_id, vehicle_id, kind, message, details, at) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		a.ID, a.OrgID, a.VehicleID, a.Kind, a.Message, details, a.At)
	return mapErr(err)
}

func (s *Store) ListAlerts(ctx context.Context, orgID string, openOnly bool, limit int) ([]fleet.Alert, error) {
	rows, err := s.db.Query(ctx, `SELECT id, org_id, vehicle_id, kind, message, details, at, acknowledged_at FROM alerts
		WHERE org_id = $1 AND (NOT $2 OR acknowledged_at IS NULL) ORDER BY at DESC, id DESC LIMIT $3`, orgID, openOnly, limit)
	if err != nil {
		return nil, mapErr(err)
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (fleet.Alert, error) {
		var a fleet.Alert
		var details []byte
		if err := r.Scan(&a.ID, &a.OrgID, &a.VehicleID, &a.Kind, &a.Message, &details, &a.At, &a.AcknowledgedAt); err != nil {
			return a, err
		}
		if len(details) > 0 {
			if err := json.Unmarshal(details, &a.Details); err != nil {
				return a, err
			}
		}
		return a, nil
	})
}

func (s *Store) AckAlert(ctx context.Context, orgID, id string, at time.Time) error {
	return exactlyOne(s.db.Exec(ctx,
		"UPDATE alerts SET acknowledged_at = coalesce(acknowledged_at, $3) WHERE org_id = $1 AND id = $2", orgID, id, at))
}
