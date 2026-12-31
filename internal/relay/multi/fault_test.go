package multi

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/relay/login"
	"github.com/AindriuB/rig-hq/internal/relay/secret"
)

// With nothing known of how a login was made, after a restart, the reason names
// both ways to sign in. With a pasted token still remembered, it does not.
func TestServeFaultTheSignInReasonNamesBothWaysWhenNeitherIsKnown(t *testing.T) { // AC7
	t.Parallel()
	for _, c := range []struct {
		name            string
		device, restart bool
		both            bool
	}{{"device login, restart", true, true, true}, {"pasted token, no restart", false, false, false}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h, s := setup(t)
			s.mode = "oidc" // the developer login sends
			if c.device {
				h.oidcLogin(s, "access-1")
			}
			r := h.repo("app", origin("app"))
			h.start()
			h.arrives(s, r.event(), 30*time.Second)
			h.state(r, s.url(), Delivering, 30*time.Second)
			if c.restart {
				h.stop()
			}
			must(t, secret.File(h.creds).Delete(context.Background(), s.url()))
			must(t, login.Touch(h.machine))
			if c.restart {
				h.start()
			} else {
				time.Sleep(time.Second) // the marker is seen
			}
			r.event()
			p := h.state(r, s.url(), SignInRequired, 30*time.Second)
			if got := strings.Contains(p.Reason, "--token") && strings.Contains(p.Reason, "--device"); got != c.both {
				t.Errorf("reason %q", p.Reason)
			}
			if len(p.Commands) != 1 || !strings.Contains(p.Commands[0], " --token") {
				t.Errorf("commands %q", p.Commands)
			}
		})
	}
}

func TestServeFaultTheShownNewIDCarriesTheConfig(t *testing.T) { // AC8 (3)
	h, s, app := original(t)
	h.realWatch()
	h.cfg.ConfigPath = h.configFile()
	two := h.copyRepo(app, "app2", origin("app"))
	two.record(h.home)
	h.start()
	p := h.state(two, s.url(), Held, 30*time.Second)
	if want := "rig-relay new-id --repo '" + two.path + "' --config '" + h.configFile() + "'"; !slices.Equal(p.Commands, []string{want}) {
		t.Fatalf("reason %q, commands %q", p.Reason, p.Commands)
	}
}

func TestServeFaultAChangedRepoIsNoFailedRead(t *testing.T) { // AC8 (4)
	w := &worker{s: &server{}, kick: make(chan struct{}, 1)}
	p := &pair{w: w}
	p.sawRead(context.Background(), errChanged)
	if p.blind || len(w.kick) != 0 {
		t.Fatalf("blind %t, asked %d", p.blind, len(w.kick))
	}
}
