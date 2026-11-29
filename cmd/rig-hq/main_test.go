package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
)

func noEnv(string) string { return "" }

func TestVersionPrintsDev(t *testing.T) {
	var out bytes.Buffer
	if c := run(context.Background(), []string{"version"}, noEnv, &out, io.Discard); c != 0 || strings.TrimSpace(out.String()) != "dev" {
		t.Fatalf("%d %q", c, out.String())
	}
}

func TestUnknownSubcommandReturns2(t *testing.T) {
	var errb bytes.Buffer
	if c := run(context.Background(), []string{"bogus"}, noEnv, io.Discard, &errb); c != 2 || !strings.Contains(errb.String(), "usage: rig-hq") || !strings.HasPrefix(errb.String(), "rig-hq: unknown command") {
		t.Fatalf("%d %q", c, errb.String())
	}
}

type syncBuf struct {
	mu chan struct{}
	b  bytes.Buffer
}

func newSyncBuf() *syncBuf { return &syncBuf{mu: make(chan struct{}, 1)} }
func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu <- struct{}{}
	defer func() { <-s.mu }()
	return s.b.Write(p)
}
func (s *syncBuf) String() string {
	s.mu <- struct{}{}
	defer func() { <-s.mu }()
	return s.b.String()
}

func TestServeAnswersHealthzAndStopsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	logs := newSyncBuf()
	dsn := pgtest.DSN(t)
	env := func(k string) string {
		switch k {
		case "RIGHQ_LISTEN":
			return "127.0.0.1:0"
		case "RIGHQ_DATABASE_URL":
			return dsn
		}
		return ""
	}
	done := make(chan int, 1)
	go func() { done <- run(ctx, []string{"serve"}, env, io.Discard, logs) }()

	re := regexp.MustCompile(`"addr":"([^"]+)"`)
	var addr string
	for deadline := time.Now().Add(5 * time.Second); addr == "" && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if m := re.FindStringSubmatch(logs.String()); m != nil {
			addr = m[1]
		}
	}
	if addr == "" {
		t.Fatalf("server never logged its address: %s", logs.String())
	}
	resp, err := http.Get("http://" + addr + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
	cancel()
	select {
	case c := <-done:
		if c != 0 {
			t.Fatalf("exit %d: %s", c, logs.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not return after cancel")
	}
}

func TestServeBadConfigExits1(t *testing.T) {
	env := func(k string) string {
		if k == "RIGHQ_AUTH_MODE" {
			return "x"
		}
		return ""
	}
	if c := run(context.Background(), []string{"serve"}, env, io.Discard, io.Discard); c != 1 {
		t.Fatal(c)
	}
}
