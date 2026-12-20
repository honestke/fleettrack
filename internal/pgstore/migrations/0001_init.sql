-- FleetTrack schema. PostGIS provides the geography types and spatial indexes.
CREATE EXTENSION IF NOT EXISTS postgis;

CREATE TABLE orgs (
  id          uuid PRIMARY KEY,
  name        text NOT NULL CHECK (length(name) BETWEEN 2 AND 120),
  created_at  timestamptz NOT NULL
);

CREATE TABLE api_tokens (
  id          uuid PRIMARY KEY,
  org_id      uuid NOT NULL REFERENCES orgs(id),
  name        text NOT NULL,
  scope       text NOT NULL CHECK (scope IN ('read', 'write', 'admin')),
  hash        text NOT NULL UNIQUE,
  created_at  timestamptz NOT NULL,
  revoked_at  timestamptz
);
CREATE INDEX api_tokens_org_idx ON api_tokens (org_id);

CREATE TABLE vehicles (
  id               uuid PRIMARY KEY,
  org_id           uuid NOT NULL REFERENCES orgs(id),
  plate            text NOT NULL,
  kind             text NOT NULL,
  speed_limit_kmh  integer NOT NULL CHECK (speed_limit_kmh BETWEEN 0 AND 200),
  created_at       timestamptz NOT NULL
);
CREATE UNIQUE INDEX vehicles_org_plate_idx ON vehicles (org_id, upper(plate));

CREATE TABLE devices (
  id             text PRIMARY KEY,
  org_id         uuid NOT NULL REFERENCES orgs(id),
  vehicle_id     uuid NOT NULL REFERENCES vehicles(id),
  sealed_secret  text NOT NULL,
  created_at     timestamptz NOT NULL,
  revoked_at     timestamptz
);

CREATE TABLE device_nonces (
  device_id   text NOT NULL,
  nonce       text NOT NULL,
  expires_at  timestamptz NOT NULL,
  PRIMARY KEY (device_id, nonce)
);
CREATE INDEX device_nonces_expiry_idx ON device_nonces (expires_at);

CREATE TABLE positions (
  org_id       uuid NOT NULL,
  vehicle_id   uuid NOT NULL REFERENCES vehicles(id),
  device_id    text NOT NULL,
  at           timestamptz NOT NULL,
  lat          double precision NOT NULL,
  lon          double precision NOT NULL,
  geom         geography(Point, 4326) GENERATED ALWAYS AS (ST_SetSRID(ST_MakePoint(lon, lat), 4326)::geography) STORED,
  speed_kmh    real NOT NULL,
  heading      real NOT NULL,
  ignition     boolean NOT NULL,
  received_at  timestamptz NOT NULL
);
CREATE INDEX positions_vehicle_at_idx ON positions (vehicle_id, at);
CREATE INDEX positions_at_brin ON positions USING brin (at);

CREATE TABLE vehicle_states (
  vehicle_id        uuid PRIMARY KEY REFERENCES vehicles(id),
  org_id            uuid NOT NULL,
  last              jsonb,
  last_geom         geography(Point, 4326),
  last_received_at  timestamptz,
  inside_fences     jsonb NOT NULL DEFAULT '{}',
  overspeed_streak  integer NOT NULL DEFAULT 0,
  last_alert_at     jsonb NOT NULL DEFAULT '{}',
  offline           boolean NOT NULL DEFAULT false
);
CREATE INDEX vehicle_states_org_idx ON vehicle_states (org_id);
CREATE INDEX vehicle_states_geom_idx ON vehicle_states USING gist (last_geom);
CREATE INDEX vehicle_states_silent_idx ON vehicle_states (last_received_at) WHERE NOT offline;

CREATE TABLE geofences (
  id              uuid PRIMARY KEY,
  org_id          uuid NOT NULL REFERENCES orgs(id),
  name            text NOT NULL,
  polygon         jsonb NOT NULL,
  area            geography(Polygon, 4326) NOT NULL,
  alert_on_enter  boolean NOT NULL,
  alert_on_exit   boolean NOT NULL,
  created_at      timestamptz NOT NULL
);
CREATE INDEX geofences_org_idx ON geofences (org_id);
CREATE INDEX geofences_area_idx ON geofences USING gist (area);

CREATE TABLE alerts (
  id               uuid PRIMARY KEY,
  org_id           uuid NOT NULL REFERENCES orgs(id),
  vehicle_id       uuid NOT NULL REFERENCES vehicles(id),
  kind             text NOT NULL,
  message          text NOT NULL,
  details          jsonb,
  at               timestamptz NOT NULL,
  acknowledged_at  timestamptz
);
CREATE INDEX alerts_org_at_idx ON alerts (org_id, at DESC);
