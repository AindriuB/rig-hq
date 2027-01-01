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
	absent  bool     // there is no program at its path
}

// isRelay takes release files and kept versions too, such as rig-relay-0.11.1.
func isRelay(program string) bool {
	base := filepath.Base(program)
	return base == binary || strings.HasPrefix(base, binary+"-")
}

// namePrefix begins every label and unit name that install gives.
func namePrefix(goos string) string {
	if goos == "darwin" {
		return "io.github.aindriub.rig-relay."
	}
	return "rig-relay-"
}

// installID is what follows the prefix: install.ID of a repo, or the one
// service's word.
var installID = regexp.MustCompile(`^([0-9a-f]{12}|machine)$`)

// installName reports a label or unit name that install gives.
func installName(goos, name string) bool {
	rest, ok := strings.CutPrefix(name, namePrefix(goos))
	if goos != "darwin" {
		rest = strings.TrimSuffix(rest, ".service")
	}
	return ok && installID.MatchString(rest)
}

// oneService reports the label or unit name of the one service, which is no old
// one.
func oneService(goos, name string) bool {
	return installName(goos, name) && strings.TrimSuffix(strings.TrimPrefix(name, namePrefix(goos)), ".service") == "machine"
}

// another says that every command of e is another program's, so its file is
// never named for the rig-relay in its path or name: a script that an
// interpreter runs from a folder named rig-relay, or a program in a file that
// only has the prefix of install's names and names rig-relay nowhere else.
func another(goos string, e entry) bool {
	if len(e.argvs) == 0 {
		return false
	}
	prefixOnly := strings.HasPrefix(e.name, namePrefix(goos)) && !installName(goos, e.name) && !e.mentions
	for _, argv := range e.argvs {
		if !interpreterScript(argv) && !(prefixOnly && len(argv) > 0) {
			return false
		}
	}
	return true
}

// interpreterScript reports an interpreter that runs a script of a folder named
// rig-relay.
func interpreterScript(argv []string) bool {
	if len(argv) == 0 || !slices.Contains(interpreters, filepath.Base(argv[0])) || isText(argv[:len(argv)-1]) {
		return false
	}
	for _, w := range argv[1:] {
		if !strings.HasPrefix(w, "-") {
			return slices.Contains(strings.Split(filepath.Dir(w), "/"), binary) && !isRelay(w)
		}
	}
	return false
}

// shellExpands reports where a text that a shell runs may not be what is run: it
// has a variable or a command substitution, or a program name that is a pattern
// or has an escape.
func shellExpands(argv []string) bool {
	shell := func(w string) bool { return slices.Contains(shells, filepath.Base(w)) }
	for i, w := range argv {
		if !isText(argv[:i]) || !slices.ContainsFunc(argv[:i], shell) {
			continue
		}
		if strings.ContainsAny(w, "$`") {
			return true
		}
		for _, words := range segments(w) {
			for j := 0; j+1 < len(words); j++ {
				// "[" and "{" alone are a command and a group.
				base := filepath.Base(words[j])
				if words[j+1] == "run" && len(base) > 1 && strings.ContainsAny(base, `*?[{\`) {
					return true
				}
			}
		}
	}
	return false
}

// startsRelay says whether argv[0] is rig-relay. In a file with install's own
// name (own) it may be called anything, if it is given rig-relay's flags.
func startsRelay(argv []string, own bool) bool {
	if len(argv) == 0 {
		return false
	}
	return isRelay(argv[0]) || own && len(argv) > 1 && (argv[1] == "run" || argv[1] == "serve") &&
		len(parseArgs(argv[2:]).problems) == 0
}

// command says what argv runs; ok is false when rig-relay is no part of it. A
// wrapped command is never read in full: runs holds what is written out. No
// script is opened to look for rig-relay.
func command(argv []string, own bool) (runs []invocation, ok bool) {
	if len(argv) == 0 {
		return nil, false
	}
	base := filepath.Base(argv[0])
	starts := startsRelay(argv, own)
	if starts && len(argv) > 1 && argv[1] == "run" {
		script, unseen := programStart(argv[0])
		_, err := os.Stat(argv[0])
		absent := filepath.IsAbs(argv[0]) && errors.Is(err, os.ErrNotExist)
		return []invocation{{args: argv[2:], wrapped: script, unseen: unseen, absent: absent}}, true
	}
	// A wrapper may be named like a release file, such as rig-relay-env, so such
	// a program is read on for a later run. serve is the new service's.
	if starts && (len(argv) < 2 || argv[1] == "serve" || !strings.HasPrefix(base, binary+"-")) {
		return nil, false
	}
	add := func(words []string) {
		if args, found := afterRun(words); found {
			runs = append(runs, invocation{args: args, wrapped: true})
		}
	}
	add(argv)
	// A program named like it, such as rig-relay.sh, that is given `run` counts too.
	program := strings.HasPrefix(base, binary) && slices.Contains(argv[1:], "run")
	named := program
	for i, w := range argv {
		named = named || isText(argv[:i]) && strings.Contains(w, binary)
		for _, words := range segments(w) {
			add(words)
		}
	}
	// Such a program runs a relay, though nothing of its command is read.
	if program && len(runs) == 0 {
		runs = []invocation{{wrapped: true}}
	}
	if starts && len(runs) == 0 {
		return nil, false
	}
	return runs, named || len(runs) > 0
}

var (
	shells       = []string{"sh", "bash", "zsh", "dash", "ksh", "ash", "csh", "tcsh", "fish"}
	interpreters = []string{"python", "python3", "ruby", "perl", "node"}
	// shellCode and otherCode are the options that are followed by a text. Each
	// interpreter has its own: python -E, ruby -c, perl -c and node -c take none.
	shellCode = regexp.MustCompile(`^-[A-Za-z]*c[A-Za-z]*$`)
	otherCode = map[string]*regexp.Regexp{
		"python":  regexp.MustCompile(`^-[A-Za-z]*c$`),
		"python3": regexp.MustCompile(`^-[A-Za-z]*c$`),
		"ruby":    regexp.MustCompile(`^-[A-Za-z]*e$`),
		"perl":    regexp.MustCompile(`^-[A-Za-z]*[eE]$`),
		"node":    regexp.MustCompile(`^(-[A-Za-z]*e|--eval)$`),
	}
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
			otherCode[name] != nil && otherCode[name].MatchString(before[n-1])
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
		if isRelay(words[i]) && words[i+1] == "run" {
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
// be told: install writes a full path, and no other is looked up.
func programStart(program string) (script, unseen bool) {
	if !filepath.IsAbs(program) {
		return false, true
	}
	head, err := readHead(program)
	return string(head) == "#!", err != nil
}

// plain is w when it is written out, or "" when a shell or systemd may read it
// as something else.
func plain(w string) string {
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
