package v2service

// guides.go serves the on-demand guides: markdown read through the schema
// lookup (GET /v2/schemas/{kind}, the get_schema tool) under a kind of their
// own. Like a skill loaded on demand, a guide costs nothing until it is
// read — it is not in the tool list or the server instructions, only named
// by the schema index (list_schemas) — so pattern knowledge too long for the
// always-loaded text lives here.

import (
	_ "embed"
	"sort"

	v2model "github.com/anyproto/anytype-heart/core/api/v2/model"
)

//go:embed guides/build.md
var buildGuide string

// v2Guide is one guide: the one line the index shows, and its text.
type v2Guide struct {
	description string
	text        string
}

// v2Guides is every guide, by the kind get_schema serves it under. A guide
// kind must not also be a schema kind (TestGuidesServedThroughTheSchemaLookup).
var v2Guides = map[string]v2Guide{
	"guide": {
		description: "how to build types, fields, views and a home page for someone: read it before designing a structure",
		text:        buildGuide,
	},
}

// guideKinds is the guide kinds, sorted.
func guideKinds() []string {
	kinds := make([]string, 0, len(v2Guides))
	for kind := range v2Guides {
		kinds = append(kinds, kind)
	}
	sort.Strings(kinds)
	return kinds
}

// guideEntry is the schema lookup's answer for a guide kind: the markdown in
// `guide`, with no endpoint, schema or example.
func guideEntry(kind string) (v2model.SchemaEntry, bool) {
	guide, ok := v2Guides[kind]
	if !ok {
		return v2model.SchemaEntry{}, false
	}
	return v2model.SchemaEntry{Kind: kind, Guide: guide.text}, true
}
