// Package righq carries build-time assets for the righq binary.
package righq

import _ "embed"

// OpenAPI is the served API description.
//
//go:embed docs/openapi.json
var OpenAPI []byte
