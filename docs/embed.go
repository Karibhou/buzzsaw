// Package docs embeds the published machine-readable contracts.
package docs

import _ "embed"

// RecommendationSchema is docs/recommendation-schema.json.
//
//go:embed recommendation-schema.json
var RecommendationSchema []byte

// OpenAPIBase is the hand-written part of the OpenAPI document; the server
// merges the recommendation schema into it.
//
//go:embed openapi.base.json
var OpenAPIBase []byte
