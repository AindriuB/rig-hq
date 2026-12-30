package onboard

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

// States, in the order Derive applies them.
const (
	StateSignInRequired   = "sign_in_required"
	StateApprovalRequired = "approval_required"
	StateNotInstalled     = "not_installed"
	StateSyncFailed       = "sync_failed"
	StateReady            = "ready"
	StateReadyEmpty       = "ready_empty"
	StateNotVisible       = "not_visible"
)

// Exit codes. Usage (2) and other errors (1) belong to the commands.
const (
	ExitOK, ExitUsage                                      = 0, 2
	ExitApproval, ExitSignIn, ExitSyncFailed               = 3, 4, 5
	ExitNotVisible, ExitNotInstalled                       = 6, 7
	credExpiringWindow, tokenExpiringWindow  time.Duration = 14 * 24 * time.Hour, 30 * 24 * time.Hour
)

// CredState is the developer credential as the command found it.
type CredState string

const (
	CredOK       CredState = "ok"
	CredMissing  CredState = "missing"
	CredExpired  CredState = "expired"
	CredRejected CredState = "rejected"
	CredNoRead   CredState = "lacks_read"
)

const (
	CmdInstall = "install"
	CmdStatus  = "status"
)

// Facts is everything a command learned. Derive adds no I/O.
type Facts struct {
	Command string // CmdInstall or CmdStatus
	Now     time.Time

	Server, Repo, Team string
	Dir                string // the clone, named in next steps; "" names none

	Cred        CredState
	CredExpires time.Time

	Me          *Me   // nil when /v1/me was not reached
	Unreachable error // HQ could not be reached; the cause

	RegistrationAttempted bool
	MintRefused           bool // POST /v1/relay-tokens answered REPO_NOT_REGISTERED

	ServiceTokenPresent bool
	ServiceTokenExpires time.Time
	ServiceInstalled    bool
	ServiceRunning      bool

	SyncFailed       bool   // install: this run's sync; status: last run failed, nothing acked since
	SyncError        string // cause shown in error
	CheckpointAtHead bool
	LocalEvents      int
	LastAck          time.Time
}

// Result is the derived state.
type Result struct {
	State      string
	Exit       int
	NextAction []string
}

func (f Facts) now() time.Time {
	if f.Now.IsZero() {
		return time.Now()
	}
	return f.Now
}

func (f Facts) pendingJoin() bool {
	if f.Me == nil {
		return false
	}
	for _, j := range f.Me.JoinRequests {
		if j.Team == f.Team {
			return true
		}
	}
	return false
}

func (f Facts) pendingRepo() bool {
	r := f.Me
	return r != nil && r.Repo != nil && r.Repo.State == "pending" && (r.Repo.PendingTeam == "" || r.Repo.PendingTeam == f.Team)
}

var safeArg = regexp.MustCompile(`^[A-Za-z0-9@._+:-]+$`)

func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// joinQuote quotes as the server's join command does: only when needed.
func joinQuote(s string) string {
	if safeArg.MatchString(s) {
		return s
	}
	return shQuote(s)
}

// install is the next step that installs f's clone, with any further flags.
func (f Facts) install(flags ...string) string {
	cmd := "rig relay install"
	if f.Dir != "" {
		cmd += " --repo " + shQuote(f.Dir)
	}
	return strings.Join(append([]string{cmd}, flags...), " ")
}

// Derive applies the spec's state table in order.
func Derive(f Facts) Result {
	res := derive(f)
	// An expiring service token asks for a rerun without changing the state.
	if f.ServiceTokenPresent && res.Exit == ExitOK && f.serviceTokenExpiring() {
		res.NextAction = append(res.NextAction, f.install())
	}
	return res
}

func (f Facts) serviceTokenExpiring() bool {
	return !f.ServiceTokenExpires.IsZero() && f.ServiceTokenExpires.Sub(f.now()) <= tokenExpiringWindow
}

func derive(f Facts) Result {
	if f.Cred != CredOK {
		return Result{StateSignInRequired, ExitSignIn, []string{f.install("--invite", "-")}}
	}
	joinP, repoP := f.pendingJoin(), f.pendingRepo()
	if joinP || repoP {
		var next []string
		if joinP {
			next = append(next, "rig-hq admin join approve "+joinQuote(f.Team)+" "+joinQuote(f.Me.Subject))
		}
		if repoP {
			team := f.Me.Repo.PendingTeam
			if team == "" {
				team = f.Team
			}
			next = append(next, "rig-hq admin repo approve "+shQuote(team)+" "+shQuote(f.Repo))
		}
		return Result{StateApprovalRequired, ExitApproval, next}
	}
	if f.Command == CmdStatus && !f.ServiceTokenPresent && !f.ServiceInstalled {
		return Result{StateNotInstalled, ExitNotInstalled, []string{f.install()}}
	}
	if f.Unreachable != nil {
		return Result{StateSyncFailed, ExitSyncFailed, []string{f.install()}}
	}
	if f.ServiceTokenPresent && (f.SyncFailed || (f.Command == CmdStatus && !f.ServiceRunning)) {
		return Result{StateSyncFailed, ExitSyncFailed, []string{f.install()}}
	}
	if f.Command == CmdInstall && f.SyncFailed {
		return Result{StateSyncFailed, ExitSyncFailed, []string{f.install()}}
	}
	var repo string
	if f.Me != nil && f.Me.Repo != nil {
		repo = f.Me.Repo.State
	}
	if f.MintRefused {
		return Result{StateNotVisible, ExitNotVisible, []string{"ask an admin to map " + f.Repo + " to team " + f.Team}}
	}
	switch {
	case repo == "visible" && f.CheckpointAtHead:
		return Result{State: StateReady, Exit: ExitOK}
	case repo == "registered_empty" && f.LocalEvents == 0:
		return Result{State: StateReadyEmpty, Exit: ExitOK}
	case repo == "registered_empty":
		return Result{StateNotVisible, ExitNotVisible, []string{f.install("--from-start")}}
	case repo == "visible":
		return Result{StateNotVisible, ExitNotVisible, []string{f.install()}}
	}
	return Result{StateNotVisible, ExitNotVisible, []string{"ask an admin to map " + f.Repo + " to team " + f.Team}}
}

// Report is the --json document.
type Report struct {
	State        string       `json:"state"`
	Repo         string       `json:"repo"`
	Server       string       `json:"server"`
	Subject      string       `json:"subject"`
	Team         string       `json:"team"`
	Credential   Credential   `json:"credential"`
	ServiceToken TokenReport  `json:"service_token"`
	Service      ServiceState `json:"service"`
	JoinRequest  string       `json:"join_request,omitempty"`
	LastAck      *time.Time   `json:"last_ack"`
	UIURL        string       `json:"ui_url,omitempty"`
	NextAction   []string     `json:"next_action,omitempty"`
	Error        string       `json:"error,omitempty"`
}

// Credential is the sign-in state of the stored credential.
type Credential struct {
	State     string     `json:"state"`
	ExpiresAt *time.Time `json:"expires_at"`
}

// TokenReport is the service token section of the report.
type TokenReport struct {
	Present   bool       `json:"present"`
	ExpiresAt *time.Time `json:"expires_at"`
}

// ServiceState is the service section of the report.
type ServiceState struct {
	Installed bool `json:"installed"`
	Running   bool `json:"running"`
}

func tp(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	t = t.UTC()
	return &t
}

// NewReport derives the state from f and builds the document.
func NewReport(f Facts) Report {
	res := Derive(f)
	r := Report{
		State: res.State, Repo: f.Repo, Server: f.Server, Team: f.Team,
		ServiceToken: TokenReport{Present: f.ServiceTokenPresent, ExpiresAt: tp(f.ServiceTokenExpires)},
		Service:      ServiceState{Installed: f.ServiceInstalled, Running: f.ServiceRunning},
		LastAck:      tp(f.LastAck),
		NextAction:   res.NextAction,
	}
	if f.Me != nil {
		r.Subject, r.UIURL = f.Me.Subject, f.Me.UIURL
	}
	if f.pendingJoin() {
		r.JoinRequest = "pending"
	}
	cs := string(f.Cred)
	if f.Cred == CredOK {
		cs = "present"
		if !f.CredExpires.IsZero() && f.CredExpires.Sub(f.now()) <= credExpiringWindow {
			cs = "expiring"
		}
	}
	r.Credential = Credential{State: cs, ExpiresAt: tp(f.CredExpires)}
	switch {
	case f.Unreachable != nil:
		r.Error = f.Unreachable.Error()
	case res.State == StateSyncFailed:
		r.Error = f.SyncError
	}
	return r
}

// Text renders the human form of r.
func Text(r Report) string {
	var b strings.Builder
	fmt.Fprintf(&b, "state: %s\n", r.State)
	line := func(k, v string) {
		if v != "" {
			fmt.Fprintf(&b, "%s: %s\n", k, v)
		}
	}
	ts := func(t *time.Time) string {
		if t == nil {
			return ""
		}
		return t.Format(time.RFC3339)
	}
	line("repo", r.Repo)
	line("server", r.Server)
	line("subject", r.Subject)
	line("team", r.Team)
	cred := r.Credential.State
	if e := ts(r.Credential.ExpiresAt); e != "" {
		cred += " (expires " + e + ")"
	}
	line("credential", cred)
	tok := "absent"
	if r.ServiceToken.Present {
		tok = "present"
		if e := ts(r.ServiceToken.ExpiresAt); e != "" {
			tok += " (expires " + e + ")"
		}
	}
	line("service token", tok)
	fmt.Fprintf(&b, "service: installed=%t running=%t\n", r.Service.Installed, r.Service.Running)
	line("join request", r.JoinRequest)
	line("last ack", ts(r.LastAck))
	line("ui", r.UIURL)
	line("error", r.Error)
	for _, n := range r.NextAction {
		fmt.Fprintf(&b, "next: %s\n", n)
	}
	return b.String()
}
