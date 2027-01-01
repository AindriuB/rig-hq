package migrate

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/AindriuB/rig-hq/internal/relay/install"
)

const (
	namesRig  = "it names rig-relay but cannot be read or parsed"
	isSymlink = "its file is a symbolic link"
	noWrite   = ", which rig-relay install does not write"
	notAs     = " is not as rig-relay install writes it"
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
	var parsed []bool
	labels := map[string]int{}
	for _, name := range names {
		path := filepath.Join(dir, name)
		e := entry{file: path}
		data, link, err := readEntry(path)
		if link {
			e.problems = append(e.problems, isSymlink)
		}
		var d map[string]any
		if err == nil {
			d, err = parsePlist(data)
		}
		if e.name, _ = d["Label"].(string); e.name != "" {
			labels[e.name]++
		}
		if err == nil {
			err = launchdEntry(d, &e)
		}
		named := namesRelay(data, path)
		e.mentions = textNamesRelay(data, e.name, name)
		e.inText = textNamesRelay(data)
		if err != nil {
			// Asked about by the label its file name gives.
			e.name = strings.TrimSuffix(name, ".plist")
			e.opaque, e.hides = true, true
			e.unread, e.problems = named, append(e.problems, namesRig)
			out, parsed = append(out, e), append(parsed, false)
			continue
		}
		launchdSettings(d, &e)
		e.unread = named && len(e.problems) > 0
		// launchd loads such a job and does not run it. It says nothing about
		// what the job runs.
		if d["StartInterval"] == nil && d["RunAtLoad"] == nil {
			e.problems = append(e.problems, "it has no RunAtLoad, which rig-relay install writes without StartInterval")
		}
		out, parsed = append(out, e), append(parsed, true)
	}
	for i := range out {
		e := &out[i]
		switch {
		// launchd holds one job for a label, so a stop of one stops the other.
		case labels[e.name] > 1:
			e.shared = true
		case !parsed[i]:
		case e.name == "":
			e.problems = append(e.problems, "it has no label")
		case !startable(dir, names, e.name, e.file):
			e.problems = append(e.problems, "it cannot be started again by its label")
		}
	}
	return out, nil
}

// startable reports whether this is the file that a start by label would load:
// <label>.plist, else the first plist that declares the label.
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

// textNamesRelay reports whether data names rig-relay other than as own, the
// names of the file and of its label or unit.
func textNamesRelay(data []byte, own ...string) bool {
	text := strings.ReplaceAll(string(data), "\x00", "")
	for _, name := range own {
		name = strings.TrimSuffix(name, ".plist")
		if name != "" {
			text = strings.ReplaceAll(text, name, "")
		}
	}
	return strings.Contains(text, binary)
}

// namesRelay reports whether a file, its name or the name it links to names
// rig-relay. A binary plist may hold it as UTF-16, so NUL bytes are passed over.
func namesRelay(data []byte, path string) bool {
	target, _ := os.Readlink(path)
	return bytes.Contains(bytes.ReplaceAll(data, []byte{0}, nil), []byte(binary)) ||
		strings.Contains(filepath.Base(path), binary) || strings.Contains(target, binary)
}

func launchdEntry(d map[string]any, e *entry) error {
	argv, err := stringList(d["ProgramArguments"])
	if err != nil {
		return err
	}
	// Refused, and followed only to give the pair.
	if p, ok := d["Program"].(string); ok && len(argv) > 0 {
		e.possible = possibleRun.MatchString(p + " " + strings.Join(argv, " "))
		argv[0] = p
	}
	e.argvs = [][]string{argv}
	e.scheduled = d["StartInterval"] != nil
	return nil
}

// launchdSettings reports each setting that is not one install writes, with a
// value it writes.
func launchdSettings(d map[string]any, e *entry) {
	for _, key := range slices.Sorted(maps.Keys(d)) {
		ok := false
		switch v := d[key]; key {
		case "Label", "StandardOutPath", "StandardErrorPath":
			_, ok = v.(string)
		case "ProgramArguments":
			ok = true // stringList has checked it
		case "RunAtLoad":
			ok = v == true
		case "KeepAlive":
			keep, _ := v.(map[string]any)
			ok = len(keep) == 1 && keep["SuccessfulExit"] == false
		case "StartInterval":
			n, _ := v.(plistInteger)
			_, err := strconv.ParseUint(string(n), 10, 63)
			ok = err == nil
		case "EnvironmentVariables":
			var vars map[string]any
			vars, ok = v.(map[string]any)
			for name, value := range vars {
				if name != "PATH" {
					e.problems = append(e.problems, "it sets the variable "+name)
				} else if _, text := value.(string); !text {
					ok = false
				}
			}
		default:
			e.problems = append(e.problems, "it has "+key+noWrite)
			continue
		}
		if !ok {
			e.problems = append(e.problems, "its "+key+notAs)
		}
	}
	if d["StartInterval"] != nil && (d["RunAtLoad"] != nil || d["KeepAlive"] != nil) {
		e.problems = append(e.problems, "it has StartInterval beside RunAtLoad or KeepAlive")
	}
}

// plistInteger is the text of an <integer>.
type plistInteger string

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

// parsePlist reads an XML property list whose root is a dictionary, refusing
// what `plutil -lint` refuses. A binary plist is an error.
func parsePlist(data []byte) (map[string]any, error) {
	p := newPlistReader(bytes.TrimPrefix(data, []byte("\ufeff")))
	var root map[string]any
	depth := 0 // of <plist>
	for {
		tok, raw, err := p.token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.CharData:
			// What follows a whole property list is not read.
			if (root == nil || depth > 0) && !blank(raw) {
				return nil, errors.New("text outside the dictionary")
			}
		case xml.Directive:
			if depth > 0 {
				return nil, errors.New("a directive inside <plist>")
			}
		case xml.EndElement:
			// Only </plist> ends here.
			if depth--; root == nil {
				return nil, errors.New("an empty <plist>")
			}
		case xml.StartElement:
			if t.Name.Local == "plist" {
				if depth > 0 && root != nil {
					return nil, errors.New("an element after the dictionary")
				}
				depth++
				continue
			}
			v, err := p.value(t)
			if err != nil {
				return nil, err
			}
			d, ok := v.(map[string]any)
			if !ok || root != nil {
				return nil, errors.New("not one dictionary")
			}
			root = d
		}
	}
	if root == nil {
		return nil, errors.New("not a property list")
	}
	return root, nil
}

type plistReader struct {
	data []byte
	dec  *xml.Decoder
}

func newPlistReader(data []byte) plistReader {
	return plistReader{data, xml.NewDecoder(bytes.NewReader(data))}
}

// token gives the next token and the bytes it was written as. An element with a
// namespace prefix is an error.
func (p plistReader) token() (xml.Token, []byte, error) {
	at := p.dec.InputOffset()
	tok, err := p.dec.Token()
	if err != nil {
		return nil, nil, err
	}
	raw := p.data[at:p.dec.InputOffset()]
	if t, ok := tok.(xml.StartElement); ok && !bytes.HasPrefix(raw, []byte("<"+t.Name.Local)) {
		return nil, nil, errors.New("an element with a prefix")
	}
	return tok, raw, nil
}

// blank reports text that is written as nothing but space: no entity and no
// CDATA.
func blank(raw []byte) bool { return len(bytes.Trim(raw, " \t\r\n")) == 0 }

// value reads the element that start opened.
func (p plistReader) value(start xml.StartElement) (any, error) {
	kind := start.Name.Local
	container := kind == "dict" || kind == "array"
	var text strings.Builder
	dict, list, key, hasKey := map[string]any{}, []any{}, "", false
	for {
		tok, raw, err := p.token()
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.CharData:
			if container && !blank(raw) {
				return nil, fmt.Errorf("text inside <%s>", kind)
			}
			if (kind == "true" || kind == "false") && len(raw) > 0 {
				return nil, fmt.Errorf("text inside <%s>", kind)
			}
			text.Write(t)
		case xml.Comment, xml.ProcInst:
			if !container {
				return nil, fmt.Errorf("a comment or instruction inside <%s>", kind)
			}
		case xml.Directive:
			return nil, fmt.Errorf("a directive inside <%s>", kind)
		case xml.StartElement:
			v, err := p.value(t)
			if err != nil {
				return nil, err
			}
			switch {
			case kind == "array":
				list = append(list, v)
			case kind != "dict":
				return nil, fmt.Errorf("an element inside <%s>", kind)
			case t.Name.Local == "key":
				if hasKey {
					return nil, errors.New("a key with no value")
				}
				key, hasKey = v.(string), true
				// Which of the two launchd takes is not known.
				if _, twice := dict[key]; twice {
					return nil, errors.New("a key written twice")
				}
			case hasKey:
				dict[key], hasKey = v, false
			default:
				return nil, errors.New("a value with no key")
			}
		case xml.EndElement:
			switch kind {
			case "dict":
				if hasKey {
					return nil, errors.New("a key with no value")
				}
				return dict, nil
			case "array":
				return list, nil
			case "true", "false":
				return kind == "true", nil
			case "string", "key":
				return text.String(), nil
			case "integer":
				return plistInteger(text.String()), nil
			case "real", "date", "data":
				return struct{}{}, nil
			}
			return nil, fmt.Errorf("unknown element <%s>", kind)
		}
	}
}
