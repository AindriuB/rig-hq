package install

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const machineLabel = labelPrefix + machineID

// machinePlist takes the label, the arguments, the PATH and the log file.
const machinePlist = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>%[1]s</string>
	<key>ProgramArguments</key>
	<array>
%[2]s	</array>
	<key>ProcessType</key>
	<string>Background</string>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<dict>
		<key>SuccessfulExit</key>
		<false/>
	</dict>
	<key>EnvironmentVariables</key>
	<dict>
		<key>PATH</key>
		<string>%[3]s</string>
	</dict>
	<key>StandardOutPath</key>
	<string>%[4]s</string>
	<key>StandardErrorPath</key>
	<string>%[4]s</string>
</dict>
</plist>
`

func machinePlistText(s MachineSpec, logFile string) string {
	var args strings.Builder
	for _, a := range append([]string{s.RigRelay}, MachineArgs(s)...) {
		fmt.Fprintf(&args, "\t\t<string>%s</string>\n", xmlEscape(a))
	}
	path := agentPath(Spec{Rig: s.Rig, RigRelay: s.RigRelay, Path: s.Path})
	return fmt.Sprintf(machinePlist, machineLabel, args.String(), xmlEscape(path), xmlEscape(logFile))
}

func launchdDomain() string { return fmt.Sprintf("gui/%d", launchdUID()) }

func (launchd) InstallMachine(ctx context.Context, s MachineSpec, env Env) error {
	if err := s.check(); err != nil {
		return err
	}
	h, err := home(env)
	if err != nil {
		return err
	}
	plist, logFile := plistPath(h, machineID), logPath(h, machineID)
	if err := os.MkdirAll(filepath.Dir(logFile), 0o755); err != nil {
		return err
	}
	if err := bootout(ctx, machineLabel); err != nil {
		return err
	}
	if err := writeFile(plist, []byte(machinePlistText(s, logFile))); err != nil {
		return err
	}
	// A disabled label cannot be bootstrapped.
	if err := launchctl(ctx, "enable", launchdDomain()+"/"+machineLabel); err != nil {
		return err
	}
	if err := bootstrapAgent(ctx, machineLabel, plist); err != nil {
		return err
	}
	fmt.Fprintf(env.Stdout, "installed %s\n", plist)
	fmt.Fprintln(env.Stdout, "macOS shows a \"background activity\" notice; leave rig-relay allowed under Login Items & Extensions")
	return nil
}

func (launchd) StopService(ctx context.Context, label string, _ Env) error {
	return bootout(ctx, label)
}

func (launchd) DisableService(ctx context.Context, label string, _ Env) error {
	// Disable first, so KeepAlive cannot bring it back.
	if err := launchctl(ctx, "disable", launchdDomain()+"/"+label); err != nil {
		return err
	}
	return bootout(ctx, label)
}

func (launchd) StartService(ctx context.Context, label string, env Env) error {
	target := launchdDomain() + "/" + label
	if err := launchctl(ctx, "enable", target); err != nil {
		return err
	}
	err := launchctl(ctx, "print", target)
	if err == nil {
		if err := launchctl(ctx, "kickstart", target); err != nil {
			return err
		}
		return checkNotDisabled(ctx, label)
	}
	if !notLoaded(err) {
		return err
	}
	h, err := home(env)
	if err != nil {
		return err
	}
	plist, err := agentFile(h, label)
	if err != nil {
		return err
	}
	return bootstrapAgent(ctx, label, plist)
}

// agentFile finds label's LaunchAgent file; a hand-made one may have any name.
func agentFile(h, label string) (string, error) {
	dir := filepath.Join(h, "Library", "LaunchAgents")
	if p := filepath.Join(dir, label+".plist"); exists(p) {
		return p, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	want := regexp.MustCompile(`<key>Label</key>\s*<string>` + regexp.QuoteMeta(xmlEscape(label)) + `</string>`)
	for _, e := range entries {
		p := filepath.Join(dir, e.Name())
		if filepath.Ext(p) != ".plist" {
			continue
		}
		if data, err := os.ReadFile(p); err == nil && want.Match(data) {
			return p, nil
		}
	}
	return "", fmt.Errorf("no LaunchAgent file for %s in %s", label, dir)
}

func (l launchd) StopMachine(ctx context.Context, env Env) error {
	return l.StopService(ctx, machineLabel, env)
}

func (l launchd) DisableMachine(ctx context.Context, env Env) error {
	return l.DisableService(ctx, machineLabel, env)
}

func (launchd) StatusMachine(ctx context.Context, env Env) (Status, error) {
	h, err := home(env)
	if err != nil {
		return Status{}, err
	}
	if !exists(plistPath(h, machineID)) {
		return Status{}, nil
	}
	out, err := launchctlOutput(ctx, "print", launchdDomain()+"/"+machineLabel)
	if err != nil {
		if notLoaded(err) {
			return Status{Installed: true}, nil
		}
		return Status{}, err
	}
	return Status{Installed: true, Running: strings.Contains(out, "state = running")}, nil
}

func (launchd) RemoveMachine(_ context.Context, env Env) error {
	h, err := home(env)
	if err != nil {
		return err
	}
	return removeServiceFile(plistPath(h, machineID), env)
}

func (launchd) InstalledMachine(env Env) (MachineSpec, bool) {
	h, err := home(env)
	if err != nil {
		return MachineSpec{}, false
	}
	data, err := os.ReadFile(plistPath(h, machineID))
	if err != nil {
		return MachineSpec{}, false
	}
	// ProgramArguments is the only array of the plist.
	var doc struct {
		Args []string `xml:"dict>array>string"`
	}
	if err := xml.Unmarshal(data, &doc); err != nil {
		return MachineSpec{}, false
	}
	return specFromArgs(doc.Args)
}
