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
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"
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
	// Environment labels this machine; "" means none. EnvironmentSource names
	// the layer that set it: flag, env, config, hostname, or none.
	Environment       string
	EnvironmentSource string
}

// Overrides carries raw flag text; "" means unset.
type Overrides struct{ Server, Rig, Interval, Store, StoreFile, Environment string }

// Seams for the default label; tests replace them (Hostname is exported for cmd tests).
var (
	goos     = runtime.GOOS
	Hostname = os.Hostname
	scutilFn = func() (string, error) {
		out, err := exec.Command("/usr/sbin/scutil", "--get", "LocalHostName").Output()
		return string(out), err
	}
)

// ForceHostnameOnly makes the default label come from Hostname alone (skipping
// the macOS scutil lookup) and returns a func that restores the previous state.
// For cmd tests, which cannot reach the unexported seams.
func ForceHostnameOnly() (restore func()) {
	old := goos
	goos = "linux"
	return func() { goos = old }
}

// ValidEnvironment applies the server's source.environment rule.
func ValidEnvironment(s string) error {
	switch {
	case s == "":
		return errors.New("must not be empty")
	case len(s) > 128:
		return errors.New("is over 128 bytes")
	case strings.ContainsRune(s, 0) || !utf8.ValidString(s):
		return errors.New("holds NUL or invalid UTF-8")
	}
	return nil
}

// defaultEnvironment is the machine's short name, or "" when it has none.
func defaultEnvironment() string {
	if goos == "darwin" {
		if out, err := scutilFn(); err == nil {
			if n := strings.TrimSpace(out); ValidEnvironment(n) == nil {
				return n
			}
		}
	}
	h, err := Hostname()
	if err != nil {
		return ""
	}
	h, _, _ = strings.Cut(h, ".")
	if ValidEnvironment(h) != nil {
		return ""
	}
	return h
}

const (
	minInterval = 200 * time.Millisecond
	maxInterval = time.Hour
	minBytes    = 64 << 10
	maxBytes    = 8 << 20
	maxEvents   = 1000
)

// ErrServerNotSet is returned (wrapped) by Load when no layer sets a server.
var ErrServerNotSet = errors.New("server: not set")

// ErrBadEnvironment is wrapped by every refusal of an explicit environment label.
var ErrBadEnvironment = errors.New("invalid environment")

// statFn is the stat seam refuseInRepo's ancestor walk uses; tests replace it.
var statFn = os.Stat

// fileMembers are the documented member names; matching is case-sensitive.
var fileMembers = map[string]bool{"server": true, "rig": true, "interval": true, "store": true, "storeFile": true, "maxEvents": true, "maxBytes": true, "environment": true, "team": true, "clones": true}

type fileConfig struct {
	Server    *string `json:"server"`
	Rig       *string `json:"rig"`
	Interval  *string `json:"interval"`
	Store     *string `json:"store"`
	StoreFile *string `json:"storeFile"`
	MaxEvents *int    `json:"maxEvents"`
	MaxBytes  *int    `json:"maxBytes"`

	Environment *string `json:"environment"`

	// Written by the relay commands (see Saved); Load only accepts them.
	Team   *string          `json:"team"`
	Clones map[string]Clone `json:"clones"`
}

// DefaultPath is <UserConfigDir>/rig-relay/config.json.
func DefaultPath() (string, error) {
	d, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("locate user config dir: %w", err)
	}
	return filepath.Join(d, "rig-relay", "config.json"), nil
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
	var fileInterval, fileEnv *string
	if path != "" {
		if err := refuseInRepo(path, repoRoot); err != nil {
			return Config{}, err
		}
		fi, fe, err := applyFile(&c, path)
		if err != nil {
			return Config{}, err
		}
		fileInterval, fileEnv = fi, fe
	}
	env := func(k string, dst *string) {
		if v := getenv(k); v != "" {
			*dst = v
		}
	}
	interval, envLabel := "", ""
	env("RIGHQ_RELAY_ENVIRONMENT", &envLabel)
	env("RIGHQ_RELAY_SERVER", &c.Server)
	env("RIGHQ_RELAY_RIG", &c.Rig)
	env("RIGHQ_RELAY_STORE", &c.Store)
	env("RIGHQ_RELAY_STORE_FILE", &c.StoreFile)
	env("RIGHQ_RELAY_INTERVAL", &interval)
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
	// Only the winning layer's interval is parsed: a losing layer never fails the load.
	switch {
	case o.Interval != "":
		d, err := time.ParseDuration(o.Interval)
		if err != nil {
			return Config{}, errors.New("--interval (interval): not a valid duration")
		}
		c.Interval = d
	case interval != "":
		d, err := time.ParseDuration(interval)
		if err != nil {
			return Config{}, errors.New("RIGHQ_RELAY_INTERVAL (interval): not a valid duration")
		}
		c.Interval = d
	case fileInterval != nil:
		d, err := time.ParseDuration(*fileInterval)
		if err != nil {
			return Config{}, fmt.Errorf("parse config %s: interval: not a valid duration", path)
		}
		c.Interval = d
	}

	explicit, src, layer := "", "", ""
	switch {
	case o.Environment != "":
		explicit, src, layer = o.Environment, "flag", "--environment (environment)"
	case envLabel != "":
		explicit, src, layer = envLabel, "env", "RIGHQ_RELAY_ENVIRONMENT (environment)"
	case fileEnv != nil:
		explicit, src, layer = *fileEnv, "config", "parse config "+path+": environment"
	}
	if src != "" {
		if err := ValidEnvironment(explicit); err != nil {
			return Config{}, fmt.Errorf("%s: %w: %w", layer, err, ErrBadEnvironment)
		}
		c.Environment, c.EnvironmentSource = explicit, src
	} else if d := defaultEnvironment(); d != "" {
		c.Environment, c.EnvironmentSource = d, "hostname"
	} else {
		c.EnvironmentSource = "none"
	}

	if c.Server == "" {
		if path == "" {
			return Config{}, fmt.Errorf("%w; give --server or RIGHQ_RELAY_SERVER", ErrServerNotSet)
		}
		return Config{}, fmt.Errorf("%w; give --server, RIGHQ_RELAY_SERVER or set \"server\" in %s", ErrServerNotSet, path)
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
	if c.StoreFile == "" && c.Store == "file" {
		return Config{}, errors.New("storeFile: no default location available; set --store-file or RIGHQ_RELAY_STORE_FILE")
	}
	if c.StoreFile != "" {
		if err := refuseInRepo(c.StoreFile, repoRoot); err != nil {
			return Config{}, fmt.Errorf("storeFile: %w", err)
		}
	}
	return c, nil
}

// applyFile layers the file onto c and returns its raw interval, parsed only if it wins.
func applyFile(c *Config, path string) (*string, *string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("read config %s: %w", path, err)
	}
	var f fileConfig
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return nil, nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, nil, fmt.Errorf("parse config %s: unexpected data after the first JSON value", path)
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(data, &members); err != nil {
		return nil, nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	for k := range members {
		if !fileMembers[k] {
			return nil, nil, fmt.Errorf("parse config %s: unknown member %q", path, k)
		}
	}
	if f.Rig != nil && *f.Rig == "" {
		return nil, nil, fmt.Errorf("parse config %s: rig: must not be empty", path)
	}
	if raw, ok := members["environment"]; ok && !utf8.Valid(raw) {
		return nil, nil, fmt.Errorf("parse config %s: environment: not valid UTF-8: %w", path, ErrBadEnvironment)
	}
	if f.Environment != nil && *f.Environment == "" {
		return nil, nil, fmt.Errorf("parse config %s: environment: must not be empty: %w", path, ErrBadEnvironment)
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
	return f.Interval, f.Environment, nil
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
	// Spelling can differ from the root's (case-insensitive volumes, aliases):
	// compare each existing ancestor with the root by identity.
	rootInfo, err := statFn(root)
	if err != nil {
		return nil
	}
	for a := p; ; a = filepath.Dir(a) {
		if info, err := statFn(a); err == nil && os.SameFile(rootInfo, info) {
			return fmt.Errorf("%s is inside the repository %s; refusing to read settings from it", path, root)
		}
		if filepath.Dir(a) == a {
			return nil
		}
	}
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
	host := u.Hostname()
	zone := ""
	if i := strings.Index(host, "%"); i >= 0 {
		host, zone = host[:i], host[i:]
	}
	host = strings.ToLower(host)
	if scheme == "http" && !loopback(host) {
		return "", errors.New("http is allowed only for localhost, 127.0.0.0/8 and ::1; use https")
	}
	hp := host
	if strings.Contains(host, ":") {
		hp = "[" + host + strings.ReplaceAll(zone, "%", "%25") + "]"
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
