package migrate

import (
	"bytes"
	"errors"
	"path/filepath"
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
			err = serviceEntry(u, h, &e)
		}
		if err != nil {
			if bytes.Contains(data, []byte(binary)) || data == nil && namesBinary(path) {
				e.unreadable = namesRig
				out = append(out, e)
			}
			continue
		}
		if strings.Contains(name, "@.") {
			e.problems = append(e.problems, "it is a template unit")
		}
		if hasDropIn(dir, name) {
			e.problems = append(e.problems, "it has a drop-in")
		}
		for _, t := range timers {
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
	link, bad        bool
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
			t.unit = v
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
	for _, line := range strings.Split(text, "\n") {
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
func serviceEntry(u unitFile, home string, e *entry) error {
	var commands [][]string
	problem := func(p string) {
		if !slices.Contains(e.problems, p) {
			e.problems = append(e.problems, p)
		}
	}
	e.env = map[string]string{}
	expand := func(w string) string {
		out, known := specifiers(w, home)
		if !known {
			problem("it uses a % specifier that is not read")
		}
		return out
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
				problem("it has an EnvironmentFile")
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
				commands = nil
				continue
			}
			words, quoted, err := unitWords(s.value)
			if err != nil {
				return err
			}
			var argv []string
			for i, w := range words {
				if w == ";" && !quoted[i] {
					commands, argv = append(commands, argv), nil
					continue
				}
				if len(argv) == 0 {
					w = strings.TrimLeft(w, "-+!")
					if strings.HasPrefix(w, "@") || strings.HasPrefix(w, ":") {
						problem("its ExecStart has a prefix that is not read")
						w = strings.TrimLeft(w, "@:-+!")
					}
				} else {
					// systemd takes $$ for $ and expands any other use of it.
					if strings.Contains(strings.ReplaceAll(w, "$$", ""), "$") {
						problem("its ExecStart uses a variable")
					}
					w = strings.ReplaceAll(w, "$$", "$")
				}
				argv = append(argv, expand(w))
			}
			commands = append(commands, argv)
		}
	}
	// The command that runs rig-relay, if any, decides what the unit is.
	for _, argv := range commands {
		if _, _, ok := command(argv, e.wd); ok {
			e.argv = argv
			break
		}
	}
	if e.argv != nil && len(commands) > 1 {
		problem("it has several commands")
	}
	return nil
}
