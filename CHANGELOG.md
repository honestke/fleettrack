# Changelog

## 0.1.0 – 2026-12-20

First release.

- Live map dashboard with vehicles, open alerts and acknowledgement.
- Signed HTTPS ingest and an embedded MQTT broker with per-device auth and ACLs.
- Overspeed, geofence enter/exit, offline and tamper (spoofing) alerts.
- Route history, daily distance report and "vehicles near a point".
- Multi-tenant organisations with scoped, revocable API tokens.
- PostgreSQL + PostGIS store with embedded migrations; in-memory store for development.
- Live fan-out across replicas through PostgreSQL LISTEN/NOTIFY.
- Distroless image, docker compose stack with a simulator, Kubernetes manifests.
