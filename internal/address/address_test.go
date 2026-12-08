package address

import "testing"

func TestParse(t *testing.T) {
	good := []struct {
		in   string
		kind Kind
		name string
	}{
		{"team/api", KindTeam, "api"},
		{"topic/dependencies/shared-sdk", KindTopic, "dependencies/shared-sdk"},
	}
	for _, g := range good {
		k, n, err := Parse(g.in)
		if err != nil || k != g.kind || n != g.name {
			t.Errorf("Parse(%q) = %v, %q, %v", g.in, k, n, err)
		}
	}
	for _, in := range []string{"api", "team/", "team/A", "team/a/b", "topic/", "topic/a//b", "user/x", "topic/a/b/c/d/e"} {
		if _, _, err := Parse(in); err == nil {
			t.Errorf("Parse(%q) = nil error", in)
		}
	}
}

func TestRoundTrip(t *testing.T) {
	if k, n, err := Parse(Team("api")); err != nil || k != KindTeam || n != "api" {
		t.Errorf("team round trip: %v %q %v", k, n, err)
	}
	if k, n, err := Parse(Topic("a/b")); err != nil || k != KindTopic || n != "a/b" {
		t.Errorf("topic round trip: %v %q %v", k, n, err)
	}
}
