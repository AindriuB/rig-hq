//go:build darwin

package secret

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

func TestSecurityValueOnlyOnStdin(t *testing.T) {
	st := newStub(t, "security")
	kc, err := Keychain()
	if err != nil {
		t.Fatal(err)
	}
	if err := kc.Set(context.Background(), "https://hq.example.com", testToken); err != nil {
		t.Fatal(err)
	}
	argv := st.read(t, "argv")
	noToken(t, "argv", argv)
	want := "add-generic-password\n-U\n-s\nrighq-relay\n-a\nhttps://hq.example.com\n-w\n"
	if argv != want {
		t.Errorf("argv = %q, want %q", argv, want)
	}
	in := st.read(t, "stdin")
	noToken(t, "stdin (must be base64)", in)
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(in))
	if err != nil || string(raw) != testToken {
		t.Errorf("stdin payload does not decode to the value: %v", err)
	}
}

func TestSecurityLargeValue(t *testing.T) {
	st := newStub(t, "security")
	kc, _ := Keychain()
	ctx := context.Background()
	big := strings.Repeat("tok.", 5000) // 20000 bytes
	if err := kc.Set(ctx, "a", big); err != nil {
		t.Fatalf("Set large = %v", err)
	}
	enc := base64.StdEncoding.EncodeToString([]byte(big))
	argv := st.read(t, "argv")
	if strings.Contains(argv, big) || strings.Contains(argv, enc) || strings.Contains(argv, big[:64]) {
		t.Error("value appears in argv")
	}
	in := st.read(t, "stdin")
	st.write(t, "out", in)
	got, err := kc.Get(ctx, "a")
	if err != nil || got != big {
		t.Errorf("round trip failed: err=%v len=%d", err, len(got))
	}
}

func TestSecurityGetDeleteNotFound(t *testing.T) {
	st := newStub(t, "security")
	kc, _ := Keychain()
	ctx := context.Background()

	st.write(t, "out", base64.StdEncoding.EncodeToString([]byte(testToken))+"\n")
	if got, err := kc.Get(ctx, "a"); err != nil || got != testToken {
		t.Fatalf("Get = %q, %v", got, err)
	}
	st.reset()
	st.write(t, "code", "44")
	if _, err := kc.Get(ctx, "a"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Get exit 44 = %v, want ErrNotFound", err)
	}
	if err := kc.Delete(ctx, "a"); err != nil {
		t.Errorf("Delete missing = %v", err)
	}
}
