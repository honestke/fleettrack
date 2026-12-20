package pgstore_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/honestke/fleettrack/internal/hub"
	"github.com/honestke/fleettrack/internal/pgstore"
	"github.com/honestke/fleettrack/internal/storetest"
)

// Set TEST_DATABASE_URL to a PostGIS database to run this (CI does).
func TestConformance(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	store, err := pgstore.Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx); err != nil { // migrations must be idempotent
		t.Fatal(err)
	}
	storetest.Run(t, store)
}

// Live events published on one "replica" reach subscribers on another.
func TestNotifierRelay(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	a, err := pgstore.Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := pgstore.Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := hub.New()
	events, stop := h.Subscribe("org-relay")
	defer stop()
	go b.Notifier(log).Relay(ctx, h)

	// Keep publishing until the listener is up: LISTEN starts asynchronously.
	for {
		a.Notifier(log).Publish("org-relay", hub.Event{Type: "position", Data: map[string]float64{"lat": -1.28}})
		select {
		case e := <-events:
			if e.Type != "position" || !strings.Contains(string(e.Data.(json.RawMessage)), "-1.28") {
				t.Fatalf("event = %+v", e)
			}
			return
		case <-time.After(200 * time.Millisecond):
		case <-ctx.Done():
			t.Fatal("no event relayed")
		}
	}
}
