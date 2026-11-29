package main

import "testing"

func TestReadOrgScope(t *testing.T) {
	v := setupV1(t)
	mustCLI(t, v.env, "admin", "team", "create", "t1")
	mustCLI(t, v.env, "admin", "team", "create", "t2")
	org := mkToken(t, v.env, "nobody", "rig.read", "rig.read:org")
	names := map[string]bool{}
	for _, it := range items(t, getJSON(t, v.base+"/v1/teams", org, 200)) {
		names[it.(map[string]any)["name"].(string)] = true
	}
	if !names["t1"] || !names["t2"] {
		t.Fatalf("teams: %v", names)
	}
	only := mkToken(t, v.env, "nobody2", "rig.read:org")
	m := getJSON(t, v.base+"/v1/teams", only, 403)
	if m["code"] != "INSUFFICIENT_SCOPE" {
		t.Fatalf("%v", m)
	}
	mkToken(t, v.env, "cost", "rig.cost:read")
}
