package main

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"

	"github.com/AindriuB/rig-hq/internal/relay/secret"
)

type afterTurnOff struct{ adopt func() }

func (w *afterTurnOff) Write(p []byte) (int, error) {
	if w.adopt != nil && bytes.Contains(p, []byte("turned off:")) {
		w.adopt()
		w.adopt = nil
	}
	return len(p), nil
}

func TestUninstallRechecksLoginAfterTurningOff(t *testing.T) {
	for _, mode := range []string{"entry", "saved ID", "legacy saved ID"} {
		t.Run(mode, func(t *testing.T) {
			e := newIenv(t)
			other := e.newRepo(t.TempDir(), "Other")
			server := e.server
			if mode == "legacy saved ID" {
				server = ""
			}
			account := e.oldInstall(server, `,"service_token_id":"old-id"`)
			if mode != "entry" {
				if err := secret.File(e.store).Delete(context.Background(), account); err != nil {
					t.Fatal(err)
				}
			}
			// Publish the second repo after uninstall read its original snapshot.
			out := &afterTurnOff{adopt: func() { e.recordCopy(other, "github.com/me/other", account) }}
			var diagnostics bytes.Buffer
			args := append([]string{"uninstall", "--repo", e.repo}, e.flags()...)
			code := run(context.Background(), args, os.Getenv, strings.NewReader(""), out, &diagnostics)
			if out.adopt != nil || code != 1 || len(e.deletes()) != 0 || !strings.Contains(diagnostics.String(), "another repo may now use") || strings.Contains(diagnostics.String(), "admin token revoke") {
				t.Fatalf("exit %d, deletes %d: %s", code, len(e.deletes()), diagnostics.String())
			}
			if mode == "entry" && !e.hasK(account) {
				t.Fatal("removed shared credential")
			}
			if e.saved().Clones[accountClone(account)].ServiceTokenID != "old-id" {
				t.Fatal("forgot saved token")
			}
			for _, r := range e.machineFile().Repos {
				if r.Path == other && r.On && r.Account == account {
					return
				}
			}
			t.Fatal("second repo lost its account")
		})
	}
}
