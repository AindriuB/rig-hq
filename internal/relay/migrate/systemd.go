package migrate

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/AindriuB/rig-hq/internal/relay/install"
)

// systemRoot is replaced by a test, so that no system folder of this machine is
// read.
var systemRoot = "/"

// written holds each setting install writes in a kind of unit, and the values
// it writes: any, where they come from the clone or the command's flags.
type written map[string]*regexp.Regexp

func values(settings map[string]string) written {
	w := written{}
	for name, v := range settings {
		w[name] = regexp.MustCompile("^(?:" + v + ")$")
	}
	return w
}

var (
	writtenService = values(map[string]string{
		"[Unit] Description":    ".*",
		"[Service] Type":        "oneshot",
		"[Service] ExecStart":   ".*",
		"[Service] Environment": ".*",
		"[Service] Restart":     "on-failure",
		"[Service] RestartSec":  "30",
		"[Install] WantedBy":    `default\.target`,
	})
	writtenTimer = values(map[string]string{
		"[Unit] Description":      ".*",
		"[Timer] OnBootSec":       "1min",
		"[Timer] OnUnitActiveSec": "[0-9]+s",
		"[Install] WantedBy":      `timers\.target`,
	})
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
	dirs := userUnitDirs(env, h, config)
	names, err := filesIn(dir, ".service")
	if err != nil {
		return nil, err
	}
	timers, err := timersIn(dir, dirs)
	if err != nil {
		return nil, err
	}
	var out []entry
	for _, name := range names {
		path := filepath.Join(dir, name)
		e := entry{file: path, name: name}
		data, link, err := readEntry(path)
		if link {
			e.problems = append(e.problems, isSymlink)
		}
		named := namesRelay(data, path)
		e.mentions = textNamesRelay(data, name)
		e.inText = textNamesRelay(data)
		// Also for a unit that is not read: its timers are asked about.
		var lacking []string
		for _, t := range timers {
			switch {
			case slices.Contains(t.units, name):
				e.timers, e.timerFiles = append(e.timers, t.name), append(e.timerFiles, t.file)
				e.problems = append(e.problems, t.problems...)
				lacking = append(lacking, t.lacking...)
			case t.unknown:
				e.problems = append(e.problems, "a timer may start it, and what that timer starts cannot be read")
			}
		}
		if err != nil {
			e.opaque, e.hides = true, true
			e.unread, e.problems = named, append(e.problems, namesRig)
			out = append(out, e)
			continue
		}
		u, lineNotRead := readUnit(string(data), writtenService, &e.problems)
		e.hides = lineNotRead
		serviceEntry(u, &e)
		if strings.Contains(name, "@") {
			e.problems = append(e.problems, "it is a template or instance unit")
		}
		if hasDropIn(dirs, name) {
			e.problems = append(e.problems, "it has a drop-in")
			e.hides = true
		}
		// What a timer lacks and what checkMode reports say nothing about what
		// the unit runs.
		e.unread = named && len(e.problems) > 0
		e.problems = append(e.problems, lacking...)
		checkMode(u, &e)
		out = append(out, e)
	}
	return out, nil
}

// checkMode reports what install writes only for a service with a timer, or
// only for one without.
func checkMode(u []setting, e *entry) {
	has := func(name string) bool {
		return slices.ContainsFunc(u, func(s setting) bool { return s.name == name })
	}
	if len(e.timers) == 0 {
		// Without it a unit linked by hand cannot be enabled again.
		if !slices.ContainsFunc(u, func(s setting) bool { return s.name == "[Install] WantedBy" && s.value == "default.target" }) {
			e.problems = append(e.problems, "it has no [Install] WantedBy=default.target")
		}
		if has("[Service] Type") {
			e.problems = append(e.problems, "it has [Service] Type, which rig-relay install writes only with a timer")
		}
		return
	}
	for _, name := range []string{"[Service] Restart", "[Service] RestartSec", "[Install] WantedBy"} {
		if has(name) {
			e.problems = append(e.problems, "it has "+name+noWrite+" with a timer")
		}
	}
}

type timer struct {
	name, file string
	// units are the services it may start: that of its own name, and each that
	// a Unit= names.
	units    []string
	unknown  bool // it may start another, which cannot be read
	problems []string
	// lacking names what install writes in a timer and this one does not have.
	lacking []string
}

func timersIn(dir string, dirs []string) ([]timer, error) {
	names, err := filesIn(dir, ".timer")
	if err != nil {
		return nil, err
	}
	var out []timer
	for _, name := range names {
		t := timer{name: name, file: filepath.Join(dir, name), units: []string{strings.TrimSuffix(name, ".timer") + ".service"}}
		data, link, err := readEntry(t.file)
		if link {
			t.problems = append(t.problems, "its timer file is a symbolic link")
		}
		if err != nil {
			t.problems = append(t.problems, "its timer cannot be read")
		}
		var refused []string
		u, _ := readUnit(string(data), writtenTimer, &refused)
		// Without one of these the timer is not enabled again, or does not fire.
		for _, want := range []string{"[Timer] OnBootSec", "[Timer] OnUnitActiveSec", "[Install] WantedBy"} {
			if err == nil && !slices.ContainsFunc(u, func(s setting) bool { return s.name == want }) {
				t.lacking = append(t.lacking, "its timer has no "+want)
			}
		}
		for _, s := range u {
			if s.name == "[Timer] Unit" {
				t.units = append(t.units, s.value)
				t.unknown = t.unknown || strings.ContainsAny(s.value, `%\`)
			}
		}
		t.unknown = t.unknown || mayHideALine(string(data))
		for _, p := range refused {
			t.problems = append(t.problems, "in its timer, "+p)
		}
		if hasDropIn(dirs, name) {
			t.problems = append(t.problems, "its timer has a drop-in")
		}
		out = append(out, t)
	}
	return out, nil
}

// mayHideALine reports what may make systemd see a Unit= that is not read
// here: a continued line with more to join, or a byte that may end a line. A
// backslash or U+0085 within a Description does neither.
func mayHideALine(text string) bool {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		if strings.HasSuffix(strings.TrimRight(line, " \t\r"), `\`) && i+1 < len(lines) && strings.TrimSpace(lines[i+1]) != "" {
			return true
		}
	}
	return strings.ContainsFunc(text, func(r rune) bool { return r < ' ' && r != '\n' && r != '\t' })
}

// userUnitDirs are the folders systemd reads for a user unit and its drop-ins.
func userUnitDirs(env install.Env, h, config string) []string {
	xdg := func(name, or string) string {
		if x := env.Getenv(name); filepath.IsAbs(x) {
			return x
		}
		return or
	}
	data := xdg("XDG_DATA_HOME", filepath.Join(h, ".local", "share"))
	runtime := xdg("XDG_RUNTIME_DIR", filepath.Join(systemRoot, "run", "user", strconv.Itoa(os.Getuid())))
	var out []string
	add := func(base string, names ...string) {
		for _, n := range names {
			out = append(out, filepath.Join(base, "systemd", n))
		}
	}
	add(config, "user", "user.control")
	add(data, "user")
	add(runtime, "user", "user.control", "transient", "generator.early", "generator", "generator.late")
	for _, d := range []string{"etc", "etc/xdg", "run", "usr/local/share", "usr/share", "usr/local/lib", "usr/lib"} {
		add(filepath.Join(systemRoot, d), "user")
	}
	return out
}

// hasDropIn looks in every drop-in folder of dirs that applies to unit: its own,
// those of its dash prefixes and that of its type. No file in one is read.
func hasDropIn(dirs []string, unit string) bool {
	ext := filepath.Ext(unit)
	typeWide := strings.TrimPrefix(ext, ".") + ".d"
	// A distribution ships type-wide drop-ins (Fedora's service.d), so under /usr they do not count.
	usr := filepath.Join(systemRoot, "usr") + string(filepath.Separator)
	folders := []string{unit + ".d", typeWide}
	base := strings.TrimSuffix(unit, ext)
	for i, r := range base {
		if r == '-' {
			folders = append(folders, base[:i+1]+ext+".d")
		}
	}
	return slices.ContainsFunc(dirs, func(dir string) bool {
		return slices.ContainsFunc(folders, func(f string) bool {
			if f == typeWide && strings.HasPrefix(dir, usr) {
				return false
			}
			conf, err := filesIn(filepath.Join(dir, f), ".conf")
			return err != nil || len(conf) > 0
		})
	})
}

type setting struct {
	name, value string // name is "[Section] Key"
	line        int
}

// hasControl reports a byte that systemd may take as the end of a line, or
// that install never writes.
func hasControl(text string) bool {
	return strings.ContainsFunc(text, func(r rune) bool { return unicode.IsControl(r) && r != '\n' && r != '\t' })
}

// readUnit reads each line of a unit as it stands, joining none, and adds to
// refused what is not as in w. notRead means that a line may not be what it was
// read as.
func readUnit(text string, w written, refused *[]string) (out []setting, notRead bool) {
	refuse := func(format string, a ...any) { *refused = append(*refused, fmt.Sprintf(format, a...)) }
	if hasControl(text) {
		refuse("it has a control character")
		notRead = true
	}
	// systemd skips a byte order mark.
	text = strings.TrimPrefix(text, "\ufeff")
	section, seen := "", map[string]bool{}
	for i, line := range strings.Split(text, "\n") {
		line = strings.Trim(line, " \t\r")
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		if strings.HasSuffix(line, `\`) {
			refuse("line %d is continued with a backslash", i+1)
			notRead = true
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = line
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			refuse("line %d is not a setting", i+1)
			notRead = true
			continue
		}
		s := setting{section + " " + strings.TrimSpace(k), strings.TrimSpace(v), i + 1}
		out = append(out, s)
		switch want := w[s.name]; {
		case want == nil:
			refuse("it has %s%s", s.name, noWrite)
		case seen[s.name]:
			refuse("it has %s twice", s.name)
		case !want.MatchString(s.value):
			refuse("its %s%s", s.name, notAs)
		case strings.Contains(strings.ReplaceAll(s.value, "%%", ""), "%"):
			refuse("it uses a %% specifier")
		}
		seen[s.name] = true
	}
	return out, notRead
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

// serviceEntry takes from [Service] the commands, ExecStart's first, and
// reports what in them and in Environment is not as install writes it. A
// command is followed past what is refused, to give its pair.
func serviceEntry(u []setting, e *entry) {
	refuse := func(p string) { e.problems = append(e.problems, p) }
	var others [][]string
	for _, s := range u {
		key, ok := strings.CutPrefix(s.name, "[Service] ")
		if !ok || key != "Environment" && !strings.HasPrefix(key, "Exec") {
			continue
		}
		words, quoted, err := unitWords(s.value)
		if err != nil {
			refuse(fmt.Sprintf("line %d cannot be read or parsed", s.line))
			e.opaque, e.hides = true, true
			continue
		}
		if key == "Environment" {
			if len(words) == 0 {
				refuse("its " + s.name + notAs)
			}
			for _, w := range words {
				if name, _, ok := strings.Cut(w, "="); !ok {
					refuse("its " + s.name + notAs)
				} else if name != "PATH" {
					refuse("it sets the variable " + name)
				}
			}
			continue
		}
		var argv []string
		var commands [][]string
		for i, w := range words {
			if w == ";" && !quoted[i] {
				refuse("its " + s.name + " has several commands")
				commands, argv = append(commands, argv), nil
				continue
			}
			if len(argv) == 0 {
				bare := strings.TrimLeft(w, "-+!@:|")
				if bare != w {
					refuse("its " + s.name + " has a prefix")
				}
				w = bare
			}
			// systemd takes $$ for $ and expands any other use of it.
			if strings.Contains(strings.ReplaceAll(w, "$$", ""), "$") {
				refuse("its " + s.name + " uses a variable")
				e.hides = true
			} else {
				w = strings.ReplaceAll(w, "$$", "$")
			}
			e.specifier = e.specifier || strings.Contains(strings.ReplaceAll(w, "%%", ""), "%")
			argv = append(argv, strings.ReplaceAll(w, "%%", "%"))
		}
		commands = append(commands, argv)
		if key == "ExecStart" {
			e.argvs = append(e.argvs, commands...)
		} else {
			others = append(others, commands...)
		}
	}
	e.argvs = append(e.argvs, others...)
}
