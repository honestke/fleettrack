# Security

## Reporting a vulnerability

Please report security problems privately via a GitHub security advisory on
this repository ("Report a vulnerability"), not in a public issue. Include
steps to reproduce. You will get a reply within 3 working days, and a fix or
mitigation plan within 14 days for confirmed issues.

## Supported versions

Only the latest release on `main` receives security fixes.

## Design summary

| Area | Control |
|---|---|
| Device authentication (HTTP) | HMAC-SHA256 over `device id \n unix time \n nonce \n sha256(body)`; ±5 min clock window; nonces stored and refused on reuse |
| Device authentication (MQTT) | Username = client id = device id; password = `unix.HMAC("mqtt\n"+id+"\n"+unix)`, valid ±5 min |
| Device authorisation (MQTT) | Publish only to `devices/{own id}/telemetry`; no subscribe, no wildcards, no retain; revocation checked on every publish |
| Device secrets at rest | AES-256-GCM, 96-bit random nonce, associated data = device id, key id prefix for rotation |
| Operator authentication | 256-bit random bearer tokens, SHA-256 hashed at rest, `ftk_` prefix, revocable |
| Authorisation | Scopes read < write < admin; a token cannot revoke itself; only the bootstrap token can create organisations (constant-time comparison) |
| Tenant isolation | Every store method takes the org id and filters on it; cross-tenant lookups return 404; covered by API and store conformance tests |
| WebSocket | Same-origin only; token in the first message (never in the URL or logs); 4 KiB read limit; 5 s to authenticate |
| Input | 64 KiB body limit; unknown JSON fields rejected; coordinates, speed, heading, timestamps and plates validated; batches of 1–500 fixes |
| Abuse | Token-bucket rate limits per API token and per device; HTTP read/header/idle timeouts; MQTT packet size and in-flight limits |
| Data integrity | Physically impossible jumps rejected and raised as tamper alerts; out-of-order fixes kept for history but never move a vehicle backwards |
| HTTP headers | CSP `default-src 'self'`, HSTS, `X-Frame-Options: DENY`, `nosniff`, `no-referrer`, `Cache-Control: no-store` on the API |
| Dashboard | No third-party scripts (Leaflet vendored); all data inserted with `textContent`; token in `sessionStorage`, cleared on sign-out or a 401 |
| Runtime | Distroless non-root image, read-only root filesystem, all capabilities dropped, seccomp RuntimeDefault, restricted Pod Security, default-deny NetworkPolicy |
| Supply chain | `govulncheck`, `staticcheck`, the race detector and manifest validation in CI; Dependabot for Go, Actions and Docker |

## Operating it safely

- Terminate TLS in front of both HTTP (Ingress) and MQTT (a TCP proxy or load balancer). MQTT passwords expire quickly, but telemetry is still location data about people.
- Keep `FLEET_ENCRYPTION_KEYS` and `FLEET_BOOTSTRAP_TOKEN` in a secret manager. To rotate the encryption key, put the new key first and keep the old one listed after it. New secrets use the new key and old ones still decrypt.
- Unset `FLEET_BOOTSTRAP_TOKEN` when you are not onboarding organisations.
- Give wallboards **read** tokens and dispatchers **write** tokens. Keep **admin** tokens few.
- Revoke a tracker as soon as it is reported stolen. HTTP and MQTT both refuse it immediately.
- Location history is personal data under Kenya's Data Protection Act 2019. Set a retention period and delete older rows from `positions` on a schedule.

See [docs/threat-model.md](docs/threat-model.md) for threats and how each is mitigated and tested.
