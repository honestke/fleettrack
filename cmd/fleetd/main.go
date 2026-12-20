// Command fleetd is the FleetTrack server: REST API, device ingest over HTTP
// and MQTT, the live WebSocket feed and the dashboard.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/honestke/fleettrack/internal/api"
	"github.com/honestke/fleettrack/internal/config"
	"github.com/honestke/fleettrack/internal/engine"
	"github.com/honestke/fleettrack/internal/fleet"
	"github.com/honestke/fleettrack/internal/hub"
	"github.com/honestke/fleettrack/internal/memstore"
	"github.com/honestke/fleettrack/internal/mqttingest"
	"github.com/honestke/fleettrack/internal/pgstore"
	"github.com/honestke/fleettrack/internal/secure"
	"github.com/honestke/fleettrack/web"
)

func main() {
	if err := run(); err != nil {
		slog.Error("fleetd stopped", "err", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	level := slog.LevelInfo
	_ = level.UnmarshalText([]byte(cfg.LogLevel))
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level}))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	keys, err := secure.ParseKeys(cfg.EncryptionKeys)
	if err != nil {
		return err
	}
	// The first key listed encrypts new secrets; the others only decrypt.
	current := firstKeyID(cfg.EncryptionKeys)
	sealer, err := secure.NewSealer(keys, current)
	if err != nil {
		return err
	}

	h := hub.New()
	var publisher engine.Publisher = h
	var store fleet.Store
	if cfg.DatabaseURL == "" {
		log.Warn("no DATABASE_URL: using the in-memory store; data is lost on restart")
		store = memstore.New()
	} else {
		pg, err := pgstore.Open(ctx, cfg.DatabaseURL)
		if err != nil {
			return err
		}
		defer pg.Close()
		if err := pg.Migrate(ctx); err != nil {
			return err
		}
		store = pg
		// Live events go through PostgreSQL so every replica's dashboards see them.
		notifier := pg.Notifier(log)
		publisher = notifier
		go notifier.Relay(ctx, h)
	}

	engCfg := engine.DefaultConfig()
	engCfg.OfflineAfter = cfg.OfflineAfter
	eng := engine.New(store, publisher, engCfg, nil, log)
	go eng.RunOfflineChecks(ctx, time.Minute)

	srv := api.New(api.Deps{
		Store: store, Engine: eng, Hub: h, Sealer: sealer, Log: log,
		BootstrapToken: cfg.BootstrapToken, Dashboard: web.Dashboard(),
	})
	httpServer := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}

	errs := make(chan error, 2)
	go func() {
		log.Info("http listening", "addr", cfg.HTTPAddr)
		if err := httpServer.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			errs <- err
		}
	}()

	var broker *mqttingest.Server
	if cfg.MQTTAddr != "" {
		broker, err = mqttingest.New(cfg.MQTTAddr, srv.DeviceSecret, eng, log)
		if err != nil {
			return err
		}
		go func() {
			log.Info("mqtt listening", "addr", cfg.MQTTAddr)
			if err := broker.Start(); err != nil {
				errs <- err
			}
		}()
	}

	select {
	case <-ctx.Done():
		log.Info("shutting down")
	case err := <-errs:
		return err
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if broker != nil {
		_ = broker.Close()
	}
	return httpServer.Shutdown(shutdown)
}

func firstKeyID(spec string) string {
	first, _, _ := strings.Cut(spec, ",")
	id, _, _ := strings.Cut(first, ":")
	return strings.TrimSpace(id)
}
