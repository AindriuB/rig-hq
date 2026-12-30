package multi

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"sync"
)

var (
	// The second form is a URL that a path join has taken a slash from. The
	// match is greedy, so it cuts at the last "@", past a "/" in a password.
	userinfo = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://|(?:https?|ssh|git|ftps?):/+)[^\s]*@`)
	// net/url quotes a part of a password it took for a port.
	badPort = regexp.MustCompile(`invalid port \\*":[^"]*"`)
)

// scrub drops the user name and password of every URL in a text. Unlike clean,
// which is for a remote, it takes a password with a "/" in it.
func scrub(s string) string {
	return badPort.ReplaceAllString(userinfo.ReplaceAllString(s, "$1"), "invalid port")
}

func scrubAll(all []string) []string {
	var out []string
	for _, s := range all {
		out = append(out, scrub(s))
	}
	return out
}

// scrubbed cleans a pair's entry for the status file.
func scrubbed(p Pair) Pair {
	p.CommonDir, p.Path, p.Repo = scrub(p.CommonDir), scrub(p.Path), scrub(p.Repo)
	p.Server, p.Team, p.Reason = scrub(p.Server), scrub(p.Team), scrub(p.Reason)
	p.Commands = scrubAll(p.Commands)
	return p
}

// scrubHandler cleans every message and attribute before its handler sees them.
type scrubHandler struct{ slog.Handler }

func (h scrubHandler) Handle(ctx context.Context, r slog.Record) error {
	out := slog.NewRecord(r.Time, r.Level, scrub(r.Message), r.PC)
	r.Attrs(func(a slog.Attr) bool {
		out.AddAttrs(scrubAttr(a))
		return true
	})
	return h.Handler.Handle(ctx, out)
}

func (h scrubHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	out := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		out[i] = scrubAttr(a)
	}
	return scrubHandler{h.Handler.WithAttrs(out)}
}

func (h scrubHandler) WithGroup(name string) slog.Handler {
	return scrubHandler{h.Handler.WithGroup(name)}
}

func scrubAttr(a slog.Attr) slog.Attr {
	v := a.Value.Resolve()
	switch v.Kind() {
	case slog.KindString:
		return slog.String(a.Key, scrub(v.String()))
	case slog.KindGroup:
		group := v.Group()
		out := make([]slog.Attr, len(group))
		for i, g := range group {
			out[i] = scrubAttr(g)
		}
		return slog.Attr{Key: a.Key, Value: slog.GroupValue(out...)}
	case slog.KindAny: // errors among them
		return slog.String(a.Key, scrub(fmt.Sprint(v.Any())))
	}
	return slog.Attr{Key: a.Key, Value: v}
}

// scrubWriter cleans rig's stderr a line at a time, so that no URL is cut in
// two before it is cleaned.
type scrubWriter struct {
	mu   sync.Mutex
	w    io.Writer
	part []byte
}

// maxLine is how much of a line with no end is held.
const maxLine = 1 << 16

func (s *scrubWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.part = append(s.part, p...)
	end := bytes.LastIndexByte(s.part, '\n') + 1
	if end == 0 && len(s.part) < maxLine {
		return len(p), nil
	}
	if end == 0 {
		end = len(s.part)
	}
	s.send(end)
	return len(p), nil
}

func (s *scrubWriter) send(n int) {
	if n > 0 {
		_, _ = io.WriteString(s.w, scrub(string(s.part[:n])))
		s.part = append(s.part[:0], s.part[n:]...)
	}
}

// flush writes a last line that had no end.
func (s *scrubWriter) flush() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.send(len(s.part))
}
