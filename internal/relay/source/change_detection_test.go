package source

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const oneLine = `{"format":1,"event":{"id":"a"},"task":null}`

func script(t *testing.T, body string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "rig")
	must(t, os.WriteFile(bin, []byte("#!/bin/sh\n"+body+"\n"), 0o755))
	return bin
}

// AC8
func TestChangeHungScanIsStopped(t *testing.T) {
	for name, body := range map[string]string{
		"silent":                        "exec sleep 30",
		"after one line":                "echo '" + oneLine + "'\nexec sleep 30",
		"output closed but not exiting": "echo '" + oneLine + "'\nexec >&- 2>&-\nexec sleep 30",
		"a child holds the output":      "sleep 30\ntrue",
	} {
		t.Run(name, func(t *testing.T) {
			start := time.Now()
			err := Runner{Bin: script(t, body), Repo: "/r", IdleLimit: 500 * time.Millisecond}.
				Scan(context.Background(), "c", false, func(Item) error { return nil })
			if err == nil || !strings.Contains(err.Error(), "printed nothing") || time.Since(start) > 5*time.Second {
				t.Fatalf("err=%v after %v", err, time.Since(start))
			}
		})
	}
}

func TestChangeSlowScanThatPrintsOrSendsIsNotStopped(t *testing.T) {
	// Longer than the limit in total, never silent for that long, and fn is slow.
	body := "for i in 1 2 3 4; do echo '" + oneLine + "'; sleep 0.3; echo waiting >&2; sleep 0.3; done"
	n := 0
	err := Runner{Bin: script(t, body), Repo: "/r", IdleLimit: 500 * time.Millisecond}.
		Scan(context.Background(), "c", false, func(Item) error {
			n++
			time.Sleep(900 * time.Millisecond)
			return nil
		})
	if err != nil || n != 4 {
		t.Fatalf("err=%v after %d items", err, n)
	}
}

func TestChangeCommandPastItsLimitFailsThoughAChildHoldsTheOutput(t *testing.T) {
	// The wrapper does not exec, so the kill leaves sleep holding the pipes.
	bin := script(t, `echo '{"workflow":{"name":"w","version":2}}'`+"\nsleep 10\ntrue")
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := Runner{Bin: bin, Repo: "/r"}.WorkflowRead(ctx)
	if err == nil || time.Since(start) > 5*time.Second {
		t.Fatalf("err=%v after %v", err, time.Since(start))
	}
}

func TestChangeCheckCPUIsMetered(t *testing.T) {
	// The CPU is a grandchild's, and the command fails.
	bin := script(t, "sh -c 'i=0; while [ $i -lt 200000 ]; do i=$((i+1)); done'\nexit 1")
	ctx, cpu := MeterCPU(context.Background())
	if _, err := (Runner{Bin: bin, Repo: "/r"}).WorkflowChecks(ctx); err == nil {
		t.Fatal("want an error")
	}
	if *cpu < 30*time.Millisecond {
		t.Fatalf("metered %s", *cpu)
	}
}

func TestChangeWorkflowReadNamesItsFile(t *testing.T) {
	bin, _ := fakeRig(t, `{"source":{"path":"/w/kit.json"},"workflow":{"name":"w","version":2}}`, "", 0)
	w, err := Runner{Bin: bin, Repo: "/r"}.WorkflowRead(context.Background())
	must(t, err)
	if w.Path != "/w/kit.json" || w.Name != "w" || w.Version != 2 {
		t.Fatalf("%+v", w)
	}
}

func TestChangeCommandThatSucceededIsNotFailedByAChildHoldingTheOutput(t *testing.T) {
	bin := script(t, `echo '{"workflow":{"name":"w","version":2}}'`+"\nsleep 3 &\nexit 0")
	n, v, _, _, err := Runner{Bin: bin, Repo: "/r"}.Workflow(context.Background())
	if err != nil || n != "w" || v != 2 {
		t.Fatalf("err=%v %q %d", err, n, v)
	}
}
