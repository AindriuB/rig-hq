package workflowcheck

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestMixedRoutes(t *testing.T) {
	at := time.Now()
	obs, err := Parse([]byte(`{"items":[{"task":"T","state":"review","action":"review","who":"agent","transitions":[
 {"to":"changes","ok":true},
 {"to":"reviewed","ok":false,"gates":[{"gate":"evals","ok":false,"message":"code-review: no record at any commit; head is private"},{"gate":"claim","ok":false,"message":"private"},{"gate":"command","ok":null}]}]},
 {"task":"U","state":"unknown","who":"human","action":"unknown-state"}]}`), at)
	if err != nil || len(obs) != 1 {
		t.Fatal(obs, err)
	}
	o := obs[0]
	raw, _ := json.Marshal(o)
	if strings.Contains(string(raw), "private") || !o.Partial || o.Valid(at.Add(TTL)) || len(o.Failures) != 1 || o.Failures[0] != (Failure{"reviewed", "evals", "code-review"}) || !strings.Contains(o.Guidance().Blockers[0].Next, "code-review") {
		t.Fatal(string(raw))
	}
}

func TestMissingActionAndSHA(t *testing.T) {
	obs, err := Parse([]byte(`{"items":[{"task":"T","state":"review","who":"human","transitions":[{"to":"done","ok":false,"gates":[{"gate":"shaIsHead","ok":false,"message":"no sha given"}]}]}]}`), time.Now())
	if err != nil || len(obs) != 1 || !obs[0].Partial || obs[0].Who != "human" || len(obs[0].Failures) != 1 || obs[0].Failures[0].Gate != "unverifiedRevision" {
		t.Fatal(obs, err)
	}
}
