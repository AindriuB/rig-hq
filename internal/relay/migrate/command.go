package migrate

import (
	"bytes"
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
	wrapped bool     // argv does not start rig-relay itself
}

// command says what argv runs; ok is false when rig-relay is no part of it. A
// wrapped command is never read in full: runs holds what is written out.
func command(argv []string, wd string, logins []string) (runs []invocation, ok bool) {
	if len(argv) == 0 {
		return nil, false
	}
	never := statAll(logins)
	if filepath.Base(argv[0]) == binary && !isScript(argv[0], wd, never) {
		// A word that systemd fills in may be `run`.
		if len(argv) > 1 && (argv[1] == "run" || strings.Contains(argv[1], unreadMark)) {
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
	scripts, words := texts(argv, wd, never)
	// A program named like it, such as rig-relay.sh, that is given `run` counts too.
	named := namedInWords(words) || strings.HasPrefix(filepath.Base(argv[0]), binary) && slices.Contains(argv[1:], "run")
	for i, text := range slices.Concat(scripts, words) {
		// A script counts by what it holds, a word of argv only by namedInWords.
		named = named || i < len(scripts) && strings.Contains(text, binary)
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
	// shellNames and otherNames are how the name of a script ends.
	shellNames = []string{".sh", ".bash", ".zsh"}
	otherNames = []string{".py", ".rb", ".pl", ".js"}
	// redirect is dropped with its file, which is not run.
	redirect = regexp.MustCompile(`[0-9&]*(>>?|<)(&[0-9-]|[ \t]*("[^"\n]*"|'[^'\n]*'|[^ \t\n;&|<>()"']+))`)
)

// isOne reports whether w names a program of names. A text of several words and
// a folder, such as a repo, only end like one.
func isOne(names []string, w string) bool {
	if !slices.Contains(names, filepath.Base(w)) || strings.ContainsAny(w, " \t\n") {
		return false
	}
	st, err := os.Stat(w)
	return err != nil || !st.IsDir()
}

func isInterpreter(w string) bool { return isOne(interpreters, w) }

func from(wd, path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(wd, path)
}

// assignment is how a word that sets a variable starts.
var assignment = regexp.MustCompile(`^\w+=`)

// namedInWords reports whether a word that holds the name may lead to a relay:
// it sets a variable, or a shell or interpreter is given it. A log's path or a
// folder to make may not; `rig-relay run` itself is found by afterRun.
func namedInWords(words []string) bool {
	given := false
	for _, w := range words {
		if strings.Contains(w, binary) && (given || assignment.MatchString(w)) {
			return true
		}
		given = given || isOne(shells, w) || isInterpreter(w)
	}
	return false
}

// texts is what argv runs as text: the scripts that its words and those scripts
// name, and the words themselves. What is opened goes by what the file is, never by what an
// option means, and never is it a login.
func texts(argv []string, wd string, never []os.FileInfo) (out, words []string) {
	// systemd's mark would become part of the word it ends.
	argv = slices.Clone(argv)
	for i := range argv {
		argv[i] = strings.TrimSuffix(argv[i], unreadMark)
	}
	seen := map[string]bool{}
	// keep adds the files that rig-relay's options name to those never opened.
	keep := func(words []string) {
		for i, w := range words {
			name, value, has := strings.Cut(strings.TrimLeft(w, "-"), "=")
			if !strings.HasPrefix(w, "-") || !slices.Contains(valueFlags, name) {
				continue
			}
			if !has && i+1 < len(words) {
				value = words[i+1]
			}
			// A folder, such as the repo, holds scripts.
			if st, err := os.Stat(from(wd, value)); err == nil && !st.IsDir() {
				never = append(never, st)
			}
		}
	}
	var look func(commands [][]string, depth int)
	// open reads path when it is a script; before is the word in front of it.
	open := func(path, before string, depth int) {
		path = from(wd, path)
		if depth >= maxDepth || seen[path] {
			return
		}
		ext := filepath.Ext(path)
		given := isOne(shells, before) || isInterpreter(before)
		st, err := os.Stat(path)
		// A folder is no script, though it is executable and may hold logins.
		if err != nil || st.IsDir() || !given && st.Mode()&0o111 == 0 && !slices.Contains(shellNames, ext) && !slices.Contains(otherNames, ext) {
			return
		}
		text, ok := scriptText(path, never)
		if !ok {
			// A path among the logins still says that rig-relay is named.
			if within(path, never) {
				out = append(out, path)
			}
			return
		}
		seen[path] = true
		out = append(out, text)
		// The lines of another language are not commands.
		first, _, _ := strings.Cut(text, "\n")
		shebang := strings.HasPrefix(first, "#!")
		if !isInterpreter(before) && (shebang && strings.Contains(first, "sh") || !shebang && !slices.Contains(otherNames, ext)) {
			look(segments(text), depth+1)
		}
	}
	// look follows the full paths of a script; a bare name is looked up in PATH.
	// A quoted text in it, as after "sh -c", is read as lines of it too.
	look = func(commands [][]string, depth int) {
		keep(slices.Concat(commands...))
		for _, words := range commands {
			before, other := "", slices.ContainsFunc(words, isInterpreter)
			for _, w := range words {
				if filepath.IsAbs(w) {
					open(w, before, depth)
				}
				if !other && depth < maxDepth {
					look(segments(w), depth+1)
				}
				before = w
			}
		}
	}
	// Every option is known before the first file is opened.
	keep(argv)
	for _, w := range argv {
		keep(slices.Concat(segments(w)...))
	}
	before := ""
	for i, w := range argv {
		if i > 0 || strings.Contains(w, "/") {
			open(w, before, 0)
		}
		before = w
	}
	look([][]string{argv}, 0)
	return out, argv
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

// scriptText reads path when it is a text file and no login.
func scriptText(path string, never []os.FileInfo) (string, bool) {
	if within(path, never) {
		return "", false
	}
	data, err := readRegular(path)
	if err != nil || bytes.IndexByte(data, 0) >= 0 {
		return "", false
	}
	return string(data), true
}

// within reports whether path is one of never or is inside one of them, as it
// is written or where its links lead.
func within(path string, never []os.FileInfo) bool {
	for _, p := range []string{path, canonical(path)} {
		for {
			st, err := os.Stat(p)
			if err == nil && slices.ContainsFunc(never, func(n os.FileInfo) bool { return os.SameFile(st, n) }) {
				return true
			}
			if p == filepath.Dir(p) {
				break
			}
			p = filepath.Dir(p)
		}
	}
	return false
}

func statAll(paths []string) (out []os.FileInfo) {
	for _, p := range paths {
		if st, err := os.Stat(p); err == nil {
			out = append(out, st)
		}
	}
	return out
}

// isScript reports whether the program argv starts is a text file, not a binary.
func isScript(path, wd string, never []os.FileInfo) bool {
	if !strings.Contains(path, "/") {
		return false
	}
	_, ok := scriptText(from(wd, path), never)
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
