package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func write(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "c.json")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestDefaults(t *testing.T) {
	c, err := Load("", env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != ":8080" || c.DatabaseURL != "" || c.Auth.Mode != "builtin" || c.Log.Level != "info" || c.ShutdownTimeout != 15*time.Second || len(c.Auth.OIDC.ClientIDs) != 0 {
		t.Fatalf("%+v", c)
	}
}

func TestEnvOverridesFile(t *testing.T) {
	p := write(t, `{"listen":":1","database_url":"postgres://a","shutdown_timeout":"3s","auth":{"mode":"oidc","oidc":{"issuer":"https://i","audiences":["a"]}}}`)
	c, err := Load(p, env(map[string]string{"RIGHQ_LISTEN": ":2", "RIGHQ_AUTH_MODE": "builtin", "RIGHQ_SHUTDOWN_TIMEOUT": "4s", "RIGHQ_LOG_LEVEL": "debug"}))
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != ":2" || c.DatabaseURL != "postgres://a" || c.Auth.Mode != "builtin" || c.ShutdownTimeout != 4*time.Second || c.Log.Level != "debug" {
		t.Fatalf("%+v", c)
	}
}

func TestEnvLists(t *testing.T) {
	c, err := Load("", env(map[string]string{"RIGHQ_AUTH_MODE": "oidc", "RIGHQ_OIDC_ISSUER": "http://127.0.0.1:9", "RIGHQ_OIDC_AUDIENCES": "a, b", "RIGHQ_OIDC_CLIENT_IDS": "c"}))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Auth.OIDC.Audiences) != 2 || c.Auth.OIDC.Audiences[1] != "b" || c.Auth.OIDC.ClientIDs[0] != "c" {
		t.Fatalf("%+v", c.Auth.OIDC)
	}
}

func TestValidationErrors(t *testing.T) {
	oidc := map[string]string{"RIGHQ_AUTH_MODE": "oidc"}
	with := func(kv ...string) map[string]string {
		m := map[string]string{"RIGHQ_AUTH_MODE": "oidc"}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	_ = oidc
	cases := map[string]struct {
		env  map[string]string
		file string
		want string
	}{
		"bad mode":       {env: map[string]string{"RIGHQ_AUTH_MODE": "x"}, want: "auth.mode"},
		"no issuer":      {env: with("RIGHQ_OIDC_AUDIENCES", "a"), want: "issuer"},
		"no audiences":   {env: with("RIGHQ_OIDC_ISSUER", "https://i"), want: "audiences"},
		"http non-loop":  {env: with("RIGHQ_OIDC_ISSUER", "http://example.com", "RIGHQ_OIDC_AUDIENCES", "a"), want: "loopback"},
		"bad log level":  {env: map[string]string{"RIGHQ_LOG_LEVEL": "loud"}, want: "log.level"},
		"bad env dur":    {env: map[string]string{"RIGHQ_SHUTDOWN_TIMEOUT": "soon"}, want: "duration"},
		"bad file dur":   {file: `{"shutdown_timeout":"soon"}`, want: "duration"},
		"unknown key":    {file: `{"bogus":1}`, want: "bogus"},
		"unknown nested": {file: `{"auth":{"nope":1}}`, want: "nope"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			path := ""
			if tc.file != "" {
				path = write(t, tc.file)
			}
			_, err := Load(path, env(tc.env))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error containing %q, got %v", tc.want, err)
			}
		})
	}
}

func TestErrorsNeverContainDatabaseURL(t *testing.T) {
	const secret = "postgres://u:hunter2@h/db"
	bad := []string{
		`{"database_url":"` + secret + `","bogus":1}`,
		`{"database_url":"` + secret + `","shutdown_timeout":"soon"}`,
		`{"database_url":"` + secret + `","auth":{"mode":"x"}}`,
		`{"database_url":"` + secret + `","listen":5}`,
		`{"database_url":"` + secret + `"`,
	}
	for _, b := range bad {
		_, err := Load(write(t, b), env(nil))
		if err == nil {
			t.Fatalf("no error for %s", b)
		}
		if strings.Contains(err.Error(), "hunter2") || strings.Contains(err.Error(), secret) {
			t.Fatalf("error leaks url: %v", err)
		}
	}
	_, err := Load("", env(map[string]string{"RIGHQ_DATABASE_URL": secret, "RIGHQ_AUTH_MODE": "x"}))
	if err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("env error leaks url: %v", err)
	}
}

func TestMissingFile(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "nope.json"), env(nil)); err == nil {
		t.Fatal("expected error")
	}
}

func TestTrailingData(t *testing.T) {
	for _, body := range []string{`{"listen":":1"}{"bogus":1}`, `{"listen":":1"} garbage`} {
		p := write(t, body)
		_, err := Load(p, env(nil))
		if err == nil || !strings.Contains(err.Error(), p) {
			t.Errorf("%q: %v", body, err)
		}
	}
	c, err := Load(write(t, "{\"listen\":\":1\"}\n \t\n"), env(nil))
	if err != nil || c.Listen != ":1" {
		t.Fatalf("%+v %v", c, err)
	}
}

func TestURLSettings(t *testing.T) {
	c, err := Load("", env(nil))
	if err != nil || c.PublicURL != "" || c.UIURL != "" {
		t.Fatalf("%+v %v", c, err)
	}
	p := write(t, `{"public_url":"https://f.example","ui_url":"https://fu.example"}`)
	c, err = Load(p, env(map[string]string{"RIGHQ_UI_URL": "http://u.example/ui"}))
	if err != nil || c.PublicURL != "https://f.example" || c.UIURL != "http://u.example/ui" {
		t.Fatalf("%+v %v", c, err)
	}
}

func TestURLSettingsInvalid(t *testing.T) {
	for _, v := range []string{"rig.example", "/x", "ftp://h.example", "https://h.example/?a=b", "https://h.example/#f", "https://h.example/#", "https://h.example/?"} {
		for _, k := range []string{"RIGHQ_PUBLIC_URL", "RIGHQ_UI_URL"} {
			_, err := Load("", env(map[string]string{k: v}))
			want := map[string]string{"RIGHQ_PUBLIC_URL": "public_url", "RIGHQ_UI_URL": "ui_url"}[k]
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("%s=%q: want error naming %q, got %v", k, v, want, err)
			}
		}
	}
}
