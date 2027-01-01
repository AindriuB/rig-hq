package migrate

import (
	"os"
	"slices"
	"testing"
)

// Shell shapes: reported, never complete, only what is written out plainly.
func TestOldServiceWrappedIsReportedAndNeverComplete(t *testing.T) {
	for _, goos := range platforms {
		b := newBox(t, goos)
		const a = "/opt/bin/rig-relay run --repo /src/a --server " + hq
		sh := func(text string) []string { return []string{"/bin/sh", "-c", text} }
		line := func(repo string) []string {
			return sh("/opt/bin/rig-relay run --repo " + repo + " --server " + hq)
		}
		login := " --server " + hq + " --store file --store-file /h/credentials.json"
		type shape struct {
			argv []string
			want []Pair
		}
		cases := map[string]shape{
			"a repo named node":     {[]string{"/usr/bin/env", "rig-relay", "run", "--server", hq, "--repo", "/src/node"}, pairs("/src/node", hq)},
			"a repo named ruby":     {sh("exec rig-relay run --repo /src/ruby" + login), pairs("/src/ruby", hq)},
			"a config of its own":   {sh("exec rig-relay run --repo /src/a --config /h/c.json"), pairs("/src/a", "")},
			"program in a variable": {sh(`R=/opt/bin/rig-relay; exec "$R" run --repo /src/a --server ` + hq), nil},
			"words as parameters":   {[]string{"/bin/sh", "-c", `exec /opt/bin/rig-relay "$@"`, "x", "run", "--repo", "/src/a", "--server", hq}, nil},
			"another subcommand":    {sh("rig-relay status"), nil},
			"python code":           {[]string{"/usr/bin/python3", "-c", "os.system('rig-relay')"}, nil},
			"perl code":             {[]string{"/usr/bin/perl", "-e", "system 'rig-relay'"}, nil},
			"an escaped space":      {line(`/src/my\ app`), pairs("", hq)},
			"a wildcard":            {line("/src/ap*"), pairs("", hq)},
			"a question mark":       {line("/src/ap?"), pairs("", hq)},
			"a class":               {line("/src/ap[p]"), pairs("", hq)},
			"braces":                {line("/src/{a,b}"), pairs("", hq)},
			"a tilde":               {line("/src/~x"), pairs("", hq)},
			"a variable":            {line("/src/$X"), pairs("", hq)},
			"a command's output":    {line("/src/`x`"), pairs("", hq)},
			"a specifier":           {line("/src/%i"), pairs("", hq)},
			"an escaped quote":      {line(`"/src/a\" b"`), pairs("", hq)},
			"a quoted space":        {line(`'/src/my app'`), pairs("/src/my app", hq)},
			"a backslash in quotes": {line(`'/src/a\'`), pairs("", hq)},
			"a hash in a word":      {line("/src/a#b"), pairs("/src/a#b", hq)},
			"a server to normalise": {sh("rig-relay run --repo /src/a --server HTTPS://HQ.example/"), pairs("/src/a", hq)},
			"signs in a comment":    {sh(`: # see <'"; ` + a), nil},
		}
		// A unit's value is one line.
		if goos == "darwin" {
			cases["signs in comments"] = shape{sh("# see <\n" + a + "\n# or >\"\n/opt/bin/rig-relay run --repo /src/c --server " + hq + "\necho \"x\""), pairs("/src/a", hq, "/src/c", hq)}
		}
		for name, c := range cases {
			t.Run(goos+" "+name, func(t *testing.T) {
				os.RemoveAll(b.dir())
				b.put(t, svc{name: "x", argv: c.argv})
				s := b.one(t)
				b.leftAlone(t, s, "wrapper script or shell")
				if !slices.Equal(s.Pairs, c.want) || !s.MayHideRepos {
					t.Errorf("%q may hide %v", s.Pairs, s.MayHideRepos)
				}
			})
		}
	}
}

// Another Exec line is not one install writes; a relay on it is still given.
func TestOldServiceRelayOnAnotherExecLine(t *testing.T) {
	const a, c = "/opt/bin/rig-relay run --repo /src/a --server " + hq, "/opt/bin/rig-relay run --once --repo /src/c --server " + other
	both := pairs("/src/a", hq, "/src/c", other)
	for _, key := range []string{"ExecCondition", "ExecStartPre", "ExecStartPost", "ExecReload", "ExecStop", "ExecStopPost"} {
		t.Run(key, func(t *testing.T) {
			b := newBox(t, "linux")
			write(t, b.file("x"), "[Service]\n"+key+"=-"+c+"\nExecStart="+a+"\n[Install]\nWantedBy=default.target\n", 0o644)
			s := b.one(t)
			b.leftAlone(t, s, "[Service] "+key+noWrite, "its [Service] "+key+" has a prefix")
			if !slices.Equal(s.Pairs, both) || s.MayHideRepos || s.Repo != "/src/a" {
				t.Errorf("%v may hide %v repo %q", s.Pairs, s.MayHideRepos, s.Repo)
			}
		})
	}
}

// systemd expands a variable in a shell's line; what is written out beside it
// is still given.
func TestOldServiceWrappedUnitWithAVariable(t *testing.T) {
	b := newBox(t, "linux")
	write(t, b.file("x"), "[Service]\nExecStart=/bin/sh -c 'echo $X; rig-relay run --repo /src/a --server "+hq+"'\n", 0o644)
	if s := b.one(t); !slices.Equal(s.Pairs, pairs("/src/a", hq)) || !s.MayHideRepos {
		t.Errorf("%q may hide %v", s.Pairs, s.MayHideRepos)
	}
}
