package migrate

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/AindriuB/rig-hq/internal/relay/install"
)

const (
	namesRig  = "it names rig-relay but cannot be read or parsed"
	isSymlink = "its file is a symbolic link"
)

// launchdEntries reads every LaunchAgent plist.
func launchdEntries(env install.Env) ([]entry, error) {
	h := env.Getenv("HOME")
	if !filepath.IsAbs(h) {
		return nil, errors.New("HOME is not set to an absolute path")
	}
	dir := filepath.Join(h, "Library", "LaunchAgents")
	names, err := filesIn(dir, ".plist")
	if err != nil {
		return nil, err
	}
	var out []entry
	for _, name := range names {
		path := filepath.Join(dir, name)
		e := entry{file: path, wd: "/"}
		data, link, err := readEntry(path)
		if link {
			e.problems = append(e.problems, isSymlink)
		}
		var d map[string]any
		if err == nil {
			d, err = parsePlist(data)
		}
		if err == nil {
			err = launchdEntry(d, &e)
		}
		if err != nil {
			if bytes.Contains(data, []byte(binary)) || namesBinary(path) {
				e.names = true
				out = append(out, e)
			}
			continue
		}
		switch {
		case e.name == "":
			e.problems = append(e.problems, "it has no label")
		case !startable(dir, names, e.name, path):
			e.problems = append(e.problems, "it cannot be started again by its label")
		}
		out = append(out, e)
	}
	return out, nil
}

// startable reports whether install's StartService would load this file for
// label: <label>.plist, else the first plist that declares it.
func startable(dir string, names []string, label, path string) bool {
	if own := filepath.Join(dir, label+".plist"); exists(own) {
		return own == path
	}
	want := regexp.MustCompile(`<key>Label</key>\s*<string>` + regexp.QuoteMeta(escapeXML(label)) + `</string>`)
	for _, name := range names {
		p := filepath.Join(dir, name)
		if data, err := readRegular(p); err == nil && want.Match(data) {
			return p == path
		}
	}
	return false
}

// escapeXML matches the escaping install searches for.
var escapeXML = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&apos;").Replace

func exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

// filesIn lists the names in dir with one of the extensions; a missing dir has
// none.
func filesIn(dir string, exts ...string) ([]string, error) {
	all, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, d := range all {
		for _, ext := range exts {
			if !d.IsDir() && filepath.Ext(d.Name()) == ext {
				out = append(out, d.Name())
			}
		}
	}
	return out, nil
}

// readEntry reads a service file and says whether the entry itself is a link.
func readEntry(path string) (data []byte, link bool, err error) {
	st, err := os.Lstat(path)
	if err != nil {
		return nil, false, err
	}
	data, err = readRegular(path)
	return data, st.Mode()&os.ModeSymlink != 0, err
}

// namesBinary reports whether the name of an unread file, or of the file it
// links to, names rig-relay.
func namesBinary(path string) bool {
	target, _ := os.Readlink(path)
	return strings.Contains(filepath.Base(path), binary) || strings.Contains(target, binary)
}

func launchdEntry(d map[string]any, e *entry) error {
	argv, err := stringList(d["ProgramArguments"])
	if err != nil {
		return err
	}
	renamed := false
	if p, ok := d["Program"].(string); ok {
		if len(argv) == 0 {
			argv = []string{p}
		} else {
			// argv[0] is then only the name the program is given.
			renamed = filepath.Base(p) != binary && strings.Contains(argv[0], binary) &&
				len(argv) > 1 && argv[1] == "run"
			argv[0] = p
		}
	}
	e.argvs = [][]string{argv}
	e.name, _ = d["Label"].(string)
	if wd, ok := d["WorkingDirectory"].(string); ok && filepath.IsAbs(wd) {
		e.wd = wd
	}
	e.env = map[string]string{}
	if vars, ok := d["EnvironmentVariables"].(map[string]any); ok {
		for k, v := range vars {
			e.env[k], _ = v.(string)
		}
	}
	e.names = renamed || e.byVariable(argv)
	e.scheduled = d["StartInterval"] != nil || d["StartCalendarInterval"] != nil
	return nil
}

func stringList(v any) ([]string, error) {
	if v == nil {
		return nil, nil
	}
	list, ok := v.([]any)
	if !ok {
		return nil, errors.New("ProgramArguments is not an array")
	}
	out := make([]string, len(list))
	for i, x := range list {
		if out[i], ok = x.(string); !ok {
			return nil, errors.New("ProgramArguments holds something that is not a string")
		}
	}
	return out, nil
}

// parsePlist reads an XML property list whose root is a dictionary. A binary
// plist is an error.
func parsePlist(data []byte) (map[string]any, error) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	var root map[string]any
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		start, ok := tok.(xml.StartElement)
		if !ok || start.Name.Local == "plist" {
			continue
		}
		v, err := plistValue(dec, start)
		if err != nil {
			return nil, err
		}
		if d, ok := v.(map[string]any); ok && root == nil {
			root = d
			continue
		}
		return nil, errors.New("not one dictionary")
	}
	if root == nil {
		return nil, errors.New("not a property list")
	}
	return root, nil
}

// plistValue reads the element that start opened.
func plistValue(dec *xml.Decoder, start xml.StartElement) (any, error) {
	kind := start.Name.Local
	var text strings.Builder
	dict, list, key, hasKey := map[string]any{}, []any{}, "", false
	for {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.CharData:
			text.Write(t)
		case xml.StartElement:
			v, err := plistValue(dec, t)
			if err != nil {
				return nil, err
			}
			switch {
			case kind == "array":
				list = append(list, v)
			case kind != "dict":
				return nil, fmt.Errorf("an element inside <%s>", kind)
			case t.Name.Local == "key":
				key, hasKey = v.(string), true
			case hasKey:
				dict[key], hasKey = v, false
			default:
				return nil, errors.New("a value with no key")
			}
		case xml.EndElement:
			switch kind {
			case "dict":
				return dict, nil
			case "array":
				return list, nil
			case "true", "false":
				return kind == "true", nil
			case "string", "key":
				return text.String(), nil
			case "integer", "real", "date", "data":
				return struct{ scalar string }{text.String()}, nil
			}
			return nil, fmt.Errorf("unknown element <%s>", kind)
		}
	}
}
