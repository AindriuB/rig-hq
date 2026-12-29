package migrate

import (
	"bytes"
	"errors"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/AindriuB/rig-hq/internal/relay/install"
)

// systemdEntries reads every service unit of the user folder, with its timers.
func systemdEntries(env install.Env) ([]entry, error) {
	h := env.Getenv("HOME")
	if !filepath.IsAbs(h) {
		return nil, errors.New("HOME is not set to an absolute path")
	}
	config := env.Getenv("XDG_CONFIG_HOME")
	if !filepath.IsAbs(config) {
		config = filepath.Join(h, ".config")
	}
	dir := filepath.Join(config, "systemd", "user")
	names, err := filesIn(dir, ".service")
	if err != nil {
		return nil, err
	}
	timers, err := timersIn(dir)
	if err != nil {
		return nil, err
	}
	var out []entry
	for _, name := range names {
		path := filepath.Join(dir, name)
		e := entry{file: path, name: name, wd: h}
		data, link, err := readEntry(path)
		if link {
			e.problems = append(e.problems, isSymlink)
		}
		var u unitFile
		if err == nil {
			u = parseUnit(string(data))
			err = serviceEntry(u, env, h, &e)
		}
		if err != nil {
			if bytes.Contains(data, []byte(binary)) || namesBinary(path) {
				e.names = true
				out = append(out, e)
			}
			continue
		}
		if strings.Contains(name, "@.") {
			e.problems = append(e.problems, "it is a template unit")
		}
		if hasDropIn(dir, name) {
			e.hidden = true
			e.problems = append(e.problems, "it has a drop-in")
		}
		for _, t := range timers {
			if t.pattern != nil && t.pattern.MatchString(name) {
				e.problems = append(e.problems, "a timer may start it, named with a % specifier that is not read")
			}
			if t.unit != name {
				continue
			}
			e.timers, e.timerFiles = append(e.timers, t.name), append(e.timerFiles, t.file)
			if t.link {
				e.problems = append(e.problems, "its timer file is a symbolic link")
			}
			if t.bad {
				e.problems = append(e.problems, "its timer cannot be read")
			}
			if hasDropIn(dir, t.name) {
				e.problems = append(e.problems, "its timer has a drop-in")
			}
		}
		out = append(out, e)
	}
	return out, nil
}

type timer struct {
	name, file, unit string
	pattern          *regexp.Regexp // set in place of unit when it cannot be expanded
	link, bad        bool
}

// timerUnit is what Unit= names in the timer called name. With a specifier that
// cannot be expanded it gives a pattern of the names it may stand for.
func timerUnit(v, name string) (string, *regexp.Regexp) {
	stem := strings.TrimSuffix(name, ".timer")
	prefix, _, _ := strings.Cut(stem, "@")
	known := map[byte]string{'%': "%", 'N': stem, 'p': prefix}
	var unit, pattern strings.Builder
	all := true
	for i := 0; i < len(v); i++ {
		s := v[i : i+1]
		if v[i] == '%' && i+1 < len(v) {
			i++
			var ok bool
			if s, ok = known[v[i]]; !ok {
				all = false
				pattern.WriteString(".*")
				continue
			}
		}
		unit.WriteString(s)
		pattern.WriteString(regexp.QuoteMeta(s))
	}
	if all {
		return unit.String(), nil
	}
	return "", regexp.MustCompile("^" + pattern.String() + "$")
}

func timersIn(dir string) ([]timer, error) {
	names, err := filesIn(dir, ".timer")
	if err != nil {
		return nil, err
	}
	var out []timer
	for _, name := range names {
		t := timer{name: name, file: filepath.Join(dir, name), unit: strings.TrimSuffix(name, ".timer") + ".service"}
		data, link, err := readEntry(t.file)
		t.link, t.bad = link, err != nil
		if v := parseUnit(string(data)).last("Timer", "Unit"); v != "" {
			t.unit, t.pattern = timerUnit(v, name)
		}
		out = append(out, t)
	}
	return out, nil
}

// hasDropIn looks in every drop-in folder of the user folder that applies to
// unit: its own, those of its dash prefixes and that of its type.
func hasDropIn(dir, unit string) bool {
	ext := filepath.Ext(unit)
	folders := []string{unit + ".d", strings.TrimPrefix(ext, ".") + ".d"}
	base := strings.TrimSuffix(unit, ext)
	for i, r := range base {
		if r == '-' {
			folders = append(folders, base[:i+1]+ext+".d")
		}
	}
	return slices.ContainsFunc(folders, func(f string) bool {
		conf, err := filesIn(filepath.Join(dir, f), ".conf")
		return err != nil || len(conf) > 0
	})
}

type setting struct{ section, key, value string }

type unitFile []setting

// last is the value of the last assignment of key.
func (u unitFile) last(section, key string) string {
	v := ""
	for _, s := range u {
		if s.section == section && s.key == key {
			v = s.value
		}
	}
	return v
}

func parseUnit(text string) unitFile {
	var out unitFile
	section, pending := "", ""
	// systemd passes over a byte order mark.
	for _, line := range strings.Split(strings.TrimPrefix(text, "\ufeff"), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasSuffix(line, `\`) {
			pending += strings.TrimSuffix(line, `\`) + " "
			continue
		}
		line, pending = pending+line, ""
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = line[1 : len(line)-1]
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok {
			out = append(out, setting{section, strings.TrimSpace(k), strings.TrimSpace(v)})
		}
	}
	return out
}

// unitWords splits a value into words, removing quotes and escapes. quoted
// marks words that had any.
func unitWords(v string) (words []string, quoted []bool, err error) {
	var word strings.Builder
	var quote byte
	started, was := false, false
	end := func() {
		if started {
			words, quoted = append(words, word.String()), append(quoted, was)
		}
		word.Reset()
		started, was = false, false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		switch {
		// parseUnit leaves no value ending in a backslash: it joins the next line.
		case c == '\\' && i+1 < len(v):
			i++
			switch v[i] {
			case '\\', '"', '\'':
				word.WriteByte(v[i])
			case 's':
				word.WriteByte(' ')
			default:
				return nil, nil, errors.New("an escape that is not read")
			}
			started, was = true, true
		case quote != 0:
			if c == quote {
				quote = 0
			} else {
				word.WriteByte(c)
			}
		case c == '"' || c == '\'':
			quote, started, was = c, true, true
		case c == ' ' || c == '\t':
			end()
		default:
			word.WriteByte(c)
			started = true
		}
	}
	if quote != 0 {
		return nil, nil, errors.New("a quote that is not closed")
	}
	end()
	return words, quoted, nil
}

// specifiers expands %% and %h; known is false when the word uses another.
func specifiers(w, home string) (out string, known bool) {
	var b strings.Builder
	known = true
	for i := 0; i < len(w); i++ {
		if w[i] != '%' || i+1 >= len(w) {
			b.WriteByte(w[i])
			continue
		}
		i++
		switch w[i] {
		case '%':
			b.WriteByte('%')
		case 'h':
			b.WriteString(home)
		default:
			known = false
			b.WriteString(w[i-1 : i+1])
		}
	}
	return b.String(), known
}

// serviceEntry reads [Service] into e. An error means the file cannot be parsed.
func serviceEntry(u unitFile, env install.Env, home string, e *entry) error {
	// starts are the commands of ExecStart; others, by key, those of the other
	// Exec lines.
	var starts [][]string
	others := map[string][]string{}
	problem := func(p string) {
		if !slices.Contains(e.problems, p) {
			e.problems = append(e.problems, p)
		}
	}
	// unread is a problem that leaves part of what is run unknown.
	unread := func(p string) {
		e.hidden = true
		problem(p)
	}
	e.env = map[string]string{}
	expand := func(w string) string {
		out, known := specifiers(w, home)
		if !known {
			unread("it uses a % specifier that is not read")
		}
		return out
	}
	// split reads the commands of one Exec line. renamed means "@" runs a program
	// of another name under the name rig-relay.
	split := func(value string) (commands [][]string, renamed bool, err error) {
		words, quoted, err := unitWords(value)
		if err != nil {
			return nil, false, err
		}
		var argv []string
		named := false // the next word is only the name the program is given
		for i, w := range words {
			mark := ""
			if w == ";" && !quoted[i] {
				commands, argv, named = append(commands, argv), nil, false
				continue
			}
			if named {
				named = false
				renamed = renamed || filepath.Base(argv[0]) != binary && strings.Contains(w, binary)
				continue
			}
			if len(argv) == 0 {
				bare := strings.TrimLeft(w, "-+!@:|")
				prefix := w[:len(w)-len(bare)]
				if strings.ContainsAny(prefix, "@:|") {
					problem("its ExecStart has a prefix that is not read")
				}
				w, named = bare, strings.Contains(prefix, "@")
			} else {
				// systemd takes $$ for $ and expands any other use of it.
				if strings.Contains(strings.ReplaceAll(w, "$$", ""), "$") {
					unread("its ExecStart uses a variable")
					mark = unreadMark
				}
				w = strings.ReplaceAll(w, "$$", "$")
				if _, known := specifiers(w, home); !known {
					mark = unreadMark
				}
			}
			argv = append(argv, expand(w)+mark)
		}
		return append(commands, argv), renamed, nil
	}
	for _, s := range u {
		if s.section == "Install" && (s.key == "WantedBy" || s.key == "RequiredBy") && s.value != "" {
			e.installable = true
		}
		if s.section != "Service" {
			continue
		}
		switch s.key {
		case "EnvironmentFile":
			if s.value != "" {
				unread("it has an EnvironmentFile")
				// byVariable: a file so named may set what is run.
				e.env["EnvironmentFile"] = expand(s.value)
			}
		case "WorkingDirectory":
			wd := expand(strings.TrimPrefix(s.value, "-"))
			if filepath.IsAbs(wd) {
				e.wd = wd
			}
		case "Environment":
			if s.value == "" {
				clear(e.env)
				continue
			}
			words, _, err := unitWords(s.value)
			if err != nil {
				return err
			}
			for _, w := range words {
				if k, v, ok := strings.Cut(expand(w), "="); ok {
					e.env[k] = v
				}
			}
		case "ExecStart":
			if s.value == "" {
				starts = nil
				continue
			}
			commands, renamed, err := split(s.value)
			if err != nil {
				return err
			}
			if renamed {
				e.names, e.hidden = true, true
			}
			starts = append(starts, commands...)
		default:
			if strings.HasPrefix(s.key, "Exec") {
				if s.value == "" {
					delete(others, s.key)
					continue
				}
				others[s.key] = append(others[s.key], s.value)
			}
		}
	}
	// The commands that run rig-relay, if any, decide what the unit is.
	logins := loginFolders("linux", env, e.env)
	for _, argv := range starts {
		if e.byVariable(argv) {
			e.names, e.hidden = true, true
		}
		if _, ok := command(argv, e.wd, logins); ok {
			e.argvs = append(e.argvs, argv)
		}
	}
	several := len(starts) > 1
	// Another line counts only when it starts a relay; what it holds otherwise
	// says nothing about the unit.
	for _, key := range slices.Sorted(maps.Keys(others)) {
		for _, value := range others[key] {
			problems, hidden := slices.Clone(e.problems), e.hidden
			commands, renamed, err := split(value)
			found := false
			for _, argv := range commands {
				renamed = renamed || e.byVariable(argv)
				if _, ok := command(argv, e.wd, logins); ok {
					e.argvs, found = append(e.argvs, argv), true
				}
			}
			if !found {
				e.problems, e.hidden = problems, hidden
			}
			if renamed || err != nil && strings.Contains(value, binary) {
				found, e.hidden, e.names = true, true, true
			}
			several = several || found
		}
	}
	if several {
		problem("it has several commands")
	}
	return nil
}
