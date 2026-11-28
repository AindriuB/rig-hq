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
	if strings.TrimSpace(argv) != "-i" {
		t.Errorf("argv = %q, want only -i", argv)
	}
	in := st.read(t, "stdin")
	if !strings.HasPrefix(in, `add-generic-password -U -s righq-relay -a "https://hq.example.com" -w `) {
		t.Errorf("stdin = %q", in)
	}
	noToken(t, "stdin (must be base64)", in)
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(in[strings.LastIndex(in, " ")+1:]))
	if err != nil || string(raw) != testToken {
		t.Errorf("stdin payload does not decode to the value: %v", err)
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
