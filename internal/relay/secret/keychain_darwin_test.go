//go:build darwin

package secret

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The fake security is this test binary re-run as TestHelperSecurity through a
// shell wrapper placed first on PATH. It models what real security has: items
// kept by service and account across calls, "-i" reading one command per
// stdin line, a line over maxCommandLine failing, exit 44 for a missing item.

func TestHelperSecurity(t *testing.T) {
	if os.Getenv("STUB_HELPER") != "1" {
		return
	}
	dir := os.Getenv("STUB_DIR")
	args := os.Args
	for i, a := range args {
		if a == "--" {
			args = args[i+1:]
			break
		}
	}
	logf, _ := os.OpenFile(filepath.Join(dir, "calls"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	fmt.Fprintf(logf, "ARGV %q\n", args)
	code := 0
	if len(args) == 1 && args[0] == "-i" {
		r := bufio.NewReaderSize(os.Stdin, 1<<20)
		for {
			line, err := r.ReadString('\n')
			if line != "" {
				fmt.Fprintf(logf, "LINE %d\n", len(line))
				if len(line) > maxCommandLine {
					fmt.Fprintln(os.Stderr, "security: line too long")
					code = 1
				} else {
					code = securityCmd(dir, splitLine(strings.TrimSuffix(line, "\n")))
				}
			}
			if err != nil {
				break
			}
		}
	} else {
		code = securityCmd(dir, args)
	}
	logf.Close()
	os.Exit(code)
}

// splitLine tokenises a -i line: double quotes group, backslash escapes.
func splitLine(s string) []string {
	var out []string
	var cur strings.Builder
	in, started := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\\' && i+1 < len(s):
			i++
			cur.WriteByte(s[i])
			started = true
		case c == '"':
			in, started = !in, true
		case c == ' ' && !in:
			if started {
				out = append(out, cur.String())
				cur.Reset()
				started = false
			}
		default:
			cur.WriteByte(c)
			started = true
		}
	}
	if started {
		out = append(out, cur.String())
	}
	return out
}

func itemFile(dir, service, account string) string {
	return filepath.Join(dir, "items", hex.EncodeToString([]byte(service+"\x00"+account)))
}

func securityCmd(dir string, a []string) int {
	if len(a) == 0 {
		return 1
	}
	var service, account, value string
	hasW := false
	for i := 1; i < len(a); i++ {
		switch a[i] {
		case "-s":
			i++
			service = a[i]
		case "-a":
			i++
			account = a[i]
		case "-w":
			hasW = true
			if a[0] == "add-generic-password" {
				i++
				value = a[i]
			}
		}
	}
	f := itemFile(dir, service, account)
	switch a[0] {
	case "add-generic-password":
		os.MkdirAll(filepath.Join(dir, "items"), 0o755)
		if !hasW || os.WriteFile(f, []byte(value), 0o644) != nil {
			return 1
		}
	case "find-generic-password":
		b, err := os.ReadFile(f)
		if err != nil {
			return securityNotFound
		}
		fmt.Println(string(b))
	case "delete-generic-password":
		if os.Remove(f) != nil {
			return securityNotFound
		}
	default:
		return 1
	}
	return 0
}

type secStub struct{ dir string }

func newSecurity(t *testing.T) *secStub {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nexec '" + exe + "' -test.run='^TestHelperSecurity$' -- \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "security"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("STUB_HELPER", "1")
	t.Setenv("STUB_DIR", dir)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return &secStub{dir: dir}
}

func (s *secStub) calls(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(s.dir, "calls"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(b)
}

// items returns the stored accounts and their values.
func (s *secStub) items(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	ents, _ := os.ReadDir(filepath.Join(s.dir, "items"))
	for _, e := range ents {
		raw, _ := hex.DecodeString(e.Name())
		_, acct, _ := strings.Cut(string(raw), "\x00")
		b, _ := os.ReadFile(filepath.Join(s.dir, "items", e.Name()))
		out[acct] = string(b)
	}
	return out
}

func (s *secStub) put(t *testing.T, account, value string) {
	t.Helper()
	os.MkdirAll(filepath.Join(s.dir, "items"), 0o755)
	if err := os.WriteFile(itemFile(s.dir, Service, account), []byte(value), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestSecurityLargeValue(t *testing.T) {
	st := newSecurity(t)
	kc, _ := Keychain()
	ctx := context.Background()
	big := strings.Repeat("tok.", 5000) // 20000 bytes
	if err := kc.Set(ctx, "https://hq.example.com", big); err != nil {
		t.Fatalf("Set large = %v", err)
	}
	calls := st.calls(t)
	enc := base64.StdEncoding.EncodeToString([]byte(big))
	for _, l := range strings.Split(calls, "\n") {
		if strings.HasPrefix(l, "ARGV") && (strings.Contains(l, big[:64]) || strings.Contains(l, enc[:64])) {
			t.Fatalf("value in argv: %.100s", l)
		}
		var n int
		if _, err := fmt.Sscanf(l, "LINE %d", &n); err == nil && n > maxCommandLine {
			t.Errorf("line of %d bytes sent", n)
		}
	}
	if !strings.Contains(calls, "LINE ") {
		t.Fatal("no -i line was sent")
	}
	got, err := kc.Get(ctx, "https://hq.example.com")
	if err != nil || got != big {
		t.Errorf("round trip failed: err=%v len=%d", err, len(got))
	}
}

func TestSecuritySmallRoundTrip(t *testing.T) {
	newSecurity(t)
	kc, _ := Keychain()
	ctx := context.Background()
	for _, v := range []string{testToken, "quote\"back\\slash é"} {
		if err := kc.Set(ctx, "a", v); err != nil {
			t.Fatal(err)
		}
		if got, err := kc.Get(ctx, "a"); err != nil || got != v {
			t.Errorf("Get = %q, %v, want %q", got, err, v)
		}
	}
}

func TestSecurityShrinkLeavesNoStaleChunks(t *testing.T) {
	st := newSecurity(t)
	kc, _ := Keychain()
	ctx := context.Background()
	if err := kc.Set(ctx, "a", strings.Repeat("x", 16*1024)); err != nil {
		t.Fatal(err)
	}
	if err := kc.Set(ctx, "a", testToken); err != nil {
		t.Fatal(err)
	}
	if got, err := kc.Get(ctx, "a"); err != nil || got != testToken {
		t.Fatalf("Get = %q, %v", got, err)
	}
	for acct := range st.items(t) {
		if acct != "a" && acct != "a#1" {
			t.Errorf("stale item %q", acct)
		}
	}
}

func TestSecurityDeleteRemovesAll(t *testing.T) {
	st := newSecurity(t)
	kc, _ := Keychain()
	ctx := context.Background()
	if err := kc.Set(ctx, "a", strings.Repeat("x", 16*1024)); err != nil {
		t.Fatal(err)
	}
	last := chunkCount(16 * 1024)
	st.put(t, chunkName("a", last+1), "orphan") // just past the last chunk
	st.put(t, chunkName("a", last+2), "orphan")
	if err := kc.Delete(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	for acct := range st.items(t) {
		if acct == "a" || strings.HasPrefix(acct, "a#") {
			t.Errorf("item %q survived Delete", acct)
		}
	}
	if _, err := kc.Get(ctx, "a"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Get after Delete = %v", err)
	}
	if err := kc.Delete(ctx, "never-set"); err != nil {
		t.Errorf("Delete unknown = %v", err)
	}
}

func TestSecurityGetDetectsDamage(t *testing.T) {
	cases := map[string]func(t *testing.T, st *secStub){
		"missing chunk": func(t *testing.T, st *secStub) { os.Remove(itemFile(st.dir, Service, "a#2")) },
		"altered chunk": func(t *testing.T, st *secStub) { st.put(t, "a#2", strings.Repeat("A", chunkSize)) },
		"short chunk":   func(t *testing.T, st *secStub) { st.put(t, "a#2", "AAAA") },
	}
	for name, damage := range cases {
		t.Run(name, func(t *testing.T) {
			st := newSecurity(t)
			kc, _ := Keychain()
			ctx := context.Background()
			if err := kc.Set(ctx, "a", strings.Repeat("y", 4000)); err != nil {
				t.Fatal(err)
			}
			damage(t, st)
			got, err := kc.Get(ctx, "a")
			if err == nil || errors.Is(err, ErrNotFound) || got != "" {
				t.Errorf("Get = %q, %v, want a non-NotFound error and no value", got, err)
			}
		})
	}
}

func TestSecurityGetNotFound(t *testing.T) {
	newSecurity(t)
	kc, _ := Keychain()
	if _, err := kc.Get(context.Background(), "a"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Get = %v, want ErrNotFound", err)
	}
}

func TestSecurityTooLarge(t *testing.T) {
	st := newSecurity(t)
	kc, _ := Keychain()
	if err := kc.Set(context.Background(), "a", strings.Repeat("z", 100*1024)); err == nil {
		t.Error("Set of an over-limit value succeeded")
	}
	if strings.Contains(st.calls(t), "ARGV") {
		t.Error("security ran for a refused value")
	}
}

func TestSecurityEmptyValueRefused(t *testing.T) {
	st := newSecurity(t)
	kc, _ := Keychain()
	if err := kc.Set(context.Background(), "a", ""); !errors.Is(err, ErrEmptyValue) {
		t.Errorf("Set empty = %v, want ErrEmptyValue", err)
	}
	if strings.Contains(st.calls(t), "ARGV") {
		t.Error("security ran for an empty value")
	}
}

// A value stored with 1024-character chunks, before chunkSize grew, still reads.
func TestSecurityGetReadsOldChunkLayout(t *testing.T) {
	st := newSecurity(t)
	kc, _ := Keychain()
	raw := strings.Repeat("tok.", 500)
	text := base64.StdEncoding.EncodeToString([]byte(raw))
	n := 0
	for i := 0; i < len(text); i += 1024 {
		n++
		st.put(t, chunkName("a", n), text[i:min(i+1024, len(text))])
	}
	sum := sha256.Sum256([]byte(text))
	st.put(t, "a", fmt.Sprintf("%sn=%d len=%d sha256=%s", headPrefix, n, len(text), hex.EncodeToString(sum[:])))
	if got, err := kc.Get(context.Background(), "a"); err != nil || got != raw {
		t.Errorf("Get = %d bytes, %v", len(got), err)
	}
}
