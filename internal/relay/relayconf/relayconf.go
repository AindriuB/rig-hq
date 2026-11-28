// Package relayconf resolves the relay's settings from flags, environment and
// a per-user file. It never reads them from the repository.
package relayconf

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Config is the resolved relay configuration.
type Config struct {
	Server    string
	Rig       string
	Interval  time.Duration
	Store     string
	StoreFile string
	MaxEvents int
	MaxBytes  int
}

// Overrides carries raw flag text; "" means unset.
type Overrides struct{ Server, Rig, Interval, Store, StoreFile string }

const (
	minInterval = 200 * time.Millisecond
	maxInterval = time.Hour
	minBytes    = 64 << 10
	maxBytes    = 8 << 20
	maxEvents   = 1000
)

type fileConfig struct {
	Server    *string `json:"server"`
	Rig       *string `json:"rig"`
	Interval  *string `json:"interval"`
	Store     *string `json:"store"`
	StoreFile *string `json:"storeFile"`
	MaxEvents *int    `json:"maxEvents"`
	MaxBytes  *int    `json:"maxBytes"`
}

// DefaultPath is <UserConfigDir>/righq-relay/config.json.
func DefaultPath() (string, error) {
	d, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("locate user config dir: %w", err)
	}
	return filepath.Join(d, "righq-relay", "config.json"), nil
}

// Load resolves the configuration: o, then environment, then the file at path,
// then defaults. A file or store file inside repoRoot is refused.
func Load(path string, o Overrides, getenv func(string) string, repoRoot string) (Config, error) {
	c := Config{Rig: "rig", Interval: 2 * time.Second, Store: "keychain", MaxEvents: 1000, MaxBytes: 4 << 20}
	defPath, derr := DefaultPath()
	if derr == nil {
		c.StoreFile = filepath.Join(filepath.Dir(defPath), "credentials.json")
	}
	if path == "" {
		path = defPath
	}
	if path != "" {
		if err := refuseInRepo(path, repoRoot); err != nil {
			return Config{}, err
		}
		if err := applyFile(&c, path); err != nil {
			return Config{}, err
		}
	}
	env := func(k string, dst *string) {
		if v := getenv(k); v != "" {
			*dst = v
		}
	}
	interval := ""
	env("RIGHQ_RELAY_SERVER", &c.Server)
	env("RIGHQ_RELAY_RIG", &c.Rig)
	env("RIGHQ_RELAY_STORE", &c.Store)
	env("RIGHQ_RELAY_STORE_FILE", &c.StoreFile)
	env("RIGHQ_RELAY_INTERVAL", &interval)
	if interval != "" {
		d, err := time.ParseDuration(interval)
		if err != nil {
			return Config{}, errors.New("RIGHQ_RELAY_INTERVAL (interval): not a valid duration")
		}
		c.Interval = d
	}
	if o.Server != "" {
		c.Server = o.Server
	}
	if o.Rig != "" {
		c.Rig = o.Rig
	}
	if o.Store != "" {
		c.Store = o.Store
	}
	if o.StoreFile != "" {
		c.StoreFile = o.StoreFile
	}
	if o.Interval != "" {
		d, err := time.ParseDuration(o.Interval)
		if err != nil {
			return Config{}, errors.New("--interval (interval): not a valid duration")
		}
		c.Interval = d
	}

	if c.Server == "" {
		return Config{}, fmt.Errorf("server: not set; give --server, RIGHQ_RELAY_SERVER or set \"server\" in %s", path)
	}
	s, err := NormaliseServer(c.Server)
	if err != nil {
		return Config{}, fmt.Errorf("server: %w", err)
	}
	c.Server = s
	if c.Interval < minInterval || c.Interval > maxInterval {
		return Config{}, fmt.Errorf("interval: %s must be between %s and %s", c.Interval, minInterval, maxInterval)
	}
	if c.Store != "keychain" && c.Store != "file" {
		return Config{}, fmt.Errorf("store: %q must be keychain or file", c.Store)
	}
	if c.MaxEvents < 1 || c.MaxEvents > maxEvents {
		return Config{}, fmt.Errorf("maxEvents: %d must be between 1 and %d", c.MaxEvents, maxEvents)
	}
	if c.MaxBytes < minBytes || c.MaxBytes > maxBytes {
		return Config{}, fmt.Errorf("maxBytes: %d must be between %d and %d", c.MaxBytes, minBytes, maxBytes)
	}
	if c.StoreFile == "" {
		return Config{}, errors.New("storeFile: no default location available; set --store-file or RIGHQ_RELAY_STORE_FILE")
	}
	if err := refuseInRepo(c.StoreFile, repoRoot); err != nil {
		return Config{}, fmt.Errorf("storeFile: %w", err)
	}
	return c, nil
}

func applyFile(c *Config, path string) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read config %s: %w", path, err)
	}
	var f fileConfig
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return fmt.Errorf("parse config %s: %w", path, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return fmt.Errorf("parse config %s: unexpected data after the first JSON value", path)
	}
	if f.Server != nil {
		c.Server = *f.Server
	}
	if f.Rig != nil {
		c.Rig = *f.Rig
	}
	if f.Store != nil {
		c.Store = *f.Store
	}
	if f.StoreFile != nil {
		c.StoreFile = *f.StoreFile
	}
	if f.MaxEvents != nil {
		c.MaxEvents = *f.MaxEvents
	}
	if f.MaxBytes != nil {
		c.MaxBytes = *f.MaxBytes
	}
	if f.Interval != nil {
		d, err := time.ParseDuration(*f.Interval)
		if err != nil {
			return fmt.Errorf("parse config %s: interval: not a valid duration", path)
		}
		c.Interval = d
	}
	return nil
}

// resolve evaluates symlinks on p, or on its nearest existing ancestor.
func resolve(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	rest := ""
	cur := abs
	for {
		r, err := filepath.EvalSymlinks(cur)
		if err == nil {
			return filepath.Join(r, rest), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs, nil
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = parent
	}
}

func refuseInRepo(path, repoRoot string) error {
	if repoRoot == "" {
		return nil
	}
	root, err := resolve(repoRoot)
	if err != nil {
		return fmt.Errorf("resolve repo root %s: %w", repoRoot, err)
	}
	p, err := resolve(path)
	if err != nil {
		return fmt.Errorf("resolve %s: %w", path, err)
	}
	rel, err := filepath.Rel(root, p)
	if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("%s is inside the repository %s; refusing to read settings from it", path, root)
	}
	return nil
}

// NormaliseServer validates a server URL and returns scheme://host[:port][/path].
func NormaliseServer(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("not a valid URL")
	}
	scheme := strings.ToLower(u.Scheme)
	switch {
	case u.User != nil:
		return "", errors.New("URL must not contain userinfo")
	case scheme != "http" && scheme != "https":
		return "", fmt.Errorf("scheme %q not allowed; use https", u.Scheme)
	case u.Hostname() == "":
		return "", errors.New("URL has an empty host")
	case u.RawQuery != "" || u.ForceQuery:
		return "", errors.New("URL must not contain a query")
	case u.Fragment != "" || strings.Contains(raw, "#"):
		return "", errors.New("URL must not contain a fragment")
	}
	host := strings.ToLower(u.Hostname())
	if scheme == "http" && !loopback(host) {
		return "", errors.New("http is allowed only for localhost, 127.0.0.0/8 and ::1; use https")
	}
	hp := host
	if strings.Contains(host, ":") {
		hp = "[" + host + "]"
	}
	if p := u.Port(); p != "" {
		hp += ":" + p
	}
	return scheme + "://" + hp + strings.TrimSuffix(u.EscapedPath(), "/"), nil
}

func loopback(h string) bool {
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && (ip.Equal(net.IPv6loopback) || (ip.To4() != nil && ip.To4()[0] == 127))
}
