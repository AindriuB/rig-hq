package install

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestCredentialAccount(t *testing.T) {
	s := Spec{Repo: "/r", RigRelay: "/x/rig-relay", Rig: "/x/rig", Path: "/bin", Timer: time.Minute}
	base := Args(s)
	s.CredentialAccount = "https://h#svc:c-abc"
	got := Args(s)
	if want := append(append([]string{}, base...), "--credential", s.CredentialAccount); !reflect.DeepEqual(got, want) {
		t.Fatalf("Args %q want %q", got, want)
	}
	if !strings.Contains(plistText(s, "/log"), "<string>https://h#svc:c-abc</string>") {
		t.Errorf("plist lacks credential")
	}
	if !strings.Contains(serviceText(s), `"--credential" "https://h#svc:c-abc"`) {
		t.Errorf("unit lacks credential")
	}
	s.CredentialAccount = ""
	if strings.Contains(plistText(s, "/log"), "credential") || strings.Contains(serviceText(s), "credential") {
		t.Errorf("empty account rendered")
	}
}
