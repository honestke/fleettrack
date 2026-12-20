# Architecture

```
  GSM trackers ──MQTT──┐                         ┌── dashboards (WebSocket)
                       ▼                         │
  phones / gateways ─HTTPS─► fleetd ─────────────┤
                       (ingest → engine → store) │
                                │   ▲            └── REST clients
                                ▼   │ LISTEN/NOTIFY
                         PostgreSQL + PostGIS
```

## Request path for a report

1. **Authenticate**: an HTTP signature check, or MQTT connect auth plus a topic ACL. The device secret is decrypted from its sealed form on each request; nothing is cached in plaintext.
2. **Engine** (`internal/engine`), holding a lock for the vehicle:
   - sorts the batch by fix time;
   - validates each fix (coordinates, speed, heading, not in the future, not older than 7 days);
   - compares it with the last known state:
     - an older fix goes to history only;
     - an impossible jump becomes a tamper alert;
     - an accepted fix updates overspeed streaks and geofence membership.
3. **Store**: positions are written with `COPY` (fast for batches). Alerts and the new vehicle state follow.
4. **Publish**: each position and alert goes out as a live event. With PostgreSQL, events travel through `pg_notify`, and every replica's relay hands them to its local hub. So a dashboard sees all of its organisation's vehicles whichever replica it is connected to.

A ticker runs `CheckOffline` every minute. It re-reads each silent vehicle
under its lock before raising an alert, so a report that arrives at the same
moment is not lost.

## Data model

- `positions` is append-only and indexed by `(vehicle_id, at)` plus a BRIN on `at`. It can be partitioned by month with no code changes.
- `vehicle_states` holds one row per vehicle with the latest fix, geofence membership and alert cooldowns. It has a GiST index on `last_geom` for "near" queries and a partial index for finding silent vehicles.
- `geofences` stores both the JSON polygon (for the engine's in-process checks) and a PostGIS `geography(Polygon)` (for spatial queries and reporting).
- `device_nonces` expires after 10 minutes; expired rows are pruned on insert.

## Why these choices

- **Go**: one static binary, cheap goroutines for thousands of connected trackers, and a strong standard library for HTTP and crypto.
- **Embedded MQTT broker**: cheap GSM trackers speak MQTT. Embedding the broker means one thing to deploy and lets device auth reuse the same code and store.
- **PostGIS rather than a separate time-series database**: one system to run, back up and secure. Spatial indexes and `COPY` handle the load of a typical Kenyan fleet; positions can move to TimescaleDB later without API changes.
- **LISTEN/NOTIFY rather than Redis**: no extra infrastructure for fan-out across replicas.
