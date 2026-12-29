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
	wrapped bool     // something stands around it
}

// command says what argv runs: each `rig-relay run` in it or in a script it
// runs. partial means a wrapper does something that is not read. ok is false
// for any other program.
func command(argv []string, wd string) (runs []invocation, partial, ok bool) {
	if len(argv) == 0 {
		return nil, false, false
	}
	if filepath.Base(argv[0]) == binary && !isScript(argv[0], wd) {
		if len(argv) > 1 && argv[1] == "run" {
			return []invocation{{args: argv[2:]}}, false, true
		}
		return nil, false, false
	}
	add := func(found ...[]string) {
		for _, args := range found {
			runs = append(runs, invocation{args, true})
		}
	}
	if rest, found := afterRun(argv); found {
		add(rest)
		before := argv[:len(argv)-len(rest)]
		partial = slices.ContainsFunc(before, func(w string) bool { return strings.Contains(w, "=") })
	}
	texts, scripts := programs(argv, wd)
	// An argument that holds a command line, then each script.
	for _, a := range argv {
		found, unread := scan(a)
		add(found...)
		partial = partial || unread && (len(found) > 0 || slices.Contains(texts, a))
	}
	for _, text := range scripts {
		found, unread := scan(text)
		add(found...)
		partial = partial || unread
	}
	if len(runs) > 0 {
		return runs, partial, true
	}
	// A wrapper that hides the words: by its own name, or by what it says.
	named := strings.HasPrefix(filepath.Base(argv[0]), binary) && slices.Contains(argv[1:], "run")
	mentions := slices.ContainsFunc(scripts, func(t string) bool { return strings.Contains(t, binary) })
	return nil, true, named || mentions
}

var (
	redirect = regexp.MustCompile(`[0-9&]*>>?(&[0-9-]|[ \t]*("[^"]*"|'[^']*'|[^ \t;&|<>()"']+))`)
	// leads may stand before a command without changing what it sends.
	leads = []string{"exec", "nohup", "env", "command", "nice", "time", "do", "then", "else", "while", "until", "if", "{", "!"}
	// harmless commands start no relay and change nothing it reads.
	harmless = []string{"set", "echo", "sleep", "exit", "true", ":", "wait", "ulimit", "umask", "done", "fi", "}"}
)

// segments is each command of text, as words.
func segments(text string) [][]string {
	var out [][]string
	for _, line := range strings.Split(strings.ReplaceAll(text, "\\\n", " "), "\n") {
		words := shellWords(redirect.ReplaceAllString(line, " "))
		for {
			end := slices.Index(words, operator)
			if end < 0 {
				break
			}
			out, words = append(out, words[:end]), words[end+1:]
		}
		out = append(out, words)
	}
	return slices.DeleteFunc(out, func(s []string) bool { return len(s) == 0 })
}

func isLead(w string) bool { return slices.Contains(leads, w) }

// scan reads shell text. unread means it has a command that may send, or may
// change what is sent, and is not understood.
func scan(text string) (found [][]string, unread bool) {
	for _, words := range segments(text) {
		i := 0
		for i < len(words) && isLead(words[i]) {
			i++
		}
		words = words[i:]
		if rest, ok := afterRun(words); ok {
			found = append(found, rest)
			// Only the program itself may stand before `run`.
			unread = unread || len(words)-len(rest) > 2
			continue
		}
		switch {
		case len(words) == 0 || slices.Contains(harmless, words[0]):
		case words[0] == "export" && !slices.ContainsFunc(words[1:], func(w string) bool { return !strings.HasPrefix(w, "PATH=") }):
		default:
			unread = true
		}
	}
	return found, unread
}

// afterRun finds `rig-relay run` in words and returns what follows it, up to a
// shell operator.
func afterRun(words []string) ([]string, bool) {
	for i := 0; i+1 < len(words); i++ {
		if filepath.Base(words[i]) != binary || words[i+1] != "run" {
			continue
		}
		rest := words[i+2:]
		if end := slices.Index(rest, operator); end >= 0 {
			rest = rest[:end]
		}
		return rest, true
	}
	return nil, false
}

// scriptText reads path as a script. Without needBang it need not start "#!",
// as when a shell is given its name.
func scriptText(path, wd string, needBang bool) (string, bool) {
	if !filepath.IsAbs(path) {
		path = filepath.Join(wd, path)
	}
	data, err := readRegular(path)
	if err != nil || needBang && !bytes.HasPrefix(data, []byte("#!")) || bytes.IndexByte(data, 0) >= 0 {
		return "", false
	}
	return string(data), true
}

func isScript(path, wd string) bool {
	_, ok := scriptText(path, wd, true)
	return ok
}

var (
	shells       = []string{"sh", "bash", "zsh", "dash", "ksh", "ash", "csh", "tcsh", "fish"}
	interpreters = []string{"python", "python3", "ruby", "perl", "node"}
)

// programs finds what argv runs: the command lines given to a shell, and the
// text of each script. It opens a file only when the file is run: argv[0], the
// operand of a shell or interpreter, a command in a shell's command line, and
// any executable. Another argument may be a login file, so it is never opened.
func programs(argv []string, wd string) (texts, scripts []string) {
	seen := map[string]bool{}
	open := func(path string, needBang bool) {
		if text, ok := scriptText(path, wd, needBang); ok && !seen[path] {
			seen[path] = true
			scripts = append(scripts, text)
		}
	}
	executables := func(words []string) {
		for i, w := range words {
			if i > 0 && strings.TrimLeft(words[i-1], "-") == "store-file" || !strings.Contains(w, "/") {
				continue
			}
			p := w
			if !filepath.IsAbs(p) {
				p = filepath.Join(wd, p)
			}
			if st, err := os.Stat(p); err == nil && st.Mode()&0o111 != 0 {
				open(w, true)
			}
		}
	}
	var operands func(words []string)
	operands = func(words []string) {
		for i, w := range words {
			base := filepath.Base(w)
			shell := slices.Contains(shells, base)
			if !shell && !slices.Contains(interpreters, base) {
				continue
			}
			command, j := false, i+1
			for ; j < len(words) && len(words[j]) > 1 && (words[j][0] == '-' || words[j][0] == '+'); j++ {
				o := words[j]
				command = command || o[0] == '-' && o[1] != '-' && strings.Contains(o, "c")
				if o == "-o" || o == "+o" {
					j++
				}
			}
			switch {
			case j >= len(words):
			case !command:
				open(words[j], false)
			case shell:
				texts = append(texts, words[j])
				for _, seg := range segments(words[j]) {
					for len(seg) > 0 && (isLead(seg[0]) || strings.Contains(seg[0], "=")) {
						seg = seg[1:]
					}
					// A bare name is looked up in PATH, not in the working folder.
					if len(seg) > 0 && strings.Contains(seg[0], "/") && filepath.Base(seg[0]) != binary {
						if !slices.Contains(shells, filepath.Base(seg[0])) {
							open(seg[0], false)
						}
					}
					executables(seg)
					operands(seg)
				}
			}
			return
		}
	}
	open(argv[0], true)
	executables(argv)
	operands(argv)
	return texts, scripts
}

// operator stands for any of the shell's control operators.
const operator = ";"

// shellWords splits text roughly as a shell does. It expands nothing.
func shellWords(text string) []string {
	var out []string
	var word strings.Builder
	var quote rune
	started := false
	end := func() {
		if started {
			out = append(out, word.String())
		}
		word.Reset()
		started = false
	}
	for _, r := range text {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				word.WriteRune(r)
			}
		case r == '\'' || r == '"':
			quote, started = r, true
		case r == ' ' || r == '\t' || r == '\n' || r == '\r':
			end()
		case strings.ContainsRune(";&|()<>", r):
			end()
			out = append(out, operator)
		case r == '#' && !started:
			end()
			return out
		default:
			word.WriteRune(r)
			started = true
		}
	}
	end()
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
