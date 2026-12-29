package migrate

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const binary = "rig-relay"

// invocation is one `rig-relay run` that a command leads to.
type invocation struct {
	args    []string // the words after `run`
	wrapped bool     // argv does not start rig-relay itself, or it is a script
	unseen  bool     // the start of the program could not be read
}

// command says what argv runs; ok is false when rig-relay is no part of it. A
// wrapped command is never read in full: runs holds what is written out. No
// script is opened to look for rig-relay.
func command(argv []string, wd string) (runs []invocation, ok bool) {
	if len(argv) == 0 {
		return nil, false
	}
	base := filepath.Base(argv[0])
	if base == binary {
		// A word that systemd fills in may be `run`.
		if len(argv) < 2 || argv[1] != "run" && !strings.Contains(argv[1], unreadMark) {
			return nil, false
		}
		script, unseen := programStart(argv[0], wd)
		return []invocation{{args: argv[2:], wrapped: script, unseen: unseen}}, true
	}
	add := func(words []string) {
		if args, found := afterRun(words); found {
			runs = append(runs, invocation{args: args, wrapped: true})
		}
	}
	add(argv)
	// A program named like it, such as rig-relay.sh, that is given `run` counts too.
	named := strings.HasPrefix(base, binary) && slices.Contains(argv[1:], "run")
	for i, w := range argv {
		// systemd's mark would become part of the word it ends.
		w = strings.TrimSuffix(w, unreadMark)
		named = named || isText(argv[:i]) && strings.Contains(w, binary)
		for _, words := range segments(w) {
			add(words)
		}
	}
	return runs, named || len(runs) > 0
}

var (
	shells       = []string{"sh", "bash", "zsh", "dash", "ksh", "ash", "csh", "tcsh", "fish"}
	interpreters = []string{"python", "python3", "ruby", "perl", "node"}
	// shellCode and otherCode are the options that are followed by a text.
	shellCode = regexp.MustCompile(`^-[A-Za-z]*c[A-Za-z]*$`)
	otherCode = regexp.MustCompile(`^(-[A-Za-z]*[ceE]|--eval)$`)
	// redirect is dropped with its file, which is not run.
	redirect = regexp.MustCompile(`[0-9&]*(>>?|<)(&[0-9-]|[ \t]*("[^"\n]*"|'[^'\n]*'|[^ \t\n;&|<>()"']+))`)
)

// isText reports whether the word after before is a text that a shell or an
// interpreter runs, not the path of a script or of anything else.
func isText(before []string) bool {
	n := len(before)
	for i := 0; i < n-1; i++ {
		name := filepath.Base(before[i])
		code := slices.Contains(shells, name) && shellCode.MatchString(before[n-1]) ||
			slices.Contains(interpreters, name) && otherCode.MatchString(before[n-1])
		// After a script's path the options are the script's own.
		if code && !strings.ContainsAny(strings.Join(before[i+1:n-1], " "), "./") {
			return true
		}
	}
	return false
}

// afterRun finds `rig-relay run` in words and returns what follows it.
func afterRun(words []string) ([]string, bool) {
	for i := 0; i+1 < len(words); i++ {
		if filepath.Base(words[i]) == binary && words[i+1] == "run" {
			return words[i+2:], true
		}
	}
	return nil, false
}

// readHead reads the first two bytes of a regular file. A test replaces it to
// record what is opened.
var readHead = func(path string) ([]byte, error) {
	// A pipe would block.
	if st, err := os.Stat(path); err != nil || !st.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	head := make([]byte, 2)
	_, err = io.ReadFull(f, head)
	return head, err
}

// programStart says whether the program is a script. unseen means that cannot
// be told: a bare name is not looked up.
func programStart(program, wd string) (script, unseen bool) {
	if !strings.Contains(program, "/") {
		return false, true
	}
	if !filepath.IsAbs(program) {
		program = filepath.Join(wd, program)
	}
	head, err := readHead(program)
	return string(head) == "#!", err != nil
}

// plain is w when it is written out, or "" when a shell or systemd may read it
// as something else.
func plain(w string) string {
	// systemd's mark ends a word; what makes it unread is checked below.
	w = strings.TrimSuffix(w, unreadMark)
	if strings.ContainsAny(w, "\\*?[]{}~$`%") {
		return ""
	}
	return w
}

// segments is each command of text, as words, split roughly as a shell does. It
// expands nothing. A backslash stays, so that its word is not plain.
func segments(text string) (out [][]string) {
	var words []string
	var word strings.Builder
	var quote rune
	started, escaped, comment := false, false, false
	end := func() {
		if started {
			words = append(words, word.String())
		}
		word.Reset()
		started = false
	}
	next := func() {
		end()
		if len(words) > 0 {
			out = append(out, words)
		}
		words = nil
	}
	text = redirect.ReplaceAllString(strings.ReplaceAll(text, "\\\n", " "), " ")
	for _, r := range text + "\n" {
		switch {
		case comment && r != '\n':
		case escaped:
			word.WriteRune(r)
			escaped = false
		case r == '\\' && quote != '\'':
			word.WriteRune(r)
			started, escaped = true, true
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				word.WriteRune(r)
			}
		case r == '\'' || r == '"':
			quote, started = r, true
		case r == ' ' || r == '\t' || r == '\r':
			end()
		case strings.ContainsRune("\n;&|()<>", r):
			next()
			comment = false
		case r == '#' && !started:
			comment = true
		default:
			word.WriteRune(r)
			started = true
		}
	}
	next()
	return out
}

// valueFlags and boolFlags are every flag of `rig-relay run`.
var (
	valueFlags = []string{"server", "config", "store", "store-file", "repo", "rig", "interval", "environment", "credential", "remote"}
	boolFlags  = []string{"workflow-checks", "review-heads", "once", "from-start"}
)

type flags struct {
	value    map[string]string
	set      map[string]bool
	problems []string
}

// parseArgs reads args as the flag package would, but goes on after a fault so
// that the repo and server are still read. It never repeats a value: one may be
// a token.
func parseArgs(args []string) flags {
	f := flags{value: map[string]string{}, set: map[string]bool{}}
	bad := func(p string) {
		if !slices.Contains(f.problems, p) {
			f.problems = append(f.problems, p)
		}
	}
	const notFlag = "an argument is not a flag"
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			if i+1 < len(args) {
				bad(notFlag)
			}
			break
		}
		if len(a) < 2 || a[0] != '-' {
			bad(notFlag)
			continue
		}
		name := strings.TrimPrefix(a[1:], "-")
		name, val, has := strings.Cut(name, "=")
		switch {
		case slices.Contains(boolFlags, name):
			on := true
			if has {
				var err error
				if on, err = strconv.ParseBool(val); err != nil {
					bad("the value of --" + name + " is not true or false")
				}
			}
			f.set[name] = on
		case slices.Contains(valueFlags, name):
			if !has {
				if i+1 >= len(args) {
					bad("--" + name + " has no value")
					continue
				}
				i++
				val = args[i]
			}
			f.value[name] = val
		default:
			bad("unknown flag " + strconv.Quote("-"+name))
		}
	}
	return f
}
