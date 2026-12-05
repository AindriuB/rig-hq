package workflowapi_test

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/AindriuB/rig-hq/internal/auth"
	"github.com/AindriuB/rig-hq/internal/config"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/store/postgres/pgtest"
	"github.com/AindriuB/rig-hq/internal/workflowapi"
	"github.com/AindriuB/rig-hq/internal/workflowdef"
	"github.com/jackc/pgx/v5"
)

func kitDef(t *testing.T, mutate func(*workflowdef.Definition)) []byte {
	t.Helper()
	raw, err := os.ReadFile("../workflowdef/testdata/kit-loop.json")
	if err != nil {
		t.Fatal(err)
	}
	d, err := workflowdef.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if mutate != nil {
		mutate(&d)
	}
	enc, err := d.Encode()
	if err != nil {
		t.Fatal(err)
	}
	return enc
}

func putDef(t *testing.T, s *postgres.Store, realm int64, name string, v int, enc []byte) {
	t.Helper()
	if err := s.PutWorkflowDefinition(ctx, realm, name, v, enc, time.Now()); err != nil {
		t.Fatal(err)
	}
}

func declaredFixture(t *testing.T, fs config.FinalStates) (*postgres.Store, func(tok string) workflowapi.Graph) {
	s, h := server(t, fs)
	addTask(t, s, fs, "r", "A", "kit-loop", 1, "planned", "implementing", "reviewed", "verified", "merged")
	addTask(t, s, fs, "r", "B", "kit-loop", 1, "planned", "implementing", "stopped")
	addTask(t, s, fs, "r", "C", "kit-loop", 1, "planned", "implementing", "changes", "implementing")
	addTask(t, s, fs, "r", "D", "kit-loop", 1, "planned", "stopped")
	addTask(t, s, fs, "r", "E", "kit-loop", 1, "merged", "planned")
	return s, func(tok string) workflowapi.Graph {
		got := decode(t, do(h, tok, "/v1/workflows"))
		if len(got.Items) != 1 {
			t.Fatalf("%+v", got)
		}
		return got.Items[0]
	}
}

func edgeMap(g workflowapi.Graph) map[string]int64 {
	m := map[string]int64{}
	for _, e := range g.Edges {
		m[e.From+">"+e.To] = e.Count
	}
	return m
}

func TestDeclaredGraphKitLoop(t *testing.T) {
	var fs config.FinalStates
	if err := json.Unmarshal([]byte(`{"workflows":{"kit-loop":["verified"]}}`), &fs); err != nil {
		t.Fatal(err)
	}
	s, get := declaredFixture(t, fs)
	putDef(t, s, 1, "kit-loop", 1, kitDef(t, nil))
	g := get("admin")
	if g.Initial != "planned" {
		t.Fatalf("initial %q", g.Initial)
	}
	em := edgeMap(g)
	for k, n := range map[string]int64{"*>stopped": 2, "planned>implementing": 3, "implementing>changes": 1,
		"changes>implementing": 1, "merged>planned": 1, "planned>intake": 0, "stopped>resumed": 0} {
		if got, ok := em[k]; !ok || got != n {
			t.Errorf("edge %s = %d,%v want %d", k, got, ok, n)
		}
	}
	for _, k := range []string{"implementing>stopped", "planned>stopped"} {
		if _, ok := em[k]; ok {
			t.Errorf("edge %s present", k)
		}
	}
	var sum int64
	for _, e := range g.Edges {
		sum += e.Count
	}
	if sum != 11 {
		t.Errorf("sum %d", sum)
	}
	if g.Edges[0].From != "*" {
		t.Errorf("order %+v", g.Edges[0])
	}
	st := map[string]workflowapi.State{}
	for _, x := range g.States {
		st[x.Name] = x
	}
	if len(st) != 12 {
		t.Errorf("%d states", len(st))
	}
	if st["merged"] != (workflowapi.State{Name: "merged", Final: true, Count: 1}) ||
		st["stopped"] != (workflowapi.State{Name: "stopped", Count: 2}) ||
		st["intake"] != (workflowapi.State{Name: "intake"}) || st["verified"].Final {
		t.Errorf("%+v", st)
	}
	if _, ok := st["done"]; ok {
		t.Error("done present")
	}
}

func TestDeclaredExplicitBeatsWildcard(t *testing.T) {
	s, get := declaredFixture(t, config.FinalStates{})
	putDef(t, s, 1, "kit-loop", 1, kitDef(t, func(d *workflowdef.Definition) {
		d.Transitions = append(d.Transitions, workflowdef.Transition{From: []string{"implementing"}, To: "stopped"})
	}))
	em := edgeMap(get("admin"))
	if em["implementing>stopped"] != 1 || em["*>stopped"] != 1 {
		t.Fatalf("%v", em)
	}
}

func TestDeclaredFallback(t *testing.T) {
	fs := config.FinalStates{}
	s, get := declaredFixture(t, fs)
	today := get("admin")
	if today.Initial != "" {
		t.Fatal("initial without definition")
	}
	enc := kitDef(t, nil)
	putDef(t, s, 1, "kit-loop", 2, enc)
	putDef(t, s, 1, "other", 1, enc)
	if got := get("admin"); !reflect.DeepEqual(got, today) {
		t.Fatalf("%+v", got)
	}
	// A row that no longer parses is ignored.
	putDef(t, s, 1, "kit-loop", 1, []byte("not json"))
	if got := get("admin"); !reflect.DeepEqual(got, today) {
		t.Fatalf("%+v", got)
	}
}

func TestDeclaredNullVersion(t *testing.T) {
	s, h := server(t, config.FinalStates{})
	addTask(t, s, config.FinalStates{}, "r", "A", "w", 0, "planned", "implementing")
	putDef(t, s, 1, "w", 1, kitDef(t, nil))
	got := decode(t, do(h, "admin", "/v1/workflows"))
	if got.Items[0].Initial != "" || got.Items[0].Version != nil || len(got.Items[0].States) != 2 {
		t.Fatalf("%+v", got)
	}
}

func TestDeclaredUsesReportedVersion(t *testing.T) {
	fs := config.FinalStates{}
	s, h := server(t, fs)
	addTask(t, s, fs, "r", "A", "kit-loop", 1, "planned", "implementing", "reviewed")
	addTask(t, s, fs, "r", "B", "kit-loop", 2, "planned", "implementing")
	putDef(t, s, 1, "kit-loop", 1, kitDef(t, func(d *workflowdef.Definition) { d.Initial = "v1" }))
	putDef(t, s, 1, "kit-loop", 2, kitDef(t, func(d *workflowdef.Definition) {
		d.Transitions = []workflowdef.Transition{{From: []string{"planned"}, To: "implementing"}}
		d.Initial = "v2"
		d.Final = []string{"implementing"}
	}))
	g := decode(t, do(h, "admin", "/v1/workflows")).Items[0]
	em := edgeMap(g)
	if g.Initial != "v2" || em["implementing>reviewed"] != 1 || em["planned>implementing"] != 2 || len(em) != 2 {
		t.Fatalf("%+v", g)
	}
}

func TestDeclaredVisibility(t *testing.T) {
	fs := config.FinalStates{}
	s, h := server(t, fs)
	for _, n := range []string{"t1", "t2"} {
		if err := s.CreateTeam(ctx, 1, n); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.AddMember(ctx, 1, "t1", "tess"); err != nil {
		t.Fatal(err)
	}
	for _, tr := range [][2]string{{"t1", "r1"}, {"t2", "r2"}} {
		if err := s.MapRepo(ctx, 1, tr[0], tr[1]); err != nil {
			t.Fatal(err)
		}
	}
	addTask(t, s, fs, "r1", "A", "kit-loop", 1, "planned", "implementing")
	addTask(t, s, fs, "r2", "B", "kit-loop", 1, "planned", "implementing")
	addTask(t, s, fs, "r2", "C", "hidden", 1, "planned")
	putDef(t, s, 1, "kit-loop", 1, kitDef(t, nil))
	putDef(t, s, 1, "hidden", 1, kitDef(t, nil))
	got := decode(t, do(h, "t1", "/v1/workflows"))
	if len(got.Items) != 1 {
		t.Fatalf("%+v", got)
	}
	g := got.Items[0]
	em := edgeMap(g)
	if g.Initial != "planned" || len(g.States) != 12 || em["planned>implementing"] != 1 || em["planned>intake"] != 0 {
		t.Fatalf("%+v", g)
	}
}

func TestInitialOmittedWhenEmpty(t *testing.T) {
	b, _ := json.Marshal(workflowapi.Graph{Initial: "p"})
	if string(b) != `{"name":"","version":null,"initial":"p","states":null,"edges":null}` {
		t.Fatalf("%s", b)
	}
}

func TestDeclaredOtherRealmIgnored(t *testing.T) {
	dsn := pgtest.DSN(t)
	s := pgtest.Open(t, dsn)
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	if _, err := c.Exec(ctx, `insert into realms (id, name) values (2, 'other')`); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	for _, r := range workflowapi.Routes(workflowapi.Deps{Store: s, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}) {
		mux.Handle(r.Pattern, r.Handler)
	}
	h := auth.Middleware(authn{})(mux)
	addTask(t, s, config.FinalStates{}, "r", "A", "kit-loop", 1, "planned", "implementing")
	putDef(t, s, 2, "kit-loop", 1, kitDef(t, nil))
	g := decode(t, do(h, "admin", "/v1/workflows")).Items[0]
	if g.Initial != "" || len(g.States) != 2 || len(g.Edges) != 1 {
		t.Fatalf("%+v", g)
	}
}
