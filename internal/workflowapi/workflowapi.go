// Package workflowapi serves the observed workflow graphs: per workflow its
// states with current task counts and final flags, and its edges with
// transition counts, scoped to the caller's teams unless it holds org-wide read.
package workflowapi

import (
	"context"
	"log/slog"
	"net/http"
	"sort"

	"github.com/AindriuB/rig-hq/internal/access"
	"github.com/AindriuB/rig-hq/internal/api"
	"github.com/AindriuB/rig-hq/internal/auth"
	"github.com/AindriuB/rig-hq/internal/config"
	"github.com/AindriuB/rig-hq/internal/httpx"
	"github.com/AindriuB/rig-hq/internal/store/postgres"
	"github.com/AindriuB/rig-hq/internal/workflowdef"
)

// Store is the part of the Postgres store the handler needs.
type Store interface {
	TeamsOf(ctx context.Context, realm int64, subject string) ([]string, error)
	WorkflowObservations(ctx context.Context, realm int64, teams []string) (postgres.WorkflowObservations, error)
}

// Deps are the handler's dependencies.
type Deps struct {
	Store Store
	Log   *slog.Logger
	// FinalStates says which states count as finished; the zero value is merged, done.
	FinalStates config.FinalStates
}

// Routes returns the workflows route.
func Routes(d Deps) []api.Route {
	h := &handler{d}
	return []api.Route{{Pattern: "GET /v1/workflows", Handler: auth.RequireScope(auth.ScopeRead, http.HandlerFunc(h.list))}}
}

type handler struct{ d Deps }

// State is one node of a WorkflowGraph.
type State struct {
	Name  string `json:"name"`
	Final bool   `json:"final"`
	Count int64  `json:"count"`
}

// Edge is one edge of a WorkflowGraph.
type Edge struct {
	From  string `json:"from"`
	To    string `json:"to"`
	Count int64  `json:"count"`
}

// Graph is one workflow; Version is null when no task recorded one.
type Graph struct {
	Name    string `json:"name"`
	Version *int64 `json:"version"`
	// Initial is the stored definition's initial state; absent without one.
	Initial string  `json:"initial,omitempty"`
	States  []State `json:"states"`
	Edges   []Edge  `json:"edges"`
}

// List is the response body.
type List struct {
	Items []Graph `json:"items"`
}

func (h *handler) list(w http.ResponseWriter, r *http.Request) {
	if _, ok := httpx.Query(w, r); !ok {
		return
	}
	p, _ := auth.FromContext(r.Context())
	sc, err := access.Resolve(r.Context(), h.d.Store.TeamsOf, p)
	if err != nil {
		httpx.StoreError(w, h.d.Log, err)
		return
	}
	obs, err := h.d.Store.WorkflowObservations(r.Context(), p.RealmID, sc.TeamFilter())
	if err != nil {
		httpx.StoreError(w, h.d.Log, err)
		return
	}
	httpx.JSONWithETag(w, r, build(obs, h.d.FinalStates, h.d.Log))
}

func build(obs postgres.WorkflowObservations, fs config.FinalStates, log *slog.Logger) List {
	defs := map[string]workflowdef.Definition{}
	for _, d := range obs.Definitions {
		def, err := workflowdef.Parse(d.Raw)
		if err != nil {
			if log != nil {
				log.Warn("stored workflow definition does not parse", "workflow", d.Workflow, "version", d.Version, "err", err)
			}
			continue
		}
		defs[d.Workflow] = def
	}
	byName := map[string]*Graph{}
	counts := map[string]map[string]int64{}
	out := List{Items: []Graph{}}
	for _, v := range obs.Versions {
		g := &Graph{Name: v.Workflow, States: []State{}, Edges: []Edge{}}
		if v.Version > 0 {
			ver := v.Version
			g.Version = &ver
		}
		byName[v.Workflow] = g
		counts[v.Workflow] = map[string]int64{}
	}
	for _, s := range obs.States {
		if _, ok := counts[s.Workflow]; ok {
			counts[s.Workflow][s.State] += s.Count
		}
	}
	edgeSum := map[string]map[[2]string]int64{}
	for _, e := range obs.Edges {
		c, ok := counts[e.Workflow]
		if !ok {
			continue
		}
		for _, st := range []string{e.From, e.To} {
			if _, seen := c[st]; !seen && st != "" {
				c[st] = 0
			}
		}
		if e.From != "" {
			g := byName[e.Workflow]
			from := e.From
			if d, has := defs[e.Workflow]; has {
				from, _ = d.EdgeFrom(e.From, e.To)
				if edgeSum[e.Workflow] == nil {
					edgeSum[e.Workflow] = map[[2]string]int64{}
				}
				edgeSum[e.Workflow][[2]string{from, e.To}] += e.Count
				continue
			}
			g.Edges = append(g.Edges, Edge{From: from, To: e.To, Count: e.Count})
		}
	}
	for name, g := range byName {
		if d, has := defs[name]; has {
			g.Initial = d.Initial
			for _, st := range d.States() {
				if _, seen := counts[name][st]; !seen {
					counts[name][st] = 0
				}
			}
			for _, de := range d.Edges() {
				k := [2]string{de[0], de[1]}
				if _, seen := edgeSum[name][k]; !seen {
					if edgeSum[name] == nil {
						edgeSum[name] = map[[2]string]int64{}
					}
					edgeSum[name][k] = 0
				}
			}
			for k, n := range edgeSum[name] {
				g.Edges = append(g.Edges, Edge{From: k[0], To: k[1], Count: n})
			}
			final := map[string]bool{}
			for _, f := range d.Final {
				final[f] = true
			}
			for st, n := range counts[name] {
				g.States = append(g.States, State{Name: st, Final: final[st], Count: n})
			}
		} else {
			for st, n := range counts[name] {
				g.States = append(g.States, State{Name: st, Final: fs.IsFinal(name, st), Count: n})
			}
		}
		sort.Slice(g.States, func(i, j int) bool { return g.States[i].Name < g.States[j].Name })
		sort.Slice(g.Edges, func(i, j int) bool {
			if g.Edges[i].From != g.Edges[j].From {
				return g.Edges[i].From < g.Edges[j].From
			}
			return g.Edges[i].To < g.Edges[j].To
		})
		out.Items = append(out.Items, *g)
	}
	sort.Slice(out.Items, func(i, j int) bool { return out.Items[i].Name < out.Items[j].Name })
	return out
}
