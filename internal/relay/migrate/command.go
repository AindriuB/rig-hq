package migrate

import (
	"bytes"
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
	wrapped bool     // argv does not start rig-relay itself
}

// command says what argv runs; ok is false when rig-relay is no part of it. A
// wrapped command is never read in full: runs holds what is written out.
func command(argv []string, wd string) (runs []invocation, ok bool) {
	if len(argv) == 0 {
		return nil, false
	}
	program := filepath.Base(argv[0])
	if program == binary && !isScript(argv[0], wd) {
		if len(argv) > 1 && argv[1] == "run" {
			return []invocation{{args: argv[2:]}}, true
		}
		return nil, false
	}
	add := func(words []string) {
		if args, found := afterRun(words); found {
			runs = append(runs, invocation{args, true})
		}
	}
	add(argv)
	named := strings.HasPrefix(program, binary) && slices.Contains(argv[1:], "run")
	for _, text := range texts(argv, wd) {
		named = named || strings.Contains(text, binary)
		for _, words := range segments(text) {
			add(words)
		}
	}
	return runs, named || len(runs) > 0
}

// maxDepth bounds the scripts followed from the one a service starts.
const maxDepth = 4

var (
	shells       = []string{"sh", "bash", "zsh", "dash", "ksh", "ash", "csh", "tcsh", "fish"}
	interpreters = []string{"python", "python3", "ruby", "perl", "node"}
	// leads run the command that follows them.
	leads = []string{"exec", "nohup", "env", "command", "nice", "time", "caffeinate", "setsid", "stdbuf", ".", "source",
		"do", "then", "else", "elif", "while", "until", "if", "{", "!"}
	// passed over between a lead and its command: options, variables, numbers.
	passed = regexp.MustCompile(`^-|^\w+=|^\d+$`)
	// redirect is dropped with its file, which is not run.
	redirect = regexp.MustCompile(`[0-9&]*(>>?|<)(&[0-9-]|[ \t]*("[^"\n]*"|'[^'\n]*'|[^ \t\n;&|<>()"']+))`)
)

// texts is what argv runs as text: the -c line of a shell, the script it starts
// and the scripts those run by full path. No other argument is opened, as it
// may be a login file.
func texts(argv []string, wd string) (out []string) {
	seen := map[string]bool{}
	var start func(words []string, depth int)
	walk := func(text string, depth int) {
		for _, words := range segments(text) {
			start(words, depth)
		}
	}
	read := func(path string, depth int, shell bool) {
		if !filepath.IsAbs(path) {
			path = filepath.Join(wd, path)
		}
		if depth >= maxDepth || seen[path] {
			return
		}
		seen[path] = true
		text, ok := scriptText(path)
		if !ok {
			return
		}
		out = append(out, text)
		// The lines of another language are not commands.
		if first, _, _ := strings.Cut(text, "\n"); shell && (!strings.HasPrefix(first, "#!") || strings.Contains(first, "sh")) {
			walk(text, depth+1)
		}
	}
	// depth 0 is argv itself; deeper, only a full path is followed.
	start = func(words []string, depth int) {
		for len(words) > 0 && (slices.Contains(leads, filepath.Base(words[0])) || passed.MatchString(words[0])) {
			words = words[1:]
		}
		if len(words) == 0 {
			return
		}
		base := filepath.Base(words[0])
		shell := slices.Contains(shells, base)
		if !shell && !slices.Contains(interpreters, base) {
			// A bare name is looked up in PATH, not in the working folder.
			if filepath.IsAbs(words[0]) || depth == 0 && strings.Contains(words[0], "/") {
				read(words[0], depth, true)
			}
			return
		}
		flags := "c"
		if !shell {
			flags = "ce"
		}
		inline, i := false, 1
		for ; i < len(words) && len(words[i]) > 1 && (words[i][0] == '-' || words[i][0] == '+'); i++ {
			o := words[i]
			inline = inline || o[0] == '-' && o[1] != '-' && strings.ContainsAny(o, flags)
			if o == "-o" || o == "+o" {
				i++
			}
		}
		switch {
		case i >= len(words):
		case inline:
			out = append(out, words[i])
			if shell {
				walk(words[i], depth+1)
			}
		case depth == 0 || filepath.IsAbs(words[i]):
			read(words[i], depth, shell)
		}
	}
	start(argv, 0)
	return out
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

// scriptText reads path when it is a text file.
func scriptText(path string) (string, bool) {
	data, err := readRegular(path)
	if err != nil || bytes.IndexByte(data, 0) >= 0 {
		return "", false
	}
	return string(data), true
}

// isScript reports whether the program argv starts is a text file, not a binary.
func isScript(path, wd string) bool {
	if !strings.Contains(path, "/") {
		return false
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(wd, path)
	}
	_, ok := scriptText(path)
	return ok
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
