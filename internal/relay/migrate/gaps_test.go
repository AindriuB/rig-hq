package migrate

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// Without one of these, Start after Stop does not give the service back.
func TestOldServiceRefusesATimerThatLacksASetting(t *testing.T) {
	const oneshot = "[Service]\nType=oneshot\nExecStart=" + relayA + "\n"
	const boot, active, wanted = "its timer has no [Timer] OnBootSec", "its timer has no [Timer] OnUnitActiveSec", "its timer has no [Install] WantedBy"
	for name, c := range map[string]struct {
		timer   string
		reasons []string
	}{
		"not installed":  {timerWith("WantedBy=timers.target\n", ""), []string{wanted}},
		"no boot delay":  {timerWith("OnBootSec=1min\n", ""), []string{boot}},
		"no interval":    {timerWith("OnUnitActiveSec=300s\n", ""), []string{active}},
		"an empty timer": {"", []string{boot, active, wanted}},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBox(t, "linux")
			write(t, b.file("x"), oneshot, 0o644)
			write(t, filepath.Join(b.dir(), "x.timer"), c.timer, 0o644)
			b.refused(t, c.reasons...)
		})
	}
	// What a timer lacks says nothing about what its service runs.
	t.Run("another program", func(t *testing.T) {
		b := newBox(t, "linux")
		write(t, b.file("x"), "[Service]\nType=oneshot\nExecStart=/usr/bin/truncate -s0 /h/rig-relay/x.log\n", 0o644)
		write(t, filepath.Join(b.dir(), "x.timer"), "", 0o644)
		if got := b.find(t, nil); len(got) != 0 {
			t.Errorf("%+v", got)
		}
	})
}

// launchd loads such a job and does not run it.
func TestOldServiceRefusesAPlistThatNothingStarts(t *testing.T) {
	none := func(argv []string) string {
		return strings.Replace(plist("x", argv, nil, ""), "\t<key>RunAtLoad</key>\n\t<true/>\n", "", 1)
	}
	keep := "<key>KeepAlive</key><dict><key>SuccessfulExit</key><false/></dict>"
	for name, extra := range map[string]string{"nothing": "", "KeepAlive alone": keep} {
		t.Run(name, func(t *testing.T) {
			b := newBox(t, "darwin")
			write(t, b.file("x"), strings.Replace(none(strings.Fields(relayA)), "</dict>\n</plist>", extra+"</dict>\n</plist>", 1), 0o644)
			b.refused(t, "it has no RunAtLoad")
		})
	}
	t.Run("another program", func(t *testing.T) {
		b := newBox(t, "darwin")
		write(t, b.file("x"), none([]string{"/usr/bin/tail", "/h/rig-relay/x.log"}), 0o644)
		if got := b.find(t, nil); len(got) != 0 {
			t.Errorf("%+v", got)
		}
	})
}

// Each is refused by plutil -lint too.
func TestOldServiceRefusesAMalformedPlist(t *testing.T) {
	good := plist("x", strings.Fields(relayA), nil, "")
	at := func(old, new string) string { return strings.Replace(good, old, new, 1) }
	const load, loadTrue = "\t<key>RunAtLoad</key>", "<true/>"
	for name, text := range map[string]string{
		"a key before a key":        at(load, "<key>Nice</key>"+load),
		"a key at the end":          at("</dict>\n</plist>", "<key>Nice</key></dict>\n</plist>"),
		"a key written again":       at(load, load+load),
		"text in a dict":            at(load, "junk"+load),
		"text at the end of a dict": at("</dict>\n</plist>", "junk</dict>\n</plist>"),
		"text in an array":          at("<array>", "<array>junk"),
		"a space written out":       at(load, "&#32;"+load),
		"CDATA between elements":    at(load, "<![CDATA[ ]]>"+load),
		"a hard space":              at(load, "\u00a0"+load),
		"text before the dict":      at("<dict>", "junk<dict>"),
		"text after the dict":       at("</plist>", "junk</plist>"),
		"text before the plist":     at("<plist", "junk<plist"),
		"a directive in the plist":  at("<dict>", "<!x><dict>"),
		"a directive in a dict":     at(load, "<!x>"+load),
		"a comment in a value":      at("<string>x</string>", "<string>x<!--c--></string>"),
		"a comment in a key":        at("<key>Label</key>", "<key>La<!--c-->bel</key>"),
		"an instruction in a value": at("<string>x</string>", "<string><?a?>x</string>"),
		"text in true":              at(loadTrue, "<true>x</true>"),
		"space in true":             at(loadTrue, "<true> </true>"),
		"nothing CDATA in true":     at(loadTrue, "<true><![CDATA[]]></true>"),
		"a comment in true":         at(loadTrue, "<true><!--c--></true>"),
		"a prefixed element":        at(loadTrue, "<a:true/>"),
		"a prefixed plist":          at("<plist", "<a:plist")[:strings.Index(good, "</plist>")+2] + "</a:plist>",
		"an empty plist first":      at("<plist", "<plist></plist><plist"),
		"a plist after the dict":    at("</plist>", "<plist/></plist>"),
	} {
		t.Run(name, func(t *testing.T) {
			if text == good {
				t.Fatal("nothing was changed")
			}
			b := newBox(t, "darwin")
			write(t, b.file("x"), text, 0o644)
			b.leftAlone(t, b.one(t), namesRig)
		})
	}
}

// Each is taken by plutil -lint, so it is no reason to leave a service.
func TestOldServiceReadsAPlistWrittenAnotherWay(t *testing.T) {
	good := plist("x", strings.Fields(relayA), nil, "")
	const load = "\t<key>RunAtLoad</key>"
	for name, r := range map[string][2]string{
		"a byte order mark":         {"<?xml", "\ufeff<?xml"},
		"comments and instructions": {load, "<!-- c --><?a b?>" + load},
		"returns":                   {"<dict>", "<dict>\r\n\t"},
		"CDATA in a value":          {"<string>x</string>", "<string><![CDATA[x]]></string>"},
		"true in two tags":          {"<true/>", "<true></true>"},
		"spaces in tags":            {"<true/>", "<true />"},
		"a namespace of its own":    {`<plist version="1.0">`, `<plist xmlns="u" version="1.0">`},
		"text after the plist":      {"</plist>\n", "</plist>\njunk\n"},
		"a directive after it":      {"</plist>\n", "</plist>\n<!x>\n"},
	} {
		t.Run(name, func(t *testing.T) {
			text := strings.Replace(good, r[0], r[1], 1)
			if text == good {
				t.Fatal("nothing was changed")
			}
			b := newBox(t, "darwin")
			write(t, b.file("x"), text, 0o644)
			if s := b.one(t); !s.Understood() {
				t.Errorf("%q", s.Problems)
			}
		})
	}
}

func TestOldServiceTypeDropInOfTheDistribution(t *testing.T) {
	for _, d := range []string{"usr/local/share", "usr/share", "usr/local/lib", "usr/lib"} {
		t.Run(d, func(t *testing.T) {
			b := newBox(t, "linux")
			write(t, b.file("x"), service, 0o644)
			write(t, filepath.Join(b.sys, d, "systemd", "user", "service.d", "10-timeout-abort.conf"), "[Service]\n", 0o644)
			if s := b.one(t); !s.Understood() {
				t.Errorf("%q", s.Problems)
			}
		})
	}
	for name, path := range map[string]string{
		"type wide under etc": "etc/systemd/user/service.d",
		"own name under usr":  "usr/lib/systemd/user/x.service.d",
	} {
		t.Run(name, func(t *testing.T) {
			b := newBox(t, "linux")
			write(t, b.file("x"), service, 0o644)
			write(t, filepath.Join(b.sys, path, "10-timeout-abort.conf"), "[Service]\n", 0o644)
			b.refused(t, "it has a drop-in")
		})
	}
}

func TestOldServiceDropInFromAnyFolderSystemdReads(t *testing.T) {
	runtime := func(b box) string { return filepath.Join(b.sys, "run", "user", strconv.Itoa(os.Getuid())) }
	at := func(parts ...string) func(box) string {
		return func(b box) string { return filepath.Join(append([]string{b.sys}, parts...)...) }
	}
	folders := map[string]func(box) string{
		"config control":  func(b box) string { return filepath.Join(b.xdg, "systemd", "user.control") },
		"runtime control": func(b box) string { return filepath.Join(runtime(b), "systemd", "user.control") },
		"transient":       func(b box) string { return filepath.Join(runtime(b), "systemd", "transient") },
		"early generator": func(b box) string { return filepath.Join(runtime(b), "systemd", "generator.early") },
		"generator":       func(b box) string { return filepath.Join(runtime(b), "systemd", "generator") },
		"late generator":  func(b box) string { return filepath.Join(runtime(b), "systemd", "generator.late") },
		"runtime":         func(b box) string { return filepath.Join(runtime(b), "systemd", "user") },
		"data":            func(b box) string { return filepath.Join(b.home, ".local", "share", "systemd", "user") },
		"etc":             at("etc", "systemd", "user"),
		"etc xdg":         at("etc", "xdg", "systemd", "user"),
		"run":             at("run", "systemd", "user"),
		"local share":     at("usr", "local", "share", "systemd", "user"),
		"share":           at("usr", "share", "systemd", "user"),
		"local lib":       at("usr", "local", "lib", "systemd", "user"),
		"lib":             at("usr", "lib", "systemd", "user"),
	}
	for name, dir := range folders {
		t.Run(name, func(t *testing.T) {
			b := newBox(t, "linux")
			write(t, b.file("x"), service, 0o644)
			write(t, filepath.Join(dir(b), "x.service.d", "o.conf"), "[Service]\n", 0o000)
			b.refused(t, "it has a drop-in")
		})
	}
	t.Run("of a timer", func(t *testing.T) {
		b := newBox(t, "linux")
		write(t, b.file("x"), "[Service]\nType=oneshot\nExecStart="+relayA+"\n", 0o644)
		write(t, filepath.Join(b.dir(), "x.timer"), timerUnitText, 0o644)
		write(t, filepath.Join(b.sys, "etc", "systemd", "user", "timer.d", "o.conf"), "", 0o644)
		b.refused(t, "its timer has a drop-in")
	})
	// The folders the environment moves.
	for name, key := range map[string]string{"XDG_DATA_HOME": "data", "XDG_RUNTIME_DIR": "runtime"} {
		t.Run(name, func(t *testing.T) {
			b := newBox(t, "linux")
			moved, was := filepath.Join(b.home, "moved"), b.env.Getenv
			b.env.Getenv = func(k string) string {
				if k == name {
					return moved
				}
				return was(k)
			}
			write(t, b.file("x"), service, 0o644)
			sub := []string{moved, "systemd", "user", "service.d", "o.conf"}
			write(t, filepath.Join(sub...), "", 0o644)
			b.refused(t, "it has a drop-in")
			// Then the default of that folder is not read.
			os.RemoveAll(moved)
			write(t, filepath.Join(folders[key](b), "service.d", "o.conf"), "", 0o644)
			if got := b.one(t); !got.Understood() || !slices.Equal(got.Pairs, pairs("/src/a", hq)) {
				t.Errorf("%q", got.Problems)
			}
		})
	}
}
