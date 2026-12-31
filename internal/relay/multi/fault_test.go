package multi

import (
	"context"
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
			h.arrives(s, r.event(), 10*time.Second)
			h.state(r, s.url(), Delivering, 5*time.Second)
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
			p := h.state(r, s.url(), SignInRequired, 10*time.Second)
			if got := strings.Contains(p.Reason, "--token") && strings.Contains(p.Reason, "--device"); got != c.both {
				t.Errorf("reason %q", p.Reason)
			}
			if len(p.Commands) != 1 || !strings.Contains(p.Commands[0], " --token") {
				t.Errorf("commands %q", p.Commands)
			}
		})
	}
}
