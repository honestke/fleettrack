# Device protocol

Each tracker gets a **device id** (`dev_…`) and a **secret** when it is
registered with `POST /v1/vehicles/{id}/devices`. The secret is shown once.
Store it in the tracker's configuration.

A report is a JSON batch of 1–500 fixes:

```json
{"points": [
  {"lat": -1.28412, "lon": 36.82301, "at": 1797768000000, "speedKmh": 42.5, "heading": 87, "ignition": true}
]}
```

`at` is the GPS fix time in Unix **milliseconds**. Send buffered fixes after
losing signal: older fixes go into history without moving the vehicle back.

## HTTPS

`POST /v1/ingest` with these headers:

| Header | Value |
|---|---|
| `X-Device-Id` | the device id |
| `X-Timestamp` | current Unix time in **seconds** |
| `X-Nonce` | 16–64 random characters, never reused |
| `X-Signature` | lowercase hex `HMAC-SHA256(secret, signing string)` |

The signing string is four lines joined with `\n`:

```
<device id>
<timestamp>
<nonce>
<lowercase hex SHA-256 of the exact body bytes>
```

On success the reply is `202` with `{"accepted": n, "rejected": m, "reasons": [...]}`.
Any authentication problem returns `401 {"error":"signature rejected"}`.

Example in shell:

```bash
body='{"points":[{"lat":-1.2841,"lon":36.823,"at":'$(date +%s000)',"speedKmh":30}]}'
ts=$(date +%s); nonce=$(openssl rand -hex 12)
hash=$(printf '%s' "$body" | sha256sum | cut -d' ' -f1)
sig=$(printf '%s\n%s\n%s\n%s' "$DEVICE_ID" "$ts" "$nonce" "$hash" | openssl dgst -sha256 -hmac "$SECRET" | awk '{print $NF}')
curl -X POST https://fleet.example.com/v1/ingest -H "X-Device-Id: $DEVICE_ID" -H "X-Timestamp: $ts" \
  -H "X-Nonce: $nonce" -H "X-Signature: $sig" -d "$body"
```

## MQTT (3.1.1 or 5)

| Field | Value |
|---|---|
| Client id | the device id |
| Username | the device id |
| Password | `<unix seconds>.<hex HMAC-SHA256(secret, "mqtt\n" + device id + "\n" + unix seconds)>` |
| Topic | `devices/<device id>/telemetry` (publish only, QoS 0 or 1) |
| Payload | the same JSON batch |

The password is valid for ±5 minutes. Compute a fresh one on every
(re)connect. Publishing anywhere else, subscribing, and retained messages are
refused.
