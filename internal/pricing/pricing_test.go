package pricing_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AindriuB/rig-hq/internal/pricing"
)

const example = `{"currency": "EUR",
 "models": {"claude-opus-4": {"tokens.input": {"amount_minor": 1500, "per": 1000000}}}}`

func load(t *testing.T, body string) (pricing.File, error) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "pricing.json")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return pricing.Load(p)
}

func TestLoadAccepts(t *testing.T) {
	f, err := load(t, example)
	if err != nil {
		t.Fatal(err)
	}
	p := f.Models["claude-opus-4"]["tokens.input"]
	if f.Currency != "EUR" || p.AmountMinor != 1500 || p.Per != 1000000 {
		t.Fatalf("%+v", f)
	}
}

func TestLoadRefuses(t *testing.T) {
	for _, c := range []struct{ name, body, member string }{
		{"currency", `{"currency":"eur","models":{}}`, "currency"},
		{"negative", `{"currency":"EUR","models":{"m":{"tokens.input":{"amount_minor":-1,"per":1}}}}`, "models.m.tokens.input.amount_minor"},
		{"per zero", `{"currency":"EUR","models":{"m":{"tokens.input":{"amount_minor":1,"per":0}}}}`, "models.m.tokens.input.per"},
		{"no metrics", `{"currency":"EUR","models":{"m":{}}}`, "models.m"},
		{"unknown", `{"currency":"EUR","models":{},"x":1}`, `"x"`},
		{"trailing", example + `{}`, "trailing"},
		{"missing", ``, "pricing"},
	} {
		_, err := load(t, c.body)
		if err == nil || !strings.Contains(err.Error(), c.member) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}
