// Command rig-hq is the rig-hq server.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/AindriuB/rig-hq/internal/admin"
	"github.com/AindriuB/rig-hq/internal/api"
	"github.com/AindriuB/rig-hq/internal/auth"
	"github.com/AindriuB/rig-hq/internal/auth/builtin"
	"github.com/AindriuB/rig-hq/internal/auth/oidc"
	"github.com/AindriuB/rig-hq/internal/config"
	"github.com/AindriuB/rig-hq/internal/feedapi"
	"github.com/AindriuB/rig-hq/internal/httpx"
	"github.com/AindriuB/rig-hq/internal/ingest"
	"github.com/AindriuB/rig-hq/internal/joinapi"
	"github.com/AindriuB/rig-hq/internal/meapi"
	"github.com/AindriuB/rig-hq/internal/metricsapi"
	"github.com/AindriuB/rig-hq/internal/noticeapi"
	"github.com/AindriuB/rig-hq/internal/orgapi"
	"github.com/AindriuB/rig-hq/internal/projection"
	"github.com/AindriuB/rig-hq/internal/relayapi"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/tasksapi"
	"github.com/AindriuB/rig-hq/internal/topicapi"
	"github.com/AindriuB/rig-hq/internal/workflowapi"
	"github.com/jackc/pgx/v5"
)

var version = "dev"

const usage = `usage: rig-hq <command>

commands:
  serve [--config FILE]  run the server
  migrate [--config FILE]
                         apply the database migrations
  admin token create --subject S --scope X [--scope Y] [--name N] [--ttl 90d]
  admin token list
  admin token revoke ID  manage builtin tokens (all accept --config FILE)
  admin team create NAME
  admin team delete NAME
  admin team list
  admin team show NAME
  admin member add TEAM SUBJECT
  admin member remove TEAM SUBJECT
  admin repo map TEAM KEY
  admin repo unmap TEAM KEY
  admin repo approve TEAM KEY
  admin repo reject TEAM KEY
  admin repo pending
  admin join pending
  admin join approve TEAM SUBJECT
  admin join reject TEAM SUBJECT
  admin topic create NAME
  admin topic delete NAME
  admin topic list
  admin team topic add TEAM TOPIC
  admin team topic remove TEAM TOPIC
  admin team invite TEAM --subject S [--expires 72h] [--public-url URL]
  admin invite list
  admin invite revoke ID
                         manage teams, members and repo mapping (all accept --config FILE)
  admin reproject [--repo KEY]
                         refold every task log (accepts --config FILE)
  version                print the version
  help                   show this help
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	code := run(ctx, os.Args[1:], os.Getenv, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	switch args[0] {
	case "version":
		fmt.Fprintln(stdout, version)
		return 0
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
		return 0
	case "serve":
		return serve(ctx, args[1:], getenv, stderr)
	case "migrate":
		return migrate(ctx, args[1:], getenv, stdout, stderr)
	case "admin":
		return adminCmd(ctx, args[1:], getenv, stdout, stderr)
	default:
		fmt.Fprintf(stderr, "rig-hq: unknown command %q\n\n%s", args[0], usage)
		return 2
	}
}

// loadConfig parses the --config flag (plus any extra flags registered by
// extra) and loads the configuration. It returns exit code 0 on success.
func loadConfig(name string, args []string, getenv func(string) string, stderr io.Writer, extra func(*flag.FlagSet)) (config.Config, []string, int) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	path := fs.String("config", getenv("RIGHQ_CONFIG"), "path to the JSON config file")
	if extra != nil {
		extra(fs)
	}
	if err := fs.Parse(args); err != nil {
		return config.Config{}, nil, 2
	}
	cfg, err := config.Load(*path, getenv)
	if err != nil {
		fmt.Fprintf(stderr, "rig-hq: %v\n", err)
		return config.Config{}, nil, 1
	}
	if cfg.DatabaseURL == "" {
		fmt.Fprintln(stderr, "rig-hq: database_url is required: set RIGHQ_DATABASE_URL")
		return config.Config{}, nil, 2
	}
	return cfg, fs.Args(), 0
}

// redact removes the DSN, and the password inside it, from an error message.
func redact(msg, dsn string) string {
	if dsn == "" {
		return msg
	}
	if u, err := url.Parse(dsn); err == nil && u.User != nil {
		if pw, ok := u.User.Password(); ok && pw != "" {
			msg = strings.ReplaceAll(msg, pw, "[redacted]")
		}
	}
	return strings.ReplaceAll(msg, dsn, "[redacted]")
}

// openStore opens and migrates the database. Errors never contain the DSN.
func openStore(ctx context.Context, cfg config.Config) (*postgres.Store, int, error) {
	st, err := postgres.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return nil, 1, errors.New(redact(err.Error(), cfg.DatabaseURL))
	}
	if err := st.Migrate(ctx); err != nil {
		st.Close()
		return nil, 1, errors.New(redact(err.Error(), cfg.DatabaseURL))
	}
	return st, 0, nil
}

func serve(ctx context.Context, args []string, getenv func(string) string, stderr io.Writer) int {
	cfg, _, code := loadConfig("serve", args, getenv, stderr, nil)
	if code != 0 {
		return code
	}
	var level slog.Level
	_ = level.UnmarshalText([]byte(cfg.Log.Level))
	log := slog.New(slog.NewJSONHandler(stderr, &slog.HandlerOptions{Level: level}))

	st, code, err := openStore(ctx, cfg)
	if err != nil {
		log.Error("database unavailable", "err", err)
		return code
	}
	defer st.Close()

	var a auth.Authenticator
	switch cfg.Auth.Mode {
	case "oidc":
		a, err = oidc.New(ctx, oidc.Config{
			Issuer: cfg.Auth.OIDC.Issuer, Audiences: cfg.Auth.OIDC.Audiences,
			ClientIDs: cfg.Auth.OIDC.ClientIDs, RealmID: auth.DefaultRealmID,
		})
		if err != nil {
			log.Error("oidc setup failed", "issuer", cfg.Auth.OIDC.Issuer, "err", err)
			return 1
		}
	default:
		a = builtin.New(admin.Lookup(st), time.Now)
	}

	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		log.Error("listen failed", "err", err)
		return 1
	}
	lctx, stopListen := context.WithCancel(context.Background())
	defer stopListen()
	listener := st.Listen(lctx, log)
	var routes []api.Route
	routes = append(routes, ingest.Routes(ingest.Deps{Store: st, Log: log, Fold: projection.Folder(cfg.FinalStates)})...)
	routes = append(routes, tasksapi.Routes(tasksapi.Deps{Store: st, Log: log})...)
	routes = append(routes, orgapi.Routes(orgapi.Deps{Store: st, Log: log, Now: time.Now, FinalStates: cfg.FinalStates})...)
	routes = append(routes, metricsapi.Routes(metricsapi.Deps{Store: st, Log: log, Now: time.Now, FinalStates: cfg.FinalStates})...)
	routes = append(routes, workflowapi.Routes(workflowapi.Deps{Store: st, Log: log, FinalStates: cfg.FinalStates})...)
	routes = append(routes, meapi.Routes(meapi.Deps{Store: st, Log: log, UIURL: cfg.UIURL})...)
	routes = append(routes, relayapi.Routes(relayapi.Deps{Store: st, Log: log, Mode: cfg.Auth.Mode, PublicURL: cfg.PublicURL, Now: time.Now})...)
	routes = append(routes, joinapi.Routes(joinapi.Deps{Store: st, Log: log})...)
	routes = append(routes, noticeapi.Routes(noticeapi.Deps{Store: st, Log: log})...)
	routes = append(routes, topicapi.Routes(topicapi.Deps{Store: st, Log: log})...)
	routes = append(routes, feedapi.Routes(feedapi.Deps{Store: st, Log: log})...)
	routes = append(routes, feedapi.StreamRoutes(feedapi.StreamDeps{Store: st, Wake: listener, Log: log})...)
	for i := range routes {
		if routes[i].Public {
			continue
		}
		routes[i].Handler = auth.Middleware(a)(auth.RepoGuard(routes[i].Pattern, routes[i].Handler))
	}
	srvAPI := api.NewServer(api.Options{
		Version: version, Logger: log,
		Ready:  []api.ReadyCheck{{Name: "database", Check: st.Ping}},
		V1:     auth.Middleware(a)(httpx.NotFound),
		Routes: routes,
	})
	srv := &http.Server{Handler: srvAPI.Handler(), ReadHeaderTimeout: 10 * time.Second}

	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	log.Info("serving", "addr", ln.Addr().String(), "mode", cfg.Auth.Mode, "version", version)

	select {
	case err := <-errc:
		log.Error("server failed", "err", err)
		return 1
	case <-ctx.Done():
	}
	srvAPI.Drain()
	stopListen()
	sctx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(sctx); err != nil {
		log.Error("shutdown failed", "err", err)
		return 1
	}
	if err := <-errc; !errors.Is(err, http.ErrServerClosed) {
		return 1
	}
	log.Info("stopped")
	return 0
}

func migrate(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	cfg, _, code := loadConfig("migrate", args, getenv, stderr, nil)
	if code != 0 {
		return code
	}
	st, code, err := openStore(ctx, cfg)
	if err != nil {
		fmt.Fprintf(stderr, "rig-hq: %v\n", err)
		return code
	}
	defer st.Close()
	v, err := schemaVersion(ctx, cfg.DatabaseURL)
	if err != nil {
		fmt.Fprintf(stderr, "rig-hq: %s\n", redact(err.Error(), cfg.DatabaseURL))
		return 1
	}
	fmt.Fprintf(stdout, "migrations up to date (version %d)\n", v)
	return 0
}

type listFlag []string

func (l *listFlag) String() string     { return strings.Join(*l, ",") }
func (l *listFlag) Set(v string) error { *l = append(*l, v); return nil }

func adminCmd(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	if len(args) >= 1 && (args[0] == "team" || args[0] == "member" || args[0] == "repo" || args[0] == "join" || args[0] == "topic" || args[0] == "invite") {
		return adminOrg(ctx, args, getenv, stdout, stderr)
	}
	if len(args) >= 1 && args[0] == "reproject" {
		return adminReproject(ctx, args[1:], getenv, stdout, stderr)
	}
	if len(args) < 2 || args[0] != "token" {
		fmt.Fprint(stderr, usage)
		return 2
	}
	sub, rest := args[1], args[2:]
	var (
		subject, name, ttl string
		scopes             listFlag
	)
	switch sub {
	case "create", "list", "revoke":
	default:
		fmt.Fprintf(stderr, "rig-hq: unknown admin token command %q\n\n%s", sub, usage)
		return 2
	}
	cfg, pos, code := loadConfig("admin token "+sub, rest, getenv, stderr, func(fs *flag.FlagSet) {
		if sub == "create" {
			fs.StringVar(&subject, "subject", "", "token subject")
			fs.StringVar(&name, "name", "", "token name")
			fs.StringVar(&ttl, "ttl", "", "lifetime: <n>d or a Go duration (default 90d)")
			fs.Var(&scopes, "scope", "scope to grant (repeatable)")
		}
	})
	if code != 0 {
		return code
	}
	fail := func(err error) int {
		fmt.Fprintf(stderr, "rig-hq: %s\n", redact(err.Error(), cfg.DatabaseURL))
		return 1
	}
	if (sub == "revoke" && len(pos) != 1) || (sub != "revoke" && len(pos) != 0) {
		fmt.Fprint(stderr, usage)
		return 2
	}
	var d time.Duration
	if sub == "create" {
		var err error
		if d, err = admin.ParseTTL(ttl); err != nil {
			return fail(err)
		}
	}
	st, code, err := openStore(ctx, cfg)
	if err != nil {
		return fail(err)
	}
	defer st.Close()
	now := time.Now().UTC()
	switch sub {
	case "create":
		c, err := admin.CreateToken(ctx, st, now, subject, name, scopes, d)
		if err != nil {
			return fail(err)
		}
		fmt.Fprintln(stdout, c.Plaintext)
		fmt.Fprintf(stdout, "id: %s\nexpires: %s\n", c.ID, c.ExpiresAt.UTC().Format(time.RFC3339))
	case "list":
		rows, err := admin.ListTokens(ctx, st, now)
		if err != nil {
			return fail(err)
		}
		for _, r := range rows {
			fmt.Fprintf(stdout, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", r.ID, r.Subject, r.Name, strings.Join(r.Scopes, ","),
				r.CreatedAt.UTC().Format(time.RFC3339), r.ExpiresAt.UTC().Format(time.RFC3339), r.Status)
		}
	case "revoke":
		if err := admin.RevokeToken(ctx, st, now, pos[0]); err != nil {
			return fail(err)
		}
		fmt.Fprintf(stdout, "revoked %s\n", pos[0])
	}
	return 0
}

// schemaVersion reads the highest applied migration version.
func schemaVersion(ctx context.Context, dsn string) (int, error) {
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return 0, err
	}
	defer conn.Close(context.WithoutCancel(ctx))
	var v int
	err = conn.QueryRow(ctx, `select coalesce(max(version), 0) from schema_migrations`).Scan(&v)
	return v, err
}

// adminReproject refolds every task log, or those of --repo.
func adminReproject(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	var repo string
	repoSet := false
	cfg, pos, code := loadConfig("admin reproject", args, getenv, stderr, func(fs *flag.FlagSet) {
		fs.Func("repo", "only the task logs of this repo key", func(v string) error {
			repo, repoSet = v, true
			return nil
		})
	})
	if code != 0 {
		return code
	}
	if len(pos) != 0 || (repoSet && repo == "") {
		fmt.Fprint(stderr, usage)
		return 2
	}
	fail := func(err error) int {
		fmt.Fprintf(stderr, "rig-hq: %s\n", redact(err.Error(), cfg.DatabaseURL))
		return 1
	}
	st, _, err := openStore(ctx, cfg)
	if err != nil {
		return fail(err)
	}
	defer st.Close()
	n, err := admin.Reproject(ctx, st, projection.Folder(cfg.FinalStates), repo)
	if err != nil {
		return fail(err)
	}
	fmt.Fprintf(stdout, "reprojected %d tasks\n", n)
	return 0
}

// orgArgs is the positional argument count of each `admin team|member|repo`
// subcommand.
var orgArgs = map[string]int{
	"team create": 1, "team delete": 1, "team list": 0, "team show": 1,
	"member add": 2, "member remove": 2, "repo map": 2, "repo unmap": 2, "repo approve": 2,
	"repo reject": 2, "repo pending": 0, "join pending": 0, "join approve": 2, "join reject": 2,
	"topic create": 1, "topic delete": 1, "topic list": 0,
	"team topic add": 2, "team topic remove": 2,
	"team invite": 1, "invite list": 0, "invite revoke": 1,
}

func adminOrg(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	if len(args) < 2 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	name, rest := args[0]+" "+args[1], args[2:]
	if args[0] == "team" && args[1] == "topic" {
		if len(args) < 3 {
			fmt.Fprint(stderr, usage)
			return 2
		}
		name, rest = name+" "+args[2], args[3:]
	}
	want, ok := orgArgs[name]
	if !ok {
		fmt.Fprintf(stderr, "rig-hq: unknown admin %s command %q\n\n%s", args[0], strings.TrimPrefix(name, args[0]+" "), usage)
		return 2
	}
	var subject, expires, publicURL string
	if name == "team invite" && len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		// The team comes first: move it behind the flags for flag parsing.
		rest = append(append([]string{}, rest[1:]...), rest[0])
	}
	cfg, pos, code := loadConfig("admin "+name, rest, getenv, stderr, func(fs *flag.FlagSet) {
		if name == "team invite" {
			fs.StringVar(&subject, "subject", "", "invitee subject")
			fs.StringVar(&expires, "expires", "", "lifetime: <n>d or a Go duration (default 72h)")
			fs.StringVar(&publicURL, "public-url", "", "server URL in the invite (default RIGHQ_PUBLIC_URL)")
		}
	})
	if code != 0 {
		return code
	}
	if len(pos) != want {
		fmt.Fprint(stderr, usage)
		return 2
	}
	fail := func(err error) int {
		fmt.Fprintf(stderr, "rig-hq: %s\n", redact(err.Error(), cfg.DatabaseURL))
		return 1
	}
	var inviteTTL time.Duration
	if name == "team invite" {
		if publicURL == "" {
			publicURL = cfg.PublicURL
		}
		if publicURL == "" {
			fmt.Fprintln(stderr, "rig-hq: public URL is required: set --public-url or RIGHQ_PUBLIC_URL")
			return 2
		}
		if subject == "" {
			fmt.Fprintln(stderr, "rig-hq: --subject is required")
			return 2
		}
		var err error
		if inviteTTL, err = admin.ParseInviteTTL(expires); err != nil {
			return fail(err)
		}
		if err := checkPublicURL(publicURL); err != nil {
			fmt.Fprintf(stderr, "rig-hq: %v\n", err)
			return 2
		}
	}
	switch name {
	case "topic create":
		if err := admin.ValidTopicName(pos[0]); err != nil {
			return fail(err)
		}
	case "repo approve", "repo reject":
		if err := admin.ValidApproval(pos[0], pos[1]); err != nil {
			return fail(err)
		}
	case "join approve", "join reject":
		if err := admin.ValidJoinDecision(pos[0], pos[1]); err != nil {
			return fail(err)
		}
	}
	st, _, err := openStore(ctx, cfg)
	if err != nil {
		return fail(err)
	}
	defer st.Close()
	switch name {
	case "team create":
		err = admin.CreateTeam(ctx, st, pos[0])
		if err == nil {
			fmt.Fprintf(stdout, "created team %s\n", pos[0])
		}
	case "team delete":
		err = admin.DeleteTeam(ctx, st, pos[0])
		if err == nil {
			fmt.Fprintf(stdout, "deleted team %s\n", pos[0])
		}
	case "team list":
		var ts []postgres.Team
		if ts, err = admin.ListTeams(ctx, st); err == nil {
			for _, t := range ts {
				fmt.Fprintf(stdout, "%s\tmembers=%d\trepos=%d\n", t.Name, len(t.Members), len(t.Repos))
			}
		}
	case "team show":
		var t postgres.Team
		if t, err = admin.ShowTeam(ctx, st, pos[0]); err == nil {
			for _, m := range t.Members {
				fmt.Fprintf(stdout, "member\t%s\n", m)
			}
			for _, r := range t.Repos {
				fmt.Fprintf(stdout, "repo\t%s\n", r)
			}
			var tps []string
			if tps, err = admin.TeamTopics(ctx, st, pos[0]); err == nil {
				for _, n := range tps {
					fmt.Fprintf(stdout, "topic\t%s\n", n)
				}
			}
		}
	case "member add":
		if err = admin.AddMember(ctx, st, pos[0], pos[1]); err == nil {
			fmt.Fprintf(stdout, "added %s to %s\n", pos[1], pos[0])
		}
	case "member remove":
		if err = admin.RemoveMember(ctx, st, pos[0], pos[1]); err == nil {
			fmt.Fprintf(stdout, "removed %s from %s\n", pos[1], pos[0])
		}
	case "repo map":
		if err = admin.MapRepo(ctx, st, pos[0], pos[1]); err == nil {
			fmt.Fprintf(stdout, "mapped %s to %s\n", pos[1], pos[0])
		}
	case "repo approve":
		if err = admin.ApproveRegistration(ctx, st, pos[0], pos[1]); err == nil {
			fmt.Fprintf(stdout, "approved %s for %s\n", pos[1], pos[0])
		}
	case "repo reject":
		if err = admin.RejectRegistration(ctx, st, pos[0], pos[1]); err == nil {
			fmt.Fprintf(stdout, "rejected %s for %s\n", pos[1], pos[0])
		}
	case "repo pending":
		var rs []postgres.Registration
		if rs, err = admin.PendingRegistrations(ctx, st); err == nil {
			for _, r := range rs {
				fmt.Fprintf(stdout, "%d\t%s\t%s\t%s\t%s\n", r.ID, r.Team, r.RepoKey, r.RequestedBy, r.RequestedAt.UTC().Format(time.RFC3339))
			}
		}
	case "join pending":
		var js []postgres.JoinRequest
		if js, err = admin.PendingJoins(ctx, st); err == nil {
			for _, j := range js {
				fmt.Fprintf(stdout, "%d\t%s\t%s\t%s\n", j.ID, j.Team, j.RequestedBy, j.RequestedAt.UTC().Format(time.RFC3339))
			}
		}
	case "join approve":
		if err = admin.ApproveJoin(ctx, st, pos[0], pos[1]); err == nil {
			fmt.Fprintf(stdout, "approved %s for %s\n", pos[1], pos[0])
		}
	case "join reject":
		if err = admin.RejectJoin(ctx, st, pos[0], pos[1]); err == nil {
			fmt.Fprintf(stdout, "rejected %s for %s\n", pos[1], pos[0])
		}
	case "topic create":
		if err = admin.CreateTopic(ctx, st, pos[0]); err == nil {
			fmt.Fprintf(stdout, "created topic %s\n", pos[0])
		}
	case "topic delete":
		if err = admin.DeleteTopic(ctx, st, pos[0]); err == nil {
			fmt.Fprintf(stdout, "deleted topic %s\n", pos[0])
		}
	case "topic list":
		var ns []string
		if ns, err = admin.ListTopics(ctx, st); err == nil {
			for _, n := range ns {
				fmt.Fprintln(stdout, n)
			}
		}
	case "team topic add":
		if err = admin.SubscribeTeam(ctx, st, pos[0], pos[1]); err == nil {
			fmt.Fprintf(stdout, "subscribed %s to %s\n", pos[0], pos[1])
		}
	case "team topic remove":
		if err = admin.UnsubscribeTeam(ctx, st, pos[0], pos[1]); err == nil {
			fmt.Fprintf(stdout, "unsubscribed %s from %s\n", pos[0], pos[1])
		}
	case "team invite":
		var c admin.CreatedInvite
		createdBy := getenv("USER")
		if c, err = admin.CreateInvite(ctx, st, time.Now().UTC(), pos[0], subject, createdBy, inviteTTL); err == nil {
			invite := strings.TrimRight(publicURL, "/") + "#" + c.Code
			fmt.Fprintf(stdout, "%s\n\nPaste on stdin:   rig relay install --invite -\nOr from the env:  RIGHQ_RELAY_INVITE=%s rig relay install\n\nid: %s\nexpires: %s\n",
				invite, invite, c.ID, c.ExpiresAt.UTC().Format(time.RFC3339))
		}
	case "invite list":
		var rs []admin.InviteRow
		now := time.Now().UTC()
		if rs, err = admin.ListInvites(ctx, st, now); err == nil {
			for _, r := range rs {
				fmt.Fprintf(stdout, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", r.ID, r.Team, r.Subject, r.CreatedBy,
					r.CreatedAt.UTC().Format(time.RFC3339), r.ExpiresAt.UTC().Format(time.RFC3339), r.Status, r.UsedTokenID)
			}
		}
	case "invite revoke":
		if err = admin.RevokeInvite(ctx, st, time.Now().UTC(), pos[0]); err == nil {
			fmt.Fprintf(stdout, "revoked %s\n", pos[0])
		}
	case "repo unmap":
		if err = admin.UnmapRepo(ctx, st, pos[0], pos[1]); err == nil {
			fmt.Fprintf(stdout, "unmapped %s from %s\n", pos[1], pos[0])
		}
	}
	if err != nil {
		return fail(err)
	}
	return 0
}

// checkPublicURL requires an absolute http(s) URL with no query or fragment,
// and https unless the host is loopback (relayconf refuses other http).
func checkPublicURL(s string) error {
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(s, "#") {
		return errors.New("public URL must be an absolute http or https URL with no query or fragment")
	}
	if u.User != nil {
		return errors.New("public URL must not contain userinfo")
	}
	if u.Scheme == "http" && !loopbackHost(u.Hostname()) {
		return errors.New("public URL: http is only allowed for a loopback host")
	}
	return nil
}

// loopbackHost matches relayconf: localhost, 127.0.0.0/8 and ::1.
func loopbackHost(h string) bool {
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && (ip.Equal(net.IPv6loopback) || (ip.To4() != nil && ip.To4()[0] == 127))
}
