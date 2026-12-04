package config

import (
	"encoding/base64"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/vutratenko/shturval-alert-wall/internal/discovery"
	"github.com/vutratenko/shturval-alert-wall/internal/mood"
)

type AuthConfig struct {
	Enabled        bool
	RedirectURL    string
	OIDCClientName string
	Namespace      string
	SessionTTL     time.Duration
	CookieSecret   []byte
}

type Config struct {
	ShturvalRBAC         bool
	PermissionsNamespace string
	ScopeNamespaces      []string
	HTTPBind             string
	PollInterval         time.Duration
	GroupWindow          time.Duration
	SourceMode           string
	VMSelectURL          string
	RunbookBaseURL       string
	FakeAlertsPath       string
	StaticSources        []discovery.StaticEndpoint
	Mood                 mood.Thresholds
	DiscoveryEvery       time.Duration
	PollTimeout          time.Duration
	DiscoveryEnabled     bool
	Auth                 AuthConfig
	PushStorePath        string
	PushSubject          string
	SilenceEnabled       bool
}

func Load() Config {
	cfg := Config{
		ShturvalRBAC:         env("SHTURVAL_RBAC_ENABLED", "false") == "true",
		PermissionsNamespace: env("SHTURVAL_PERMISSIONS_NAMESPACE", "shturval-backend"),
		HTTPBind:             env("HTTP_BIND_ADDRESS", ":8080"),
		PollInterval:         durationEnv("POLL_INTERVAL", time.Second),
		GroupWindow:          durationEnv("GROUP_WINDOW", 15*time.Minute),
		SourceMode:           strings.ToLower(env("SOURCE_MODE", "alertmanager")),
		VMSelectURL:          env("VMSELECT_URL", ""),
		RunbookBaseURL:       env("RUNBOOK_BASE_URL", ""),
		FakeAlertsPath:       env("FAKE_ALERTS_PATH", ""),
		DiscoveryEvery:       durationEnv("DISCOVERY_INTERVAL", 60*time.Second),
		PollTimeout:          durationEnv("POLL_TIMEOUT", 5*time.Second),
		DiscoveryEnabled:     env("DISCOVERY_ENABLED", "true") == "true",
		Mood:                 mood.DefaultThresholds(),
		Auth: AuthConfig{
			Enabled:        env("AUTH_ENABLED", "false") == "true",
			RedirectURL:    env("AUTH_REDIRECT_URL", ""),
			OIDCClientName: env("AUTH_OIDC_CLIENT_NAME", "shturval-alert-wall-oidc"),
			Namespace:      env("POD_NAMESPACE", "shturval-alert-wall"),
			SessionTTL:     durationEnv("AUTH_SESSION_TTL", 24*time.Hour),
		},
		PushStorePath:  env("PUSH_STORE_PATH", ""),
		PushSubject:    env("PUSH_SUBJECT", "mailto:alerts@sion2k.ru"),
		SilenceEnabled: env("SILENCE_ENABLED", "false") == "true",
	}
	for _, ns := range strings.Split(os.Getenv("SHTURVAL_SCOPE_NAMESPACES"), ",") {
		if ns = strings.TrimSpace(ns); ns != "" {
			cfg.ScopeNamespaces = append(cfg.ScopeNamespaces, ns)
		}
	}
	if b64 := env("AUTH_COOKIE_SECRET", ""); b64 != "" {
		if b, err := base64.StdEncoding.DecodeString(b64); err == nil {
			cfg.Auth.CookieSecret = b
		}
	}
	if v := env("MOOD_MAX_WARNING_CALM", ""); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.Mood.MaxWarningForCalm = n
		}
	}
	if v := env("MOOD_MIN_CRITICAL_PANIC", ""); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.Mood.MinCriticalPanic = n
		}
	}
	if v := env("MOOD_MIN_WARNING_PANIC", ""); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.Mood.MinWarningPanic = n
		}
	}
	if raw := env("STATIC_SOURCES", ""); raw != "" {
		for _, part := range strings.Split(raw, ";") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			kv := strings.SplitN(part, "=", 2)
			if len(kv) == 2 {
				cfg.StaticSources = append(cfg.StaticSources, discovery.StaticEndpoint{Cluster: kv[0], URL: kv[1]})
			}
		}
	}
	return cfg
}

// SilenceAllowed is true for Alertmanager and fake when OIDC or SILENCE_ENABLED is on.
func (c Config) SilenceAllowed() bool {
	if c.SourceMode == "vmselect" {
		return false
	}
	return c.Auth.Enabled || c.SilenceEnabled
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func durationEnv(k string, def time.Duration) time.Duration {
	if v := os.Getenv(k); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}
