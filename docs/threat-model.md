# Threat model

**Assets:** live and historical vehicle locations (and so the movements of
drivers and passengers); alert integrity, since owners act on overspeed and
geofence alerts; device secrets; API tokens; availability during operating
hours.

**Actors:** an outsider on the internet; a stolen or cloned tracker; a
malicious or curious tenant; a driver who wants to hide where the vehicle
went; someone holding a database backup.

## Threats (STRIDE)

| # | Threat | Category | Mitigation | Test |
|---|---|---|---|---|
| T1 | Forged telemetry from someone who knows a device id | Spoofing | HMAC signature over id, time, nonce and body hash | `TestSignedIngest/wrong_secret` |
| T2 | Captured request replayed later | Spoofing | Nonce stored until expiry; timestamp ±5 min | `TestSignedIngest/replayed_nonce`, `stale_timestamp` |
| T3 | Body altered in transit (for example the speed lowered) | Tampering | Body SHA-256 is part of the signed string | `TestSignedIngest/tampered_body` |
| T4 | Device ids guessed by probing for different errors | Information disclosure | Unknown device, bad signature, replay and stale time all return the same 401 | `TestSignedIngest/unknown_device_answers_like_a_bad_signature` |
| T5 | Stolen tracker keeps reporting | Spoofing | Device revocation, checked on every HTTP request and MQTT publish | `TestSignedIngest/revoked_device` |
| T6 | Database dump used to forge telemetry | Information disclosure | Device secrets sealed with AES-256-GCM; the key lives outside the database | `TestSealRoundTrip`, `TestKeyRotation` |
| T7 | Sealed secret copied onto another device row | Tampering | Device id is the AEAD associated data | `TestSealIsBoundToContext`, `TestSealDetectsTampering` |
| T8 | GPS spoofer or jammer makes a vehicle "teleport" | Tampering | Implied speed > 250 km/h rejected and raised as a tamper alert | `TestDetectsSpoofedJump` |
| T9 | Driver backdates fixes to rewrite the route | Repudiation | Late fixes kept in history but never move the vehicle; future timestamps refused; server `received_at` recorded | `TestOutOfOrderFixes…`, `TestRejectsInvalidFixes` |
| T10 | Tenant reads or changes another tenant's data | Elevation of privilege | Org id on every query; 404 across tenants | `TestTenantIsolation`, `storetest` cross-org cases |
| T11 | Read-only token used to change data or mint admin tokens | Elevation of privilege | Ranked scopes checked per route | `TestScopes` |
| T12 | Leaked API token | Spoofing | Hashed at rest, revocable, `ftk_` prefix for scanners | `TestRevokedTokenStopsWorking` |
| T13 | Token leaks through URLs or logs on the WebSocket | Information disclosure | Token sent as the first message, never in the query string | `TestLiveFeed` |
| T14 | Live feed leaks positions across tenants | Information disclosure | Hub keyed by org; relay envelopes carry the org id | `TestLiveFeed/receives_only…`, `TestPublishesLiveEventsToTheOrgOnly` |
| T15 | MQTT device publishes as another device or subscribes to everyone | Spoofing / disclosure | Client id = username; ACL allows only its own topic; subscribe and wildcards off | `TestAuthenticate`, `TestACL` |
| T16 | Stored XSS through plate, geofence or alert text | Tampering | Plate whitelist; dashboard uses `textContent` only; strict CSP | `TestValidation` |
| T17 | Clickjacking the dashboard | Tampering | `frame-ancestors 'none'`, `X-Frame-Options: DENY` | `TestHealthAndSecurityHeaders` |
| T18 | Flooding ingest or the API | Denial of service | Rate limits per device and per token; 64 KiB bodies; batches ≤ 500; HTTP timeouts; MQTT packet limits | `TestSignedIngest/oversized_body`, `TestRejectsEmptyAndHugeBatches` |
| T19 | A slow WebSocket client stalls ingestion | Denial of service | Bounded per-subscriber buffers; slow subscribers drop events | `hub.Publish` (non-blocking) |
| T20 | Container breakout or lateral movement | Elevation of privilege | Distroless non-root, read-only root filesystem, no capabilities, restricted PSS, default-deny egress | Manifests validated in CI |
| T21 | Vulnerable dependency | Tampering | `govulncheck` in CI, Dependabot | CI |

## Out of scope / residual risk

- **A physically compromised tracker** can still report false positions that are physically plausible. The spoofing check catches only impossible jumps.
- **MQTT without TLS** exposes payloads in transit, though not reusable credentials. Deployments must terminate TLS in front of it.
- **Rate limiting is per replica.** For hard global limits, add a limit at the ingress (example annotation included).
