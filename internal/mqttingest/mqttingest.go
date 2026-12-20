// Package mqttingest runs an embedded MQTT broker that trackers publish to.
// It is the low-bandwidth path for GSM trackers: a device keeps one TCP
// connection open and publishes small JSON batches.
//
// Security model:
//   - username = device id, client id must equal it
//   - password = secure.MQTTPassword (time-limited HMAC; no reusable secret on the wire)
//   - a device may only publish to devices/{its id}/telemetry and may not subscribe
package mqttingest

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"time"

	mqtt "github.com/mochi-mqtt/server/v2"
	"github.com/mochi-mqtt/server/v2/listeners"
	"github.com/mochi-mqtt/server/v2/packets"

	"github.com/honestke/fleettrack/internal/engine"
	"github.com/honestke/fleettrack/internal/fleet"
	"github.com/honestke/fleettrack/internal/secure"
)

// SecretSource looks up an active device and its decrypted secret.
type SecretSource func(ctx context.Context, deviceID string) (fleet.Device, []byte, error)

func TelemetryTopic(deviceID string) string { return "devices/" + deviceID + "/telemetry" }

type hook struct {
	mqtt.HookBase
	secrets SecretSource
	engine  *engine.Engine
	log     *slog.Logger
	now     func() time.Time
}

func (h *hook) ID() string { return "fleettrack-device-auth" }

func (h *hook) Provides(b byte) bool {
	return bytes.Contains([]byte{mqtt.OnConnectAuthenticate, mqtt.OnACLCheck, mqtt.OnPublish}, []byte{b})
}

func (h *hook) OnConnectAuthenticate(cl *mqtt.Client, pk packets.Packet) bool {
	deviceID := string(pk.Connect.Username)
	if deviceID == "" || cl.ID != deviceID {
		h.log.Warn("mqtt connect refused", "reason", "client id must equal username", "remote", cl.Net.Remote)
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, secret, err := h.secrets(ctx, deviceID)
	if err != nil || !secure.VerifyMQTTPassword(secret, deviceID, string(pk.Connect.Password), h.now()) {
		h.log.Warn("mqtt connect refused", "device", deviceID, "remote", cl.Net.Remote)
		return false
	}
	return true
}

func (h *hook) OnACLCheck(cl *mqtt.Client, topic string, write bool) bool {
	return write && topic == TelemetryTopic(string(cl.Properties.Username))
}

func (h *hook) OnPublish(cl *mqtt.Client, pk packets.Packet) (packets.Packet, error) {
	deviceID := string(cl.Properties.Username)
	if !strings.HasPrefix(pk.TopicName, "devices/") || pk.TopicName != TelemetryTopic(deviceID) {
		return pk, packets.ErrRejectPacket
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// Look the device up again: it may have been revoked since it connected.
	dev, _, err := h.secrets(ctx, deviceID)
	if err != nil {
		h.log.Warn("mqtt publish from inactive device; disconnecting", "device", deviceID)
		cl.Stop(err)
		return pk, packets.ErrRejectPacket
	}
	var batch engine.Batch
	dec := json.NewDecoder(bytes.NewReader(pk.Payload))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&batch); err != nil {
		h.log.Warn("mqtt payload rejected", "device", deviceID, "err", err)
		return pk, packets.ErrRejectPacket
	}
	res, err := h.engine.Ingest(ctx, dev, batch)
	if err != nil {
		h.log.Warn("mqtt ingest failed", "device", deviceID, "err", err)
		return pk, packets.ErrRejectPacket
	}
	if res.Rejected > 0 {
		h.log.Info("mqtt fixes rejected", "device", deviceID, "rejected", res.Rejected, "reasons", res.Reasons)
	}
	// Telemetry is consumed here; there are no subscribers to forward it to.
	return pk, packets.ErrRejectPacket
}

// Server wraps the broker.
type Server struct{ broker *mqtt.Server }

func New(addr string, secrets SecretSource, eng *engine.Engine, log *slog.Logger) (*Server, error) {
	broker := mqtt.New(&mqtt.Options{
		InlineClient: false,
		Logger:       log.With("component", "mqtt"),
		Capabilities: &mqtt.Capabilities{
			MaximumPacketSize:            64 << 10,
			MaximumClientWritesPending:   64,
			MaximumSessionExpiryInterval: 3600,
			MaximumMessageExpiryInterval: 3600,
			ReceiveMaximum:               64,
			TopicAliasMaximum:            0,
			MaximumQos:                   1,
			RetainAvailable:              0,
			WildcardSubAvailable:         0,
			SubIDAvailable:               0,
			SharedSubAvailable:           0,
			MinimumProtocolVersion:       4,
		},
	})
	if err := broker.AddHook(&hook{secrets: secrets, engine: eng, log: log, now: time.Now}, nil); err != nil {
		return nil, err
	}
	if err := broker.AddListener(listeners.NewTCP(listeners.Config{ID: "tcp", Address: addr})); err != nil {
		return nil, err
	}
	return &Server{broker: broker}, nil
}

func (s *Server) Start() error { return s.broker.Serve() }

func (s *Server) Close() error { return s.broker.Close() }
