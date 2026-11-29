// Package pricing defines the shape of the pricing file. Nothing reads it yet.
package pricing

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
)

// Price is amount_minor currency minor units per `per` units of a metric.
type Price struct {
	AmountMinor int64 `json:"amount_minor"`
	Per         int64 `json:"per"`
}

// File is a parsed pricing file. Models maps a model name to its metrics
// (for example "tokens.input") and their prices.
type File struct {
	Currency string                      `json:"currency"`
	Models   map[string]map[string]Price `json:"models"`
}

var currencyRE = regexp.MustCompile(`^[A-Z]{3}$`)

// Load reads and validates the pricing file at path. Unknown members and
// trailing data are refused; errors name the member path.
func Load(path string) (File, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return File{}, fmt.Errorf("pricing: %w", err)
	}
	return Parse(b)
}

// Parse validates pricing file contents.
func Parse(b []byte) (File, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var f File
	if err := dec.Decode(&f); err != nil {
		return File{}, fmt.Errorf("pricing: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return File{}, errors.New("pricing: trailing data after the document")
	}
	if !currencyRE.MatchString(f.Currency) {
		return File{}, errors.New("pricing: currency: want three upper-case letters")
	}
	for m, metrics := range f.Models {
		if len(metrics) == 0 {
			return File{}, fmt.Errorf("pricing: models.%s: no metrics", m)
		}
		for k, p := range metrics {
			if p.AmountMinor < 0 {
				return File{}, fmt.Errorf("pricing: models.%s.%s.amount_minor: must not be negative", m, k)
			}
			if p.Per <= 0 {
				return File{}, fmt.Errorf("pricing: models.%s.%s.per: must be positive", m, k)
			}
		}
	}
	return f, nil
}
