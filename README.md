# FleetTrack

Real-time GPS fleet tracking for matatu saccos, boda-boda fleets, logistics
and school transport. It shows trackers on a live map and alerts on speeding,
geofence entry and exit, vehicles going silent, and GPS spoofing.

![Live dashboard with six matatus moving on Nairobi routes](docs/dashboard.jpg)

| | |
|---|---|
| **Server** | Go 1.27, one static binary (`fleetd`) |
| **Database** | PostgreSQL 17 + PostGIS (geography columns, GiST indexes) |
| **Device ingest** | Signed HTTPS (HMAC-SHA256) **and** an embedded MQTT broker |
| **Live updates** | WebSocket; fan-out across replicas through PostgreSQL `LISTEN/NOTIFY` |
| **Dashboard** | Leaflet + OpenStreetMap, embedded in the binary, no build step |
| **Deploy** | Distroless container, docker compose, Kubernetes (HPA, PDB, NetworkPolicy, restricted PSS) |

## What it does

- **Live map** of every vehicle with speed and last-seen time, updated as reports arrive.
- **Overspeed alerts** per vehicle limit. An alert needs two readings over the limit in a row, so one bad reading does not trigger it, and repeats are held back for 5 minutes.
- **Geofences**: draw any polygon (depots, stages, no-go areas) and get an alert on enter and/or exit.
- **Offline detection**: an alert when a tracker has been silent for 10 minutes (configurable).
- **Tamper / spoofing detection**: a report implying travel faster than 250 km/h since the last fix is rejected and raises an alert.
- **History and reports**: the route over any period up to 31 days, plus daily distance per vehicle (Nairobi time).
- **"Who is near?"**: vehicles within a radius of a point, using PostGIS `ST_DWithin`.
- **Multi-tenant**: one deployment serves many saccos or companies, each isolated from the others.

## Quick start

```bash
cp .env.example .env
# fill FLEET_ENCRYPTION_KEYS, FLEET_BOOTSTRAP_TOKEN and POSTGRES_PASSWORD (commands are in the file)
docker compose --profile demo up --build
```

The simulator creates a demo sacco, registers six matatus on Thika Road,
Mombasa Road, Ngong Road, Waiyaki Way and Jogoo Road, and prints an admin
token. Open <http://localhost:8080> and sign in with it.

Without Docker (in-memory store, data lost on restart):

```bash
export FLEET_ENCRYPTION_KEYS="k1:$(openssl rand -base64 32)" FLEET_BOOTSTRAP_TOKEN="$(openssl rand -hex 24)"
go run ./cmd/fleetd &
go run ./cmd/simulator -bootstrap "$FLEET_BOOTSTRAP_TOKEN"
```

## API

All operator endpoints take `Authorization: Bearer ftk_…`. Tokens have a
scope: **read** (dashboards, wallboards), **write** (dispatchers: vehicles,
geofences, acknowledging alerts) or **admin** (tokens and devices).

| Method | Path | Scope | |
|---|---|---|---|
| POST | `/v1/orgs` | bootstrap | Create an organisation; returns its first admin token |
| GET/POST | `/v1/tokens` | admin | List / issue tokens (shown once) |
| DELETE | `/v1/tokens/{id}` | admin | Revoke |
| GET/POST | `/v1/vehicles` | read / write | |
| POST | `/v1/vehicles/{id}/devices` | admin | Register a tracker; returns its secret **once** |
| DELETE | `/v1/devices/{id}` | admin | Revoke a tracker immediately (HTTP and MQTT) |
| GET | `/v1/vehicles/{id}/track?from=&to=` | read | Route history + distance |
| GET | `/v1/vehicles/near?lat=&lon=&radiusM=` | read | Vehicles nearby |
| GET | `/v1/live/state` | read | Latest state of every vehicle |
| GET | `/v1/live` | read | WebSocket; send `{"token":"…"}` as the first message |
| GET/POST/DELETE | `/v1/geofences` | read / write | |
| GET | `/v1/alerts?open=true` | read | |
| POST | `/v1/alerts/{id}/ack` | write | |
| GET | `/v1/reports/distance?date=YYYY-MM-DD` | read | Distance per vehicle for a day |
| POST | `/v1/ingest` | device signature | Tracker reports, see [device protocol](docs/device-protocol.md) |
| GET | `/healthz`, `/readyz` | – | Liveness / readiness (database) |

## Security

Security is a core part of the design. In summary:

- **Devices sign every message.** HMAC-SHA256 covers the device id, a timestamp, a single-use nonce and the body hash. A tampered body, replayed request, stale timestamp or revoked device is refused, and every refusal gets the same answer.
- **Device secrets are encrypted at rest** with AES-256-GCM, bound to the device id, and stored with key ids so keys can be rotated. A database dump alone cannot forge telemetry.
- **API tokens** are 256-bit random, stored only as SHA-256 hashes, scoped, revocable, and prefixed `ftk_` so secret scanners can spot leaks.
- **Tenant isolation**: every query is filtered by organisation. Another organisation's records answer *404*, never *403*, so their existence is not revealed. Tests try every endpoint across tenants.
- **MQTT** uses time-limited HMAC passwords and per-device topic ACLs. Subscribing, retained messages and wildcards are disabled.
- **Hardened HTTP**: strict CSP, HSTS, and frame-ancestors none. Request bodies are size-limited, unknown JSON fields are rejected, rate limits apply per token and per device, and the server has timeouts against slowloris.
- **Hardened runtime**: distroless non-root image, read-only filesystem, all capabilities dropped, restricted Pod Security, default-deny NetworkPolicy.
- **Supply chain**: `govulncheck`, `staticcheck` and the race detector run in CI; Dependabot covers Go modules, Actions and Docker.

See [SECURITY.md](SECURITY.md) and the [threat model](docs/threat-model.md).

## Development

```bash
make test    # unit + API tests with the race detector
make cover
make lint    # vet, staticcheck, govulncheck
TEST_DATABASE_URL=postgres://… go test ./internal/pgstore/   # PostGIS conformance
```

The `internal/storetest` suite runs against both the in-memory store and
PostGIS, so the two cannot drift apart.

## Layout

```
cmd/fleetd          server
cmd/simulator       virtual vehicles for demos and load tests
internal/engine     validation, spoofing checks, overspeed, geofences, offline
internal/api        REST, signed ingest, WebSocket, middleware
internal/mqttingest embedded broker with device auth and ACLs
internal/pgstore    PostGIS store, migrations, cross-replica live relay
internal/memstore   in-memory store
internal/secure     encryption, signatures, tokens
internal/geo        distance and point-in-polygon
web/static          dashboard
deploy/k8s          Kubernetes manifests
```

More detail: [architecture](docs/architecture.md).
