// Package config loads rig-hq settings from an optional JSON file and the environment.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"time"
)

type OIDC struct {
	Issuer    string   `json:"issuer"`
	Audiences []string `json:"audiences"`
	ClientIDs []string `json:"client_ids"`
}

type Auth struct {
	Mode string `json:"mode"`
	OIDC OIDC   `json:"oidc"`
}

type Log struct {
	Level string `json:"level"`
}

type Config struct {
	Listen          string        `json:"listen"`
	PublicURL       string        `json:"public_url"`
	UIURL           string        `json:"ui_url"`
	DatabaseURL     string        `json:"database_url"`
	Auth            Auth          `json:"auth"`
	Log             Log           `json:"log"`
	FinalStates     FinalStates   `json:"final_states"`
	ShutdownTimeout time.Duration `json:"-"`
}

type fileConfig struct {
	Config
	ShutdownTimeout *string `json:"shutdown_timeout"`
}

// Load reads path (empty means none), applies env overrides and validates.
// No error it returns contains the database_url value.
func Load(path string, getenv func(string) string) (Config, error) {
	c := Config{
		Listen:          ":8080",
		Auth:            Auth{Mode: "builtin"},
		Log:             Log{Level: "info"},
		ShutdownTimeout: 15 * time.Second,
	}
	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return Config{}, fmt.Errorf("read config: %w", err)
		}
		f := fileConfig{Config: c}
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&f); err != nil {
			// Decode errors name keys and offsets, never values.
			return Config{}, fmt.Errorf("parse config: %w", err)
		}
		if _, err := dec.Token(); err != io.EOF {
			return Config{}, fmt.Errorf("parse config %s: trailing data after the first JSON value", path)
		}
		c = f.Config
		if f.ShutdownTimeout != nil {
			d, err := time.ParseDuration(*f.ShutdownTimeout)
			if err != nil {
				return Config{}, errors.New("shutdown_timeout: not a valid duration")
			}
			c.ShutdownTimeout = d
		}
	}
	setStr := func(dst *string, key string) {
		if v := getenv(key); v != "" {
			*dst = v
		}
	}
	setList := func(dst *[]string, key string) {
		if v := getenv(key); v != "" {
			*dst = splitList(v)
		}
	}
	setStr(&c.Listen, "RIGHQ_LISTEN")
	setStr(&c.DatabaseURL, "RIGHQ_DATABASE_URL")
	setStr(&c.PublicURL, "RIGHQ_PUBLIC_URL")
	setStr(&c.UIURL, "RIGHQ_UI_URL")
	setStr(&c.Auth.Mode, "RIGHQ_AUTH_MODE")
	setStr(&c.Auth.OIDC.Issuer, "RIGHQ_OIDC_ISSUER")
	setList(&c.Auth.OIDC.Audiences, "RIGHQ_OIDC_AUDIENCES")
	setList(&c.Auth.OIDC.ClientIDs, "RIGHQ_OIDC_CLIENT_IDS")
	setStr(&c.Log.Level, "RIGHQ_LOG_LEVEL")
	if v := getenv("RIGHQ_FINAL_STATES"); v != "" {
		l := splitList(v)
		if err := checkFinalList(l, "RIGHQ_FINAL_STATES"); err != nil {
			return Config{}, err
		}
		c.FinalStates.Default = l
	}
	if v := getenv("RIGHQ_SHUTDOWN_TIMEOUT"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return Config{}, errors.New("RIGHQ_SHUTDOWN_TIMEOUT: not a valid duration")
		}
		c.ShutdownTimeout = d
	}
	if err := c.validate(); err != nil {
		return Config{}, err
	}
	return c, nil
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func (c Config) validate() error {
	switch c.Log.Level {
	case "debug", "info", "warn", "error":
	default:
		return fmt.Errorf("log.level: %q must be debug, info, warn or error", c.Log.Level)
	}
	switch c.Auth.Mode {
	case "builtin":
	case "oidc":
		if c.Auth.OIDC.Issuer == "" {
			return errors.New("auth.oidc.issuer: required in oidc mode")
		}
		if err := checkIssuer(c.Auth.OIDC.Issuer); err != nil {
			return err
		}
		if len(c.Auth.OIDC.Audiences) == 0 {
			return errors.New("auth.oidc.audiences: at least one required in oidc mode")
		}
	default:
		return fmt.Errorf("auth.mode: %q must be builtin or oidc", c.Auth.Mode)
	}
	if err := checkHTTPURL(c.PublicURL, "public_url (RIGHQ_PUBLIC_URL)"); err != nil {
		return err
	}
	if err := checkHTTPURL(c.UIURL, "ui_url (RIGHQ_UI_URL)"); err != nil {
		return err
	}
	if c.ShutdownTimeout <= 0 {
		return errors.New("shutdown_timeout: must be positive")
	}
	return nil
}

func checkIssuer(s string) error {
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return errors.New("auth.oidc.issuer: not a valid URL")
	}
	switch u.Scheme {
	case "https":
	case "http":
		switch h := u.Hostname(); h {
		case "localhost", "127.0.0.1", "::1":
		default:
			return errors.New("auth.oidc.issuer: http is only allowed for a loopback host")
		}
	default:
		return errors.New("auth.oidc.issuer: scheme must be https")
	}
	return nil
}

// IsHTTPURL reports whether s is an absolute http(s) URL with a host and no
// query or fragment.
func IsHTTPURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && u.Host != "" && (u.Scheme == "http" || u.Scheme == "https") &&
		u.RawQuery == "" && !u.ForceQuery && u.Fragment == "" && !strings.Contains(s, "#")
}

// checkHTTPURL accepts empty, or an absolute http(s) URL with a host and no
// query or fragment. The error never echoes the value.
func checkHTTPURL(s, name string) error {
	if s == "" {
		return nil
	}
	if !IsHTTPURL(s) {
		return fmt.Errorf("%s: must be an absolute http or https URL with no query or fragment", name)
	}
	return nil
}
