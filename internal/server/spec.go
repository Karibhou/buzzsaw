package server

import (
	"encoding/json"
	"strings"

	"github.com/hivecommons/buzzsaw/docs"
)

// Spec builds the OpenAPI document: the hand-written base plus the
// recommendation JSON Schema, with $defs hoisted into components.schemas.
func Spec() ([]byte, error) {
	var base, rec map[string]any
	if err := json.Unmarshal(docs.OpenAPIBase, &base); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(docs.RecommendationSchema, &rec); err != nil {
		return nil, err
	}
	schemas := base["components"].(map[string]any)["schemas"].(map[string]any)
	if defs, ok := rec["$defs"].(map[string]any); ok {
		for k, v := range defs {
			schemas[k] = v
		}
	}
	for _, k := range []string{"$schema", "$id", "$defs"} {
		delete(rec, k)
	}
	schemas["Recommendation"] = rec
	b, err := json.MarshalIndent(base, "", "  ")
	if err != nil {
		return nil, err
	}
	return []byte(strings.ReplaceAll(string(b), "#/$defs/", "#/components/schemas/") + "\n"), nil
}
