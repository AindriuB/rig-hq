//go:build linux

package secret

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestSecretToolValueOnlyOnStdin(t *testing.T) {
	st := newStub(t, "secret-tool")
	kc, err := Keychain()
	if err != nil {
		t.Fatal(err)
	}
	if err := kc.Set(context.Background(), "https://hq.example.com", testToken); err != nil {
		t.Fatal(err)
	}
	argv := st.read(t, "argv")
	noToken(t, "argv", argv)
	if want := "store\n--label=rig-relay\nservice\nrig-relay\naccount\nhttps://hq.example.com\n"; argv != want {
		t.Errorf("argv = %q, want %q", argv, want)
	}
	if in := st.read(t, "stdin"); in != testToken {
		t.Errorf("stdin = %q, want the value", in)
	}
}

func TestSecretToolGetDeleteNotFound(t *testing.T) {
	st := newStub(t, "secret-tool")
	kc, _ := Keychain()
	ctx := context.Background()

	st.write(t, "out", testToken)
	got, err := kc.Get(ctx, "a")
	if err != nil || got != testToken {
		t.Fatalf("Get = %q, %v", got, err)
	}
	if want := "lookup\nservice\nrig-relay\naccount\na\n"; st.read(t, "argv") != want {
		t.Errorf("argv = %q", st.read(t, "argv"))
	}

	st.reset()
	st.write(t, "code", "1")
	if _, err := kc.Get(ctx, "a"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Get exit 1 = %v, want ErrNotFound", err)
	}
	st.reset()
	if err := kc.Delete(ctx, "a"); err != nil {
		t.Errorf("Delete = %v", err)
	}
	if want := "clear\nservice\nrig-relay\naccount\na\n"; st.read(t, "argv") != want {
		t.Errorf("argv = %q", st.read(t, "argv"))
	}
}

func TestKeychainWithoutSecretTool(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	st, err := Keychain()
	if err == nil || !strings.Contains(err.Error(), "secret-tool") {
		t.Fatalf("Keychain() = %v, want an error naming secret-tool", err)
	}
	if st != nil {
		t.Errorf("Keychain() returned a store %T alongside the error", st)
	}
}

func TestKeychainRefusesBadAccountBeforeSubprocess(t *testing.T) {
	st := newStub(t, "secret-tool")
	kc, _ := Keychain()
	ctx := context.Background()
	for _, acct := range []string{"", strings.Repeat("a", 257), "a\nb", "a#1"} {
		if err := kc.Set(ctx, acct, "v"); err == nil {
			t.Errorf("Set(%q) accepted", acct)
		}
		if _, err := kc.Get(ctx, acct); err == nil {
			t.Errorf("Get(%q) accepted", acct)
		}
		if err := kc.Delete(ctx, acct); err == nil {
			t.Errorf("Delete(%q) accepted", acct)
		}
	}
	if st.read(t, "argv") != "" {
		t.Error("secret-tool ran for a refused account")
	}
}

func TestSecretToolRefusesEmptyValueAndOptionAccount(t *testing.T) {
	st := newStub(t, "secret-tool")
	kc, _ := Keychain()
	ctx := context.Background()
	if err := kc.Set(ctx, "a", ""); !errors.Is(err, ErrEmptyValue) {
		t.Errorf("Set empty = %v, want ErrEmptyValue", err)
	}
	if _, err := kc.Get(ctx, "--help"); err == nil {
		t.Error("Get(--help) accepted")
	}
	if err := kc.Set(ctx, "-x", "v"); err == nil {
		t.Error("Set(-x) accepted")
	}
	if err := kc.Delete(ctx, "-x"); err == nil {
		t.Error("Delete(-x) accepted")
	}
	if argv := st.read(t, "argv"); argv != "" {
		t.Errorf("secret-tool ran: %q", argv)
	}
}
