// Package config reads FleetTrack's settings from the environment.
package config

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	Env            string // "production" or "development"
	HTTPAddr       string
	MQTTAddr       string // empty disables the MQTT listener
	DatabaseURL    string // empty uses the in-memory store (development only)
	EncryptionKeys string // "id:base64key,..."; the first key encrypts new secrets
	BootstrapToken string
	OfflineAfter   time.Duration
	LogLevel       string
}

func Load() (Config, error) {
	c := Config{
		Env:            get("FLEET_ENV", "development"),
		HTTPAddr:       get("FLEET_HTTP_ADDR", ":8080"),
		MQTTAddr:       get("FLEET_MQTT_ADDR", ":1883"),
		DatabaseURL:    os.Getenv("DATABASE_URL"),
		EncryptionKeys: os.Getenv("FLEET_ENCRYPTION_KEYS"),
		BootstrapToken: os.Getenv("FLEET_BOOTSTRAP_TOKEN"),
		LogLevel:       get("FLEET_LOG_LEVEL", "info"),
	}
	mins, err := strconv.Atoi(get("FLEET_OFFLINE_AFTER_MINUTES", "10"))
	if err != nil || mins < 1 || mins > 1440 {
		return c, errors.New("FLEET_OFFLINE_AFTER_MINUTES must be 1-1440")
	}
	c.OfflineAfter = time.Duration(mins) * time.Minute

	var problems []string
	if c.Env != "production" && c.Env != "development" {
		problems = append(problems, "FLEET_ENV must be production or development")
	}
	if c.EncryptionKeys == "" {
		problems = append(problems, "FLEET_ENCRYPTION_KEYS is required (see .env.example)")
	}
	if c.BootstrapToken != "" && len(c.BootstrapToken) < 32 {
		problems = append(problems, "FLEET_BOOTSTRAP_TOKEN must be at least 32 characters")
	}
	if c.Env == "production" && c.DatabaseURL == "" {
		problems = append(problems, "DATABASE_URL is required in production")
	}
	if len(problems) > 0 {
		return c, fmt.Errorf("configuration: %s", strings.Join(problems, "; "))
	}
	return c, nil
}

func get(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}
