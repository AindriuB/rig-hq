package relayconf

import (
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func write(t *testing.T, dir, body string) string {
	t.Helper()
	p := filepath.Join(dir, "config.json")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPrecedencePerField(t *testing.T) {
	repo, dir := t.TempDir(), t.TempDir()
	p := write(t, dir, `{"server":"https://file.example","rig":"file-rig","interval":"3s","store":"file","storeFile":"`+filepath.Join(dir, "f.json")+`"}`)
	e := env(map[string]string{"RIGHQ_RELAY_SERVER": "https://env.example", "RIGHQ_RELAY_RIG": "env-rig", "RIGHQ_RELAY_INTERVAL": "4s", "RIGHQ_RELAY_STORE": "keychain", "RIGHQ_RELAY_STORE_FILE": filepath.Join(dir, "e.json")})
	o := Overrides{Server: "https://flag.example", Rig: "flag-rig", Interval: "5s", Store: "file", StoreFile: filepath.Join(dir, "g.json")}

	c, err := Load(p, o, e, repo)
	if err != nil || c.Server != "https://flag.example" || c.Rig != "flag-rig" || c.Interval != 5*time.Second || c.Store != "file" || !strings.HasSuffix(c.StoreFile, "g.json") {
		t.Fatalf("flags: %+v %v", c, err)
	}
	c, err = Load(p, Overrides{}, e, repo)
	if err != nil || c.Server != "https://env.example" || c.Rig != "env-rig" || c.Interval != 4*time.Second || c.Store != "keychain" || !strings.HasSuffix(c.StoreFile, "e.json") {
		t.Fatalf("env: %+v %v", c, err)
	}
	c, err = Load(p, Overrides{}, env(nil), repo)
	if err != nil || c.Server != "https://file.example" || c.Rig != "file-rig" || c.Interval != 3*time.Second || c.Store != "file" || !strings.HasSuffix(c.StoreFile, "f.json") {
		t.Fatalf("file: %+v %v", c, err)
	}
	c, err = Load(filepath.Join(dir, "none.json"), Overrides{Server: "https://x.example"}, env(nil), repo)
	if err != nil || c.Rig != "rig" || c.Interval != 2*time.Second || c.Store != "keychain" || c.MaxEvents != 1000 || c.MaxBytes != 4<<20 {
		t.Fatalf("defaults: %+v %v", c, err)
	}
	ucd, uerr := os.UserConfigDir()
	if uerr != nil {
		t.Fatal(uerr)
	}
	if want := filepath.Join(ucd, "rig-relay", "credentials.json"); c.StoreFile != want {
		t.Fatalf("default StoreFile = %q, want %q", c.StoreFile, want)
	}
}

func TestFileMaxima(t *testing.T) {
	dir := t.TempDir()
	p := write(t, dir, `{"server":"https://a.example","maxEvents":10,"maxBytes":100000}`)
	c, err := Load(p, Overrides{}, env(nil), t.TempDir())
	if err != nil || c.MaxEvents != 10 || c.MaxBytes != 100000 {
		t.Fatalf("%+v %v", c, err)
	}
}

func TestConfigInsideRepoRefused(t *testing.T) {
	repo := t.TempDir()
	p := write(t, repo, `{"server":"https://a.example"}`)
	if _, err := Load(p, Overrides{}, env(nil), repo); err == nil || !strings.Contains(err.Error(), p) {
		t.Fatalf("got %v", err)
	}
}

func TestConfigSymlinkIntoRepoRefused(t *testing.T) {
	repo, dir := t.TempDir(), t.TempDir()
	write(t, repo, `{"server":"https://a.example"}`)
	link := filepath.Join(dir, "config.json")
	if err := os.Symlink(filepath.Join(repo, "config.json"), link); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(link, Overrides{}, env(nil), repo); err == nil {
		t.Fatal("want refusal")
	}
}

func TestMissingConfigInRepoRefused(t *testing.T) {
	repo := t.TempDir()
	if _, err := Load(filepath.Join(repo, "sub", "config.json"), Overrides{Server: "https://a.example"}, env(nil), repo); err == nil {
		t.Fatal("want refusal")
	}
}

func TestStoreFileInsideRepoRefused(t *testing.T) {
	repo := t.TempDir()
	sf := filepath.Join(repo, "creds.json")
	_, err := Load(filepath.Join(t.TempDir(), "c.json"), Overrides{Server: "https://a.example", StoreFile: sf}, env(nil), repo)
	if err == nil || !strings.Contains(err.Error(), sf) {
		t.Fatalf("got %v", err)
	}
}

func TestStrictJSON(t *testing.T) {
	for name, body := range map[string]string{
		"unknown":  `{"server":"https://a.example","bogus":1}`,
		"trailing": `{"server":"https://a.example"} {}`,
		"type":     `{"server":5}`,
		"duration": `{"server":"https://a.example","interval":"soon"}`,
	} {
		p := write(t, t.TempDir(), body)
		_, err := Load(p, Overrides{}, env(nil), t.TempDir())
		if err == nil || !strings.Contains(err.Error(), p) {
			t.Errorf("%s: got %v", name, err)
		}
	}
}

func TestNormaliseServerAccepts(t *testing.T) {
	for in, want := range map[string]string{
		"https://Example.COM/":      "https://example.com",
		"HTTPS://a.example:8443/x/": "https://a.example:8443/x",
		"http://localhost:8080":     "http://localhost:8080",
		"http://127.1.2.3":          "http://127.1.2.3",
		"http://[::1]:9":            "http://[::1]:9",
	} {
		got, err := NormaliseServer(in)
		if err != nil || got != want {
			t.Errorf("%s: %q %v", in, got, err)
		}
	}
}

func TestNormaliseServerRefusesDistinct(t *testing.T) {
	seen := map[string]string{}
	for _, in := range []string{"http://example.com", "ftp://example.com", "https://u:p@example.com", "https://example.com?a=1", "https://example.com#f", "https:///x"} {
		_, err := NormaliseServer(in)
		if err == nil {
			t.Errorf("%s accepted", in)
			continue
		}
		if prev, ok := seen[err.Error()]; ok {
			t.Errorf("%s and %s share message %q", in, prev, err)
		}
		seen[err.Error()] = in
	}
}

func TestMissingServerMessage(t *testing.T) {
	_, err := Load(filepath.Join(t.TempDir(), "c.json"), Overrides{}, env(nil), t.TempDir())
	if err == nil {
		t.Fatal("want error")
	}
	for _, s := range []string{"--server", "RIGHQ_RELAY_SERVER", "c.json"} {
		if !strings.Contains(err.Error(), s) {
			t.Errorf("missing %q in %v", s, err)
		}
	}
}

func TestOutOfRangeNamesField(t *testing.T) {
	for field, o := range map[string]Overrides{
		"interval": {Interval: "10ms"},
		"store":    {Store: "vault"},
	} {
		o.Server = "https://a.example"
		_, err := Load(filepath.Join(t.TempDir(), "c.json"), o, env(nil), t.TempDir())
		if err == nil || !strings.Contains(err.Error(), field) {
			t.Errorf("%s: %v", field, err)
		}
	}
	for field, body := range map[string]string{
		"maxEvents": `{"server":"https://a.example","maxEvents":1001}`,
		"maxBytes":  `{"server":"https://a.example","maxBytes":1}`,
	} {
		_, err := Load(write(t, t.TempDir(), body), Overrides{}, env(nil), t.TempDir())
		if err == nil || !strings.Contains(err.Error(), field) {
			t.Errorf("%s: %v", field, err)
		}
	}
}

func TestDefaultPath(t *testing.T) {
	p, err := DefaultPath()
	if err != nil || !strings.HasSuffix(p, filepath.Join("rig-relay", "config.json")) {
		t.Fatalf("%q %v", p, err)
	}
}

func TestLosingIntervalLayerDoesNotFail(t *testing.T) {
	p := write(t, t.TempDir(), `{"server":"https://a.example","interval":"soon"}`)
	c, err := Load(p, Overrides{Interval: "5s"}, env(map[string]string{"RIGHQ_RELAY_INTERVAL": "soon"}), t.TempDir())
	if err != nil || c.Interval != 5*time.Second {
		t.Fatalf("flag over bad env and file: %+v %v", c, err)
	}
	c, err = Load(p, Overrides{}, env(map[string]string{"RIGHQ_RELAY_INTERVAL": "4s"}), t.TempDir())
	if err != nil || c.Interval != 4*time.Second {
		t.Fatalf("env over bad file: %+v %v", c, err)
	}
	if _, err = Load(p, Overrides{}, env(nil), t.TempDir()); err == nil || !strings.Contains(err.Error(), p) {
		t.Fatalf("winning file layer: %v", err)
	}
	if _, err = Load(p, Overrides{}, env(map[string]string{"RIGHQ_RELAY_INTERVAL": "soon"}), t.TempDir()); err == nil || !strings.Contains(err.Error(), "RIGHQ_RELAY_INTERVAL") {
		t.Fatalf("winning env layer: %v", err)
	}
	if _, err = Load(p, Overrides{Interval: "soon"}, env(nil), t.TempDir()); err == nil || !strings.Contains(err.Error(), "--interval") {
		t.Fatalf("winning flag layer: %v", err)
	}
}

func TestNoConfigDir(t *testing.T) {
	t.Setenv("HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	if _, err := os.UserConfigDir(); err == nil {
		t.Skip("UserConfigDir available on this platform")
	}
	repo := t.TempDir()
	c, err := Load("", Overrides{Server: "https://a.example"}, env(nil), repo)
	if err != nil || c.Store != "keychain" {
		t.Fatalf("flag server: %+v %v", c, err)
	}
	if _, err = Load("", Overrides{}, env(map[string]string{"RIGHQ_RELAY_SERVER": "https://a.example"}), repo); err != nil {
		t.Fatalf("env server: %v", err)
	}
	if _, err = Load("", Overrides{Server: "https://a.example", Store: "file"}, env(nil), repo); err == nil || !strings.Contains(err.Error(), "storeFile: no default location") {
		t.Fatalf("store=file: %v", err)
	}
	_, err = Load("", Overrides{}, env(nil), repo)
	if !errors.Is(err, ErrServerNotSet) || strings.HasSuffix(strings.TrimSpace(err.Error()), " in") {
		t.Fatalf("missing server: %v", err)
	}
}

func TestNormaliseServerZone(t *testing.T) {
	got, err := NormaliseServer("https://[fe80::1%25eth0]:1/")
	if err != nil || got != "https://[fe80::1%25eth0]:1" {
		t.Fatalf("%q %v", got, err)
	}
	if _, err := url.Parse(got); err != nil {
		t.Fatal(err)
	}
}

func TestFileRigEmptyRefused(t *testing.T) {
	p := write(t, t.TempDir(), `{"server":"https://a.example","rig":""}`)
	if _, err := Load(p, Overrides{}, env(nil), t.TempDir()); err == nil || !strings.Contains(err.Error(), "rig") {
		t.Fatalf("got %v", err)
	}
}

func TestMemberCaseRefused(t *testing.T) {
	for _, body := range []string{`{"server":"https://a.example","MAXEVENTS":5}`, `{"Server":"https://a.example"}`} {
		p := write(t, t.TempDir(), body)
		if _, err := Load(p, Overrides{}, env(nil), t.TempDir()); err == nil || !strings.Contains(err.Error(), "unknown member") {
			t.Errorf("%s: got %v", body, err)
		}
	}
}

func TestRefuseInRepoAncestorSameFile(t *testing.T) {
	repo, other := t.TempDir(), t.TempDir()
	// refuseInRepo walks the symlink-resolved path (TMPDIR may be a symlink).
	other, err := filepath.EvalSymlinks(other)
	if err != nil {
		t.Fatal(err)
	}
	spelled := filepath.Join(other, "ALIAS")
	orig := statFn
	defer func() { statFn = orig }()
	statFn = func(p string) (os.FileInfo, error) {
		if p == spelled {
			return os.Stat(repo)
		}
		return os.Stat(p)
	}
	if err := refuseInRepo(filepath.Join(spelled, "sub", "config.json"), repo); err == nil {
		t.Fatal("want refusal for an ancestor that is the repo root")
	}
	if err := refuseInRepo(filepath.Join(other, "x", "config.json"), repo); err != nil {
		t.Fatalf("unrelated path: %v", err)
	}
}

func envLoad(t *testing.T, o Overrides, e map[string]string, file string) (Config, error) {
	t.Helper()
	body := `{"server":"https://a.example"` + file + `}`
	return Load(write(t, t.TempDir(), body), o, env(e), t.TempDir())
}

func TestEnvironmentPrecedence(t *testing.T) {
	file := `,"environment":"file-env"`
	e := map[string]string{"RIGHQ_RELAY_ENVIRONMENT": "env-env"}
	c, err := envLoad(t, Overrides{Environment: "flag-env"}, e, file)
	if err != nil || c.Environment != "flag-env" || c.EnvironmentSource != "flag" {
		t.Fatalf("flag: %+v %v", c, err)
	}
	c, err = envLoad(t, Overrides{}, e, file)
	if err != nil || c.Environment != "env-env" || c.EnvironmentSource != "env" {
		t.Fatalf("env: %+v %v", c, err)
	}
	c, err = envLoad(t, Overrides{}, map[string]string{"RIGHQ_RELAY_ENVIRONMENT": ""}, file)
	if err != nil || c.Environment != "file-env" || c.EnvironmentSource != "config" {
		t.Fatalf("file: %+v %v", c, err)
	}
}

func TestEnvironmentRefused(t *testing.T) {
	bad := map[string]string{"129 bytes": strings.Repeat("a", 129), "NUL": "a\x00b", "utf8": "a\xffb"}
	for name, v := range bad {
		if _, err := envLoad(t, Overrides{Environment: v}, nil, ""); err == nil || !strings.Contains(err.Error(), "--environment") {
			t.Errorf("flag %s: %v", name, err)
		}
		if _, err := envLoad(t, Overrides{}, map[string]string{"RIGHQ_RELAY_ENVIRONMENT": v}, ""); err == nil || !strings.Contains(err.Error(), "RIGHQ_RELAY_ENVIRONMENT") {
			t.Errorf("env %s: %v", name, err)
		}
	}
	if _, err := envLoad(t, Overrides{}, nil, `,"environment":""`); err == nil || !strings.Contains(err.Error(), "environment") {
		t.Errorf("empty file member: %v", err)
	}
	if _, err := envLoad(t, Overrides{}, nil, `,"environment":"`+strings.Repeat("a", 129)+`"`); err == nil || !strings.Contains(err.Error(), "environment") {
		t.Errorf("long file member: %v", err)
	}
	if c, err := envLoad(t, Overrides{Environment: strings.Repeat("a", 128)}, nil, ""); err != nil || len(c.Environment) != 128 {
		t.Errorf("128 bytes: %v", err)
	}
}

func TestEnvironmentDefault(t *testing.T) {
	oh, os_, og := Hostname, scutilFn, goos
	defer func() { Hostname, scutilFn, goos = oh, os_, og }()
	host := func(h string, err error) { Hostname = func() (string, error) { return h, err } }
	scutil := func(o string, err error) { scutilFn = func() (string, error) { return o, err } }
	goos = "linux"
	scutil("ignored\n", nil)
	for h, want := range map[string]string{"box.lan": "box", "box": "box", ".lan": ""} {
		host(h, nil)
		c, err := envLoad(t, Overrides{}, nil, "")
		if err != nil || c.Environment != want {
			t.Fatalf("host %q: %+v %v", h, c, err)
		}
		if want == "" && c.EnvironmentSource != "none" || want != "" && c.EnvironmentSource != "hostname" {
			t.Fatalf("source %q: %+v", h, c)
		}
	}
	host("", errors.New("boom"))
	if c, err := envLoad(t, Overrides{}, nil, ""); err != nil || c.Environment != "" || c.EnvironmentSource != "none" {
		t.Fatalf("hostname error: %+v %v", c, err)
	}
	goos = "darwin"
	host("box.lan", nil)
	scutil("Andrews-MBP\n", nil)
	if c, _ := envLoad(t, Overrides{}, nil, ""); c.Environment != "Andrews-MBP" {
		t.Fatalf("scutil: %+v", c)
	}
	scutil("", errors.New("no scutil"))
	if c, _ := envLoad(t, Overrides{}, nil, ""); c.Environment != "box" {
		t.Fatalf("scutil fail: %+v", c)
	}
	scutil("\n", nil)
	if c, _ := envLoad(t, Overrides{}, nil, ""); c.Environment != "box" {
		t.Fatalf("scutil empty: %+v", c)
	}
}

func TestEnvironmentConfigRawInvalidUTF8(t *testing.T) { // AC1, AC2
	for name, tc := range map[string]struct {
		o Overrides
		e map[string]string
	}{
		"config wins": {},
		"flag wins":   {o: Overrides{Environment: "x"}},
		"env wins":    {e: map[string]string{"RIGHQ_RELAY_ENVIRONMENT": "x"}},
	} {
		path := write(t, t.TempDir(), "{\"server\":\"https://a.example\",\"environment\":\"a\xffb\"}")
		_, err := Load(path, tc.o, env(tc.e), t.TempDir())
		if !errors.Is(err, ErrBadEnvironment) || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "environment") {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, label := range []string{"café", "\\ufffd"} {
		want := label
		if label == "\\ufffd" {
			want = "\ufffd"
		}
		c, err := envLoad(t, Overrides{}, nil, `,"environment":"`+label+`"`)
		if err != nil || c.Environment != want || c.EnvironmentSource != "config" {
			t.Errorf("%q: %+v %v", label, c, err)
		}
	}
}
