package migrate

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
	_ "unsafe" // for go:linkname

	"github.com/AindriuB/rig-hq/internal/relay/install"
)

// What install writes, taken from install itself. Its launchd platform cannot be
// run here: it starts /bin/launchctl by that path.

//go:linkname plistText github.com/AindriuB/rig-hq/internal/relay/install.plistText
func plistText(s install.Spec, logFile string) string

//go:linkname serviceText github.com/AindriuB/rig-hq/internal/relay/install.serviceText
func serviceText(s install.Spec) string

//go:linkname timerText github.com/AindriuB/rig-hq/internal/relay/install.timerText
func timerText(s install.Spec) string

//go:linkname machinePlistText github.com/AindriuB/rig-hq/internal/relay/install.machinePlistText
func machinePlistText(s install.MachineSpec, logFile string) string

//go:linkname machineServiceText github.com/AindriuB/rig-hq/internal/relay/install.machineServiceText
func machineServiceText(s install.MachineSpec) string

func TestOldServiceUnderstandsWhatInstallWrites(t *testing.T) {
	for _, goos := range platforms {
		for name, every := range map[string]time.Duration{"loop": 0, "timer": 5 * time.Minute} {
			t.Run(goos+" "+name, func(t *testing.T) {
				b := newBox(t, goos)
				const repo = `/src/my repo/50% "x" & <é>`
				spec := install.Spec{Repo: repo, RigRelay: "/opt/bin/rig-relay", Rig: "/opt/é 5%/rig", Server: hq,
					Path: `/a b/50%:/é/"q":/usr/bin`, Environment: `lap "é" 5%`, Timer: every,
					Store: "file", StoreFile: filepath.Join(b.home, `my é 5%.json`)}
				if every == 0 {
					spec.Interval = "5s"
				}
				id := install.ID(repo)
				if goos == "darwin" {
					write(t, b.file("io.github.aindriub.rig-relay."+id), plistText(spec, "/h/Library/Logs/rig-relay/"+id+".log"), 0o644)
				} else {
					write(t, b.file("rig-relay-"+id), serviceText(spec), 0o644)
					if every != 0 {
						write(t, filepath.Join(b.dir(), "rig-relay-"+id+".timer"), timerText(spec), 0o644)
					}
				}
				s := b.one(t)
				if !s.Understood() || s.Partial {
					t.Fatalf("%q partial %v", s.Problems, s.Partial)
				}
				got := []string{s.Repo, s.Server, s.Rig, s.Environment, s.Store.File, s.Account}
				want := []string{repo, hq, spec.Rig, spec.Environment, spec.StoreFile, hq}
				if !slices.Equal(got, want) {
					t.Errorf("got  %q\nwant %q", got, want)
				}
				notKept := []string{"--interval"}
				if every != 0 {
					notKept = []string{"--once", "timer mode"}
				}
				if !slices.Equal(s.NotKept, notKept) {
					t.Errorf("not kept %q", s.NotKept)
				}
			})
		}
	}
}

// The new service has settings an old one may not, and still is not an old one.
func TestOldServiceNewServiceIsNotOne(t *testing.T) {
	spec := install.MachineSpec{RigRelay: "/opt/bin/rig-relay", Rig: "/opt/bin/rig", Config: "/h/c.json", Interval: "5s", Path: "/usr/bin"}
	for _, goos := range platforms {
		b := newBox(t, goos)
		if goos == "darwin" {
			write(t, b.file("io.github.aindriub.rig-relay.machine"), machinePlistText(spec, "/h/x.log"), 0o644)
		} else {
			write(t, b.file("rig-relay-machine"), machineServiceText(spec), 0o644)
		}
		if got := b.find(t, nil); len(got) != 0 {
			t.Errorf("%s: %+v", goos, got)
		}
	}
}

// refused checks a service that names a direct relay is left alone for exactly
// reasons, with what is written out of it and marked as possibly incomplete.
func (b box) refused(t *testing.T, reasons ...string) {
	t.Helper()
	s := b.one(t)
	b.leftAlone(t, s, reasons...)
	if !slices.Equal(s.Pairs, pairs("/src/a", hq)) || !s.Partial {
		t.Errorf("pairs %q partial %v", s.Pairs, s.Partial)
	}
}

func TestOldServiceRefusesAPlistSettingInstallDoesNotWrite(t *testing.T) {
	key := func(k, v string) string { return "<key>" + k + "</key>" + v }
	for name, c := range map[string]struct {
		extra   string
		reasons []string
	}{
		"another key":        {key("ProcessType", "<string>Background</string>"), []string{"ProcessType" + noWrite}},
		"Program":            {key("Program", "<string>/opt/bin/rig-relay</string>"), []string{"Program" + noWrite}},
		"working folder":     {key("WorkingDirectory", "<string>/h</string>"), []string{"WorkingDirectory" + noWrite}},
		"calendar":           {key("StartCalendarInterval", "<dict/>"), []string{"StartCalendarInterval" + noWrite}},
		"written twice":      {key("RunAtLoad", "<false/>"), nil},
		"KeepAlive always":   {key("KeepAlive", "<true/>"), []string{"its KeepAlive" + notAs}},
		"KeepAlive on more":  {key("KeepAlive", "<dict><key>SuccessfulExit</key><false/><key>Crashed</key><true/></dict>"), []string{"its KeepAlive" + notAs}},
		"a label not text":   {key("StandardOutPath", "<true/>"), []string{"its StandardOutPath" + notAs}},
		"interval not whole": {key("StartInterval", "<string>5</string>"), []string{"its StartInterval" + notAs, "it has StartInterval beside RunAtLoad or KeepAlive"}},
		"interval and load":  {key("StartInterval", "<integer>5</integer>"), []string{"it has StartInterval beside RunAtLoad or KeepAlive"}},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBox(t, "darwin")
			text := plist("x", strings.Fields(relayA), nil, c.extra)
			if name == "written twice" {
				// Which of the two launchd takes is not known.
				write(t, b.file("x"), text, 0o644)
				b.leftAlone(t, b.one(t), namesRig)
				return
			}
			write(t, b.file("x"), text, 0o644)
			b.refused(t, c.reasons...)
		})
	}
	for name, c := range map[string]struct{ old, new, reason string }{
		"KeepAlive after success": {"\t<key>RunAtLoad</key>", "\t<key>KeepAlive</key><dict><key>SuccessfulExit</key><true/></dict>\n\t<key>RunAtLoad</key>", "its KeepAlive" + notAs},
		"variables not a list":    {"<key>EnvironmentVariables</key>\n\t<dict>\n\t\t<key>PATH</key>\n\t\t<string>/usr/bin:/bin</string>\n\t</dict>", "<key>EnvironmentVariables</key><true/>", "its EnvironmentVariables" + notAs},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBox(t, "darwin")
			write(t, b.file("x"), strings.Replace(plist("x", strings.Fields(relayA), nil, ""), c.old, c.new, 1), 0o644)
			b.refused(t, c.reason)
		})
	}
	// Refused, and the program it names is still what gives the pair.
	t.Run("Program beside another name", func(t *testing.T) {
		b := newBox(t, "darwin")
		argv := append([]string{"relay"}, strings.Fields(relayA)[1:]...)
		write(t, b.file("x"), plist("x", argv, nil, "<key>Program</key><string>/opt/bin/rig-relay</string>"), 0o644)
		b.refused(t, "it has Program"+noWrite)
	})
	t.Run("RunAtLoad false alone", func(t *testing.T) {
		b := newBox(t, "darwin")
		write(t, b.file("x"), strings.Replace(plist("x", strings.Fields(relayA), nil, ""), "<true/>", "<false/>", 1), 0o644)
		b.refused(t, "its RunAtLoad"+notAs)
	})
	for name, c := range map[string]struct{ vars, reason string }{
		"a variable":      {"<key>HOME</key><string>/h</string>", "it sets the variable HOME"},
		"a relay's own":   {"<key>RIGHQ_RELAY_SERVER</key><string>" + other + "</string>", "it sets the variable RIGHQ_RELAY_SERVER"},
		"PATH not a text": {"<key>PATH</key><true/>", "its EnvironmentVariables" + notAs},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBox(t, "darwin")
			write(t, b.file("x"), strings.Replace(plist("x", strings.Fields(relayA), nil, ""),
				"<key>PATH</key>\n\t\t<string>/usr/bin:/bin</string>", c.vars, 1), 0o644)
			b.refused(t, c.reason)
		})
	}
}

// service is a unit as install writes it in loop mode, with one direct relay.
const service = "[Unit]\nDescription=x\n\n[Service]\nExecStart=" + relayA + "\nEnvironment=\"PATH=/usr/bin\"\n" +
	"Restart=on-failure\nRestartSec=30\n\n[Install]\nWantedBy=default.target\n"

const timerUnitText = "[Unit]\nDescription=x\n\n[Timer]\nOnBootSec=1min\nOnUnitActiveSec=300s\n\n[Install]\nWantedBy=timers.target\n"

func TestOldServiceRefusesAUnitSettingInstallDoesNotWrite(t *testing.T) {
	// old is replaced by new in service.
	for name, c := range map[string]struct{ old, new, reason string }{
		"Also":                      {"[Install]\n", "[Install]\nAlso=y.service\n", "[Install] Also" + noWrite},
		"Alias":                     {"[Install]\n", "[Install]\nAlias=y.service\n", "[Install] Alias" + noWrite},
		"another directive":         {"[Service]\n", "[Service]\nNice=10\n", "[Service] Nice" + noWrite},
		"in another section":        {"[Service]\n", "[X-Mine]\nA=b\n[Service]\n", "[X-Mine] A" + noWrite},
		"environment file":          {"[Service]\n", "[Service]\nEnvironmentFile=-/etc/x\n", "[Service] EnvironmentFile" + noWrite},
		"passed environment":        {"[Service]\n", "[Service]\nPassEnvironment=RIGHQ_RELAY_SERVER\n", "[Service] PassEnvironment" + noWrite},
		"working folder":            {"[Service]\n", "[Service]\nWorkingDirectory=\n", "[Service] WorkingDirectory" + noWrite},
		"Restart":                   {"on-failure", "always", "[Service] Restart" + notAs},
		"RestartSec":                {"=30", "=5", "[Service] RestartSec" + notAs},
		"written twice":             {"[Service]\n", "[Service]\nRestartSec=30\n", "it has [Service] RestartSec twice"},
		"a reset":                   {"[Service]\n", "[Service]\nExecStart=\n", "it has [Service] ExecStart twice"},
		"a variable":                {"\"PATH=/usr/bin\"", "\"PATH=/usr/bin\" A=b", "it sets the variable A"},
		"not an assignment":         {"\"PATH=/usr/bin\"", "junk", "[Service] Environment" + notAs},
		"no variables":              {"\"PATH=/usr/bin\"", "", "[Service] Environment" + notAs},
		"continued":                 {"Description=x", "Description=x \\", "line 2 is continued with a backslash"},
		"continued, a space":        {"Description=x", "Description=x \\ ", "line 2 is continued with a backslash"},
		"continued, two":            {"Description=x", "Description=x \\\\", "line 2 is continued with a backslash"},
		"a specifier":               {"Description=x", "Description=%h", "it uses a % specifier"},
		"not a setting":             {"Description=x", "Description=x\njunk", "line 3 is not a setting"},
		"a carriage return":         {"Description=x", "Description=x\r", "it has a control character"},
		"wanted by nothing":         {"WantedBy=default.target\n", "", "it has no [Install] WantedBy=default.target"},
		"oneshot, no timer":         {"[Service]\n", "[Service]\nType=oneshot\n", "[Service] Type, which rig-relay install writes only with a timer"},
		"another type":              {"[Service]\n", "[Service]\nType=simple\n", "[Service] Type" + notAs},
		"two that are no variables": {"\"PATH=/usr/bin\"", "junk more", "[Service] Environment" + notAs},
		"wanted elsewhere":          {"WantedBy=default.target", "WantedBy=multi-user.target", "[Install] WantedBy" + notAs},
		"a second command":          {"ExecStart=" + relayA, "ExecStart=" + relayA + " ; /bin/true", "[Service] ExecStart has several commands"},
		"a variable run":            {"ExecStart=" + relayA, "ExecStart=" + relayA + " $X", "[Service] ExecStart uses a variable"},
		"an unclosed quote":         {"[Service]\n", "[Service]\nEnvironment=\"A=b\n", "line 5 cannot be read or parsed"},
		"an earlier command":        {"[Service]\n", "[Service]\nExecStartPre=/bin/true\n", "[Service] ExecStartPre" + noWrite},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBox(t, "linux")
			write(t, b.file("x"), strings.Replace(service, c.old, c.new, 1), 0o644)
			s := b.one(t)
			reasons := []string{c.reason}
			if also := map[string]string{
				"another type":      "writes only with a timer",
				"an unclosed quote": "it has [Service] Environment twice",
				"a variable run":    "not a flag",
				"wanted elsewhere":  "it has no [Install] WantedBy=default.target",
			}[name]; also != "" {
				reasons = append(reasons, also)
			}
			b.leftAlone(t, s, reasons...)
			if !slices.Equal(s.Pairs, pairs("/src/a", hq)) || !s.Partial {
				t.Errorf("pairs %q partial %v", s.Pairs, s.Partial)
			}
		})
	}
	// A prefix is stripped only to give the pair.
	for _, prefix := range []string{"-", "+", "!", "!!", ":", "|"} {
		t.Run("prefix "+prefix, func(t *testing.T) {
			b := newBox(t, "linux")
			write(t, b.file("x"), strings.Replace(service, "ExecStart=", "ExecStart="+prefix, 1), 0o644)
			b.refused(t, "its [Service] ExecStart has a prefix")
		})
	}
	for _, name := range []string{"x@", "x@work"} {
		t.Run(name, func(t *testing.T) {
			b := newBox(t, "linux")
			write(t, b.file(name), service, 0o644)
			b.refused(t, "it is a template or instance unit")
		})
	}
}

// timerWith is a timer as install writes it, with old replaced by new.
func timerWith(old, new string) string { return strings.Replace(timerUnitText, old, new, 1) }

// A timer's service is written without Restart and [Install].
func TestOldServiceRefusesATimerInstallDoesNotWrite(t *testing.T) {
	oneshot := "[Service]\nType=oneshot\nExecStart=" + relayA + "\n"
	for name, c := range map[string]struct {
		service, timer string
		reasons        []string
	}{
		"another setting":    {oneshot, timerWith("[Timer]\n", "[Timer]\nPersistent=true\n"), []string{"in its timer, it has [Timer] Persistent" + noWrite}},
		"Unit":               {oneshot, timerWith("[Timer]\n", "[Timer]\nUnit=x.service\n"), []string{"in its timer, it has [Timer] Unit" + noWrite}},
		"another boot delay": {oneshot, timerWith("=1min", "=5"), []string{"in its timer, its [Timer] OnBootSec" + notAs}},
		"another interval":   {oneshot, timerWith("=300s", "=5min"), []string{"in its timer, its [Timer] OnUnitActiveSec" + notAs}},
		"wanted elsewhere":   {oneshot, timerWith("=timers.target", "=default.target"), []string{"in its timer, its [Install] WantedBy" + notAs}},
		"continued":          {oneshot, timerWith("=x\n", "=a \\\n"), []string{"in its timer, line 2 is continued with a backslash"}},
		"a restart":          {oneshot + "Restart=on-failure\n", timerUnitText, []string{"[Service] Restart, which rig-relay install does not write with a timer"}},
		"a restart delay":    {oneshot + "RestartSec=30\n", timerUnitText, []string{"[Service] RestartSec, which rig-relay install does not write with a timer"}},
		"installed itself":   {oneshot + "[Install]\nWantedBy=default.target\n", timerUnitText, []string{"[Install] WantedBy, which rig-relay install does not write with a timer"}},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBox(t, "linux")
			write(t, b.file("x"), c.service, 0o644)
			write(t, filepath.Join(b.dir(), "x.timer"), c.timer, 0o644)
			b.refused(t, c.reasons...)
		})
	}
	// Whatever a timer's Unit= says, it is not lost from the service it may start.
	for name, c := range map[string]struct {
		timer, file string
		listed      bool
	}{
		"another name":         {"[Timer]\nUnit=x.service\n", "t.timer", true},
		"the first of two":     {"[Timer]\nUnit=x.service\nUnit=y.service\n", "t.timer", true},
		"its own, Unit beside": {"[Timer]\nUnit=y.service\n", "x.timer", true},
		"a specifier":          {"[Timer]\nUnit=%u.service\n", "t.timer", false},
		"continued":            {"[Timer]\nUnit=\\\nx.service\n", "t.timer", false},
		"a carriage return":    {"[Unit]\nDescription=a\rUnit=x.service\n", "t.timer", false},
		"a name split":         {"[Timer]\nUnit\\\n=x.service\n", "t.timer", false},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBox(t, "linux")
			write(t, b.file("x"), service, 0o644)
			write(t, filepath.Join(b.dir(), c.file), c.timer, 0o644)
			s := b.one(t)
			if s.Understood() || slices.Contains(s.Timers, c.file) != c.listed {
				t.Errorf("timers %q problems %q", s.Timers, s.Problems)
			}
		})
	}
}

// A file that names rig-relay and is not read in the plain form is reported,
// with or without a command that can be made out.
func TestOldServiceNamesItButIsNotPlain(t *testing.T) {
	wide := func(s string) string {
		var out []byte
		for _, u := range utf16.Encode([]rune(s)) {
			out = append(out, byte(u>>8), byte(u))
		}
		return string(out)
	}
	for name, c := range map[string]struct{ goos, text, reason string }{
		"binary, UTF-16":  {"darwin", "bplist00\x00" + wide("/é/rig-relay"), namesRig},
		"continued line":  {"linux", "[Service]\nExecStart=/bin/sh -c \\\n\"rig-relay run\"\n", "continued with a backslash"},
		"last line":       {"linux", "[Service]\nExecStart=/opt/bin/rig-relay \\", "continued with a backslash"},
		"byte order mark": {"linux", "\ufeff" + service, "line 1 is not a setting"},
		"other program":   {"linux", "[Service]\nNice=1\nExecStart=/usr/bin/tail /var/log/rig-relay/x\n", "[Service] Nice" + noWrite},
		"a variable":      {"linux", "[Service]\nExecStart=$CMD\nEnvironment=CMD=rig-relay\n", "it sets the variable CMD"},
		"renamed by @":    {"linux", "[Service]\nExecStart=@/h/relay rig-relay run\n", "has a prefix"},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBox(t, c.goos)
			write(t, b.file("x"), c.text, 0o644)
			s := b.one(t)
			if s.Understood() || !strings.Contains(strings.Join(s.Problems, "; "), c.reason) || !s.Partial {
				t.Errorf("problems %q lack %q, partial %v", s.Problems, c.reason, s.Partial)
			}
			// The same with no rig-relay in it is not ours.
			write(t, b.file("x"), strings.ReplaceAll(strings.ReplaceAll(c.text, "rig-relay", "other"), wide("rig-relay"), wide("other")), 0o644)
			if got := b.find(t, nil); len(got) != 0 && name != "byte order mark" {
				t.Errorf("found %+v", got)
			}
		})
	}
}

// A unit that is only unfit to be moved says nothing about what it runs.
func TestOldServiceAnotherProgramInAPlainUnit(t *testing.T) {
	b := newBox(t, "linux")
	write(t, b.file("x"), "[Service]\nExecStart=/usr/bin/tail -f /h/rig-relay/x.log\n", 0o644)
	write(t, b.file("y"), "[Service]\nType=oneshot\nExecStart=/usr/bin/truncate -s0 /h/rig-relay/x.log\n", 0o644)
	if got := b.find(t, nil); len(got) != 0 {
		t.Errorf("%+v", got)
	}
}

// A pair with a half that is not read is not all the service sends.
func TestOldServiceHalfAPairIsNotComplete(t *testing.T) {
	for _, goos := range platforms {
		for name, argv := range map[string][]string{
			"no repo":   {"/opt/bin/rig-relay", "run", "--server", hq},
			"no server": {"/opt/bin/rig-relay", "run", "--repo", "/src/a"},
		} {
			t.Run(goos+" "+name, func(t *testing.T) {
				b := newBox(t, goos)
				b.put(t, svc{name: "x", argv: argv})
				if s := b.one(t); s.Understood() || !s.Partial || len(s.Pairs) != 1 {
					t.Errorf("%q %q partial %v", s.Problems, s.Pairs, s.Partial)
				}
			})
		}
	}
}

// Another program given "serve" is not the new service.
func TestOldServiceAnotherProgramGivenServe(t *testing.T) {
	b := newBox(t, "linux")
	write(t, b.file("x"), "[Service]\nNice=1\nExecStart=/usr/bin/proxy serve /h/rig-relay\n", 0o644)
	if s := b.one(t); s.Understood() {
		t.Errorf("%+v", s)
	}
}

// Only what is written out on the command line is given of a refused file: what
// it sets may change what a config file or a path stands for.
func TestOldServiceRefusedFileGivesOnlyWhatIsWritten(t *testing.T) {
	for _, goos := range platforms {
		b := newBox(t, goos)
		config(t, filepath.Join(b.configDir(), "config.json"), map[string]any{"server": "https://default.example"})
		b.put(t, svc{name: "x", argv: []string{"/opt/bin/rig-relay", "run", "--repo", "/src/a"}, env: map[string]string{"HOME": "/elsewhere"}})
		got := reads(t)
		s := b.one(t)
		b.leftAlone(t, s, "it sets the variable HOME")
		if s.Server != "" || !slices.Equal(s.Pairs, pairs("/src/a", "")) || !s.Partial {
			t.Errorf("%s: %q %q partial %v", goos, s.Server, s.Pairs, s.Partial)
		}
		for _, p := range *got {
			if filepath.Base(p) == "config.json" {
				t.Errorf("%s: opened %s", goos, p)
			}
		}
		os.Remove(b.file("x"))
	}
}
