package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// hqFake is an HQ with just the onboarding routes. Tokens it knows: devTokens
// (developer) and those it mints (service, write only).
type hqFake struct {
	srv *httptest.Server
	mu  sync.Mutex

	devTokens map[string]bool
	svc       map[string]string // service token -> id
	svcKey    map[string]string // token id -> repo and clone_id it was minted for
	revoked   map[string]bool   // token id
	reqs      []hqReq
	delStatus map[string][]int // token id -> status of each DELETE aimed at it

	subject   string
	mode      string
	scopes    []string
	teams     []string
	joins     []string
	repoState string
	pendingTo string
	redeem    map[string]string // invite code -> team

	redeemCode  int    // non-zero: redeem answers this status
	redeemOIDC  bool   // redeem answers 409 MODE_UNSUPPORTED
	mintLog     string // file that gets a MINT line per mint
	mintRefused bool
	mintErr     int
	revokeCode  int  // 0 = 204
	denySvcAuth bool // DELETE with a service token answers 401
	down        bool
	minted      int
	ingest      []string
}

type hqReq struct{ Method, Path, Token, Body string }

func newHQ(t *testing.T) *hqFake {
	h := &hqFake{
		devTokens: map[string]bool{"tok": true},
		svc:       map[string]string{}, delStatus: map[string][]int{}, svcKey: map[string]string{}, revoked: map[string]bool{}, redeem: map[string]string{},
		subject: "dev@example.com", mode: "builtin", scopes: []string{"rig.read", "rig.repos:register", "rig.teams:join"},
		teams: []string{"t1"}, repoState: "not_registered",
	}
	h.srv = httptest.NewServer(http.HandlerFunc(h.serve))
	t.Cleanup(h.srv.Close)
	return h
}

func (h *hqFake) url() string { return h.srv.URL }

func (h *hqFake) calls(method, path string) []hqReq {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []hqReq
	for _, r := range h.reqs {
		if r.Method == method && strings.HasPrefix(r.Path, path) {
			out = append(out, r)
		}
	}
	return out
}

func (h *hqFake) paths() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var p []string
	for _, r := range h.reqs {
		p = append(p, r.Method+" "+strings.SplitN(r.Path, "?", 2)[0])
	}
	return strings.Join(p, ",")
}

func hqErr(w http.ResponseWriter, status int, code, detail string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	fmt.Fprintf(w, `{"code":%q,"detail":%q}`, code, detail)
}

func (h *hqFake) serve(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	body := new(strings.Builder)
	var raw map[string]json.RawMessage
	_ = json.NewDecoder(r.Body).Decode(&raw)
	for k, v := range raw {
		fmt.Fprintf(body, "%s=%s;", k, v)
	}
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	h.reqs = append(h.reqs, hqReq{r.Method, r.URL.RequestURI(), tok, body.String()})
	if h.down {
		hj, _ := w.(http.Hijacker)
		c, _, _ := hj.Hijack()
		c.Close()
		return
	}
	str := func(k string) string {
		var s string
		_ = json.Unmarshal(raw[k], &s)
		return s
	}
	js := func(status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	_, isSvc := h.svc[tok]
	switch {
	case r.URL.Path == "/v1/invites/redeem":
		if h.redeemCode != 0 {
			hqErr(w, h.redeemCode, "BOOM", "down")
			return
		}
		if h.redeemOIDC {
			hqErr(w, 409, "MODE_UNSUPPORTED", "server uses OIDC")
			return
		}
		team, ok := h.redeem[str("code")]
		if !ok {
			hqErr(w, 404, "INVITE_NOT_FOUND", "no such invite")
			return
		}
		delete(h.redeem, str("code"))
		h.devTokens["dev-from-invite"] = true
		h.teams = append(h.teams, team)
		js(200, map[string]any{"token": "dev-from-invite", "subject": h.subject, "team": team, "server_url": h.srv.URL,
			"expires_at": time.Now().Add(90 * 24 * time.Hour).UTC().Format(time.RFC3339)})
	case r.URL.Path == "/v1/events":
		if (!isSvc && !h.devTokens[tok]) || h.revokedTok(tok) {
			hqErr(w, 401, "UNAUTHORIZED", "bad token")
			return
		}
		h.ingest = append(h.ingest, tok)
		var events []json.RawMessage
		_ = json.Unmarshal(raw["events"], &events)
		js(200, map[string]any{"accepted": len(events), "duplicates": 0, "gaps": []any{}})
	case r.Method == "DELETE" && strings.HasPrefix(r.URL.Path, "/v1/relay-tokens/"):
		id := strings.TrimPrefix(r.URL.Path, "/v1/relay-tokens/")
		code := 204
		switch {
		case (isSvc && h.denySvcAuth) || (!isSvc && !h.devTokens[tok]) || h.revokedTok(tok):
			hqErr(w, 401, "UNAUTHORIZED", "bad token")
			code = 401
		case isSvc && h.svc[tok] != id: // a service token may revoke only itself
			hqErr(w, 403, "REPO_TOKEN_RESTRICTED", "a service token may revoke only itself")
			code = 403
		case h.revokeCode != 0:
			hqErr(w, h.revokeCode, "BOOM", "refused")
			code = h.revokeCode
		default:
			h.revoked[id] = true
			w.WriteHeader(204)
		}
		h.delStatus[id] = append(h.delStatus[id], code)
	case isSvc || !h.devTokens[tok] || h.revokedTok(tok):
		if !isSvc || h.revokedTok(tok) {
			hqErr(w, 401, "UNAUTHORIZED", "bad token")
			return
		}
		hqErr(w, 403, "REPO_TOKEN_RESTRICTED", "write only")
	case r.URL.Path == "/v1/me":
		me := map[string]any{"subject": h.subject, "mode": h.mode, "scopes": h.scopes, "teams": h.teams, "ui_url": "https://ui.example/r"}
		var jr []map[string]string
		for _, t := range h.joins {
			jr = append(jr, map[string]string{"team": t})
		}
		me["join_requests"] = jr
		if r.URL.Query().Get("repo") != "" {
			rv := map[string]any{"state": h.repoState}
			if h.pendingTo != "" {
				rv["pending_team"] = h.pendingTo
			}
			me["repo"] = rv
		}
		js(200, me)
	case r.URL.Path == "/v1/repo-registrations":
		team := str("team")
		member := false
		for _, t := range h.teams {
			member = member || t == team
		}
		if member {
			h.repoState, h.pendingTo = "visible", ""
			js(201, map[string]any{})
		} else {
			// A repeat returns the existing pending row; the first request names the repo.
			if h.repoState != "pending" {
				h.repoState, h.pendingTo = "pending", team
			}
			js(202, map[string]any{"approve_command": "rig-hq admin repo approve " + team})
		}
	case r.URL.Path == "/v1/join-requests":
		team := str("team")
		dup := false
		for _, j := range h.joins {
			dup = dup || j == team
		}
		if !dup {
			h.joins = append(h.joins, team)
		}
		js(202, map[string]any{"approve_command": "rig-hq admin join approve"})
	case r.URL.Path == "/v1/relay-tokens":
		if h.mintErr != 0 {
			hqErr(w, h.mintErr, "BOOM", "no")
			return
		}
		if h.mintRefused {
			hqErr(w, 403, "REPO_NOT_REGISTERED", "not registered")
			return
		}
		h.minted++
		key := str("repo") + "|" + str("clone_id")
		for id, k := range h.svcKey { // one live token per repo and clone_id
			if k == key {
				h.revoked[id] = true
			}
		}
		if h.mintLog != "" { // stamp into the same log the systemctl fake writes
			if f, err := os.OpenFile(h.mintLog, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
				fmt.Fprintln(f, "MINT")
				f.Close()
			}
		}
		id := fmt.Sprintf("tok-id-%d", h.minted)
		st := fmt.Sprintf("svc-secret-%d", h.minted)
		h.svc[st] = id
		h.svcKey[id] = key
		js(201, map[string]any{"id": id, "token": st, "expires_at": time.Now().Add(366 * 24 * time.Hour).UTC().Format(time.RFC3339)})
	default:
		hqErr(w, 404, "NOT_FOUND", "no route")
	}
}

// revokedTok reports whether tok is a service token whose id was revoked.
func (h *hqFake) revokedTok(tok string) bool {
	id, ok := h.svc[tok]
	return ok && h.revoked[id]
}
