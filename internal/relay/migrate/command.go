package migrate

import (
	"bytes"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

const binary = "rig-relay"

// command says what argv runs. args are the words after `run`; wrapped means
// something stands around the command. ok is false for any other program.
func command(argv []string, wd string) (args []string, wrapped, ok bool) {
	if len(argv) == 0 {
		return nil, false, false
	}
	scripts := scriptsOf(argv, wd)
	if filepath.Base(argv[0]) == binary && !isScript(argv[0], wd) {
		if len(argv) > 1 && argv[1] == "run" {
			return argv[2:], false, true
		}
		return nil, false, false
	}
	// The words as they are, then as a shell would split them, then each script.
	if rest, found := afterRun(argv); found {
		return rest, true, true
	}
	for _, a := range argv {
		if rest, found := afterRun(shellWords(a)); found {
			return rest, true, true
		}
	}
	for _, text := range scripts {
		for _, line := range strings.Split(strings.ReplaceAll(text, "\\\n", " "), "\n") {
			if rest, found := afterRun(shellWords(line)); found {
				return rest, true, true
			}
		}
	}
	// A wrapper that hides the words: by its own name, or by what it says.
	named := strings.HasPrefix(filepath.Base(argv[0]), binary) && slices.Contains(argv[1:], "run")
	mentions := slices.ContainsFunc(scripts, func(t string) bool { return strings.Contains(t, binary) })
	return nil, true, named || mentions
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

func scriptText(path, wd string) (string, bool) {
	if !filepath.IsAbs(path) {
		if !strings.ContainsRune(path, filepath.Separator) {
			return "", false // looked up on PATH, not a file here
		}
		path = filepath.Join(wd, path)
	}
	data, err := readRegular(path)
	if err != nil || !bytes.HasPrefix(data, []byte("#!")) {
		return "", false
	}
	return string(data), true
}

func isScript(path, wd string) bool {
	_, ok := scriptText(path, wd)
	return ok
}

// scriptsOf is the text of every script argv names.
func scriptsOf(argv []string, wd string) []string {
	var out []string
	for _, a := range argv {
		if text, ok := scriptText(a, wd); ok {
			out = append(out, text)
		}
	}
	return out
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
