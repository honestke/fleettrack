package pgstore

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/honestke/fleettrack/internal/hub"
)

// liveChannel is the PostgreSQL NOTIFY channel live events travel on.
const liveChannel = "fleettrack_live"

// Notifier publishes live events through PostgreSQL so that every fleetd
// replica, not only the one that received a report, can push them to its
// WebSocket clients. Run Relay on every replica.
type Notifier struct {
	store *Store
	log   *slog.Logger
}

func (s *Store) Notifier(log *slog.Logger) *Notifier { return &Notifier{store: s, log: log} }

// Publish sends the event with pg_notify. Payloads are small (one position or
// alert); NOTIFY's 8000-byte limit is far above them.
func (n *Notifier) Publish(orgID string, e hub.Event) {
	b, err := json.Marshal(hub.Envelope{OrgID: orgID, Event: e})
	if err != nil {
		n.log.Error("live event marshal", "err", err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := n.store.db.Exec(ctx, "SELECT pg_notify($1, $2)", liveChannel, string(b)); err != nil {
		n.log.Warn("live event notify failed", "err", err)
	}
}

// Relay listens for live events and hands them to the local hub until ctx
// ends, reconnecting after errors.
func (n *Notifier) Relay(ctx context.Context, h *hub.Hub) {
	backoff := time.Second
	for ctx.Err() == nil {
		err := n.listen(ctx, h)
		if ctx.Err() != nil {
			return
		}
		n.log.Warn("live relay disconnected; retrying", "err", err, "in", backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

func (n *Notifier) listen(ctx context.Context, h *hub.Hub) error {
	conn, err := n.store.db.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "LISTEN "+liveChannel); err != nil {
		return err
	}
	// Do not hand a connection that is still LISTENing back to the pool.
	defer conn.Exec(context.Background(), "UNLISTEN *") //nolint:errcheck
	for {
		msg, err := conn.Conn().WaitForNotification(ctx)
		if err != nil {
			return err
		}
		var env struct {
			OrgID string `json:"orgId"`
			Event struct {
				Type string          `json:"type"`
				Data json.RawMessage `json:"data"`
			} `json:"event"`
		}
		if err := json.Unmarshal([]byte(msg.Payload), &env); err != nil || env.OrgID == "" {
			n.log.Warn("bad live payload", "err", err)
			continue
		}
		h.Publish(env.OrgID, hub.Event{Type: env.Event.Type, Data: env.Event.Data})
	}
}
