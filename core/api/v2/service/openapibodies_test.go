package v2service

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	v2model "github.com/anyproto/anytype-heart/core/api/v2/model"
)

// compileOpenAPIBody compiles a composed body with its components resolvable
// under the document's own component prefix.
func compileOpenAPIBody(t *testing.T, composed *OpenAPIBodies, body json.RawMessage) *jsonschema.Schema {
	t.Helper()
	c := jsonschema.NewCompiler()
	doc := map[string]any{"components": map[string]any{"schemas": map[string]any{}}}
	for name, schema := range composed.Components {
		var v any
		require.NoError(t, json.Unmarshal(schema, &v))
		doc["components"].(map[string]any)["schemas"].(map[string]any)[name] = v
	}
	var root map[string]any
	require.NoError(t, json.Unmarshal(body, &root))
	for k, v := range root {
		doc[k] = v
	}
	require.NoError(t, c.AddResource("openapi.json", doc))
	schema, err := c.Compile("openapi.json")
	require.NoError(t, err)
	return schema
}

func TestOpenAPIBodiesAcceptTheServedExamples(t *testing.T) {
	composed, err := ComposeOpenAPIBodies()
	require.NoError(t, err)

	// each body, with the served examples it must accept
	cases := []struct {
		op       string
		examples []string
	}{
		{v2model.OpPublishChatStatus, []string{v2SchemaKinds["chatStatus"].example, `{}`, `{"text":"Reading","reply_to":"msg1","data":{"tool_call_id":"call_1"}}`, `{"text":""}`, `{"data":[1,true,null]}`, `{"data":9007199254740993}`, `{"data":"running"}`, `{"data":false}`, `{"data":null}`}},
		{v2model.OpCreateProperty, []string{v2SchemaKinds["property"].example}},
		{v2model.OpUpdateProperty, []string{`{"name":"Priority"}`, `{"name":""}`}},
		{v2model.OpCreateQuery, []string{v2SchemaKinds["query"].example,
			// an empty filter string is no filter, so it may sit beside the array or views
			`{"name":"All","type":"task","filter":"","filters":[]}`, `{"name":"All","type":"task","views":[{"name":"All"}],"filter":""}`,
			`{"name":"Open","type":"task","filters":[{"property":"severity","condition":"in","value":["High"]},{"operator":"or","filters":[{"property":"done","condition":"equal","value":false}]}]}`}},
		{v2model.OpCreateCollection, []string{v2SchemaKinds["collection"].example}},
		{v2model.OpCreateType, []string{v2SchemaKinds["type"].example, v2SchemaKinds["type_document"].example, `{"name":"Article","layout_width_percent":175}`}},
		{v2model.OpUpdateType, []string{`{"layout_width_percent":null}`, `{"type_settings":{"layout_width_percent":null}}`, `{"name":"Plants"}`, `{"properties":{"description":"Updated"}}`, `{"properties":{"name":"Plant","description":null}}`, `{"type_settings":{"layout":"todo","property_definitions":[{"name":"Location","format":"select"}]}}`, `{"icon":{"format":"emoji","emoji":"🌱"}}`,
			`{"ops":[` + v2OpSchemas["add_property"].example + `]}`, `{"ops":[` + v2OpSchemas["insert_view"].example + `]}`}},
		{v2model.OpCreateObject, []string{v2SchemaKinds["shortcut"].example, v2SchemaKinds["object"].example}},
		{v2model.OpCreateTemplate, []string{v2SchemaKinds["template"].example}},
		{v2model.OpValidate, []string{v2SchemaKinds["object"].example, v2SchemaKinds["type_document"].example}},
		{v2model.OpPatchObject, []string{`{"ops":[` + v2OpSchemas["set_properties"].example + `,` + v2OpSchemas["insert_blocks"].example + `]}`}},
		{v2model.OpCreateWidget, []string{v2SchemaKinds["widget"].example, `{"target":"obj1","scope":"space","layout":"view","limit":10,"view_id":"v1","after":"_favorite"}`}},
		{v2model.OpSearchSpace, []string{`{}`, `{"query":"roadmap","type":"task","filter":"status = \"Done\"","sorts":[{"property":"due_date","direction":"asc"}],"fields":["status","due_date"]}`,
			`{"filters":[{"property":"status","condition":"in","value":["Done"]}]}`}},
		{v2model.OpSearchGlobal, []string{`{"query":"roadmap","fields":["status"]}`}},
		{v2model.OpStreamSpaceSearch, []string{`{"query":"roadmap"}`}},
		{v2model.OpUpdateWidget, []string{`{"layout":"compact_list"}`, `{"limit":30,"position":"first"}`, `{"view_id":""}`}},
	}
	seen := map[string]bool{}
	for _, tc := range cases {
		seen[tc.op] = true
		t.Run(tc.op, func(t *testing.T) {
			body, ok := composed.Bodies[tc.op]
			require.True(t, ok, "no composed body")
			schema := compileOpenAPIBody(t, composed, body)
			for _, example := range tc.examples {
				var v any
				require.NoError(t, json.Unmarshal([]byte(example), &v))
				assert.NoError(t, schema.Validate(v), example)
			}
		})
	}
	for op := range composed.Bodies {
		assert.True(t, seen[op], "%s is composed but has no example case here", op)
	}

	// and the refusals the widget bodies promise: POST needs its identity
	// members, PATCH refuses them and takes at least one member; an
	// off-list or negative limit is the service's to normalise, not the
	// schema's to refuse
	t.Run("widget refusals", func(t *testing.T) {
		create := compileOpenAPIBody(t, composed, composed.Bodies[v2model.OpCreateWidget])
		update := compileOpenAPIBody(t, composed, composed.Bodies[v2model.OpUpdateWidget])
		for _, example := range []string{`{"scope":"personal"}`, `{"target":"obj1"}`, `{"target":"obj1","scope":"shared"}`,
			`{"target":"obj1","scope":"space","after":""}`, `{"target":"obj1","scope":"space","after":"w1","position":"last"}`} {
			var v any
			require.NoError(t, json.Unmarshal([]byte(example), &v))
			assert.Error(t, create.Validate(v), example)
		}
		for _, example := range []string{`{}`, `{"target":"obj1","limit":10}`, `{"scope":"space","limit":10}`, `{"position":"middle"}`,
			`{"after":""}`, `{"before":""}`, `{"after":"w1","before":"w2"}`, `{"after":"w1","position":"first"}`, `{"before":"w1","position":"last"}`} {
			var v any
			require.NoError(t, json.Unmarshal([]byte(example), &v))
			assert.Error(t, update.Validate(v), example)
		}
		for _, example := range []string{`{"target":"obj1","scope":"space","limit":7}`, `{"target":"obj1","scope":"space","limit":-1}`} {
			var v any
			require.NoError(t, json.Unmarshal([]byte(example), &v))
			assert.NoError(t, create.Validate(v), example)
		}
		var v any
		require.NoError(t, json.Unmarshal([]byte(`{"limit":-1}`), &v))
		assert.NoError(t, update.Validate(v))
	})
}

func TestOpenAPIBodiesRefuseTheWrongShape(t *testing.T) {
	composed, err := ComposeOpenAPIBodies()
	require.NoError(t, err)
	refused := []struct{ op, body string }{
		// the eval's blind writes: `type` where the API wants `format`
		{v2model.OpCreateProperty, `{"name":"Urgency","type":"select"}`},
		// a structured filters array on the query kind
		{v2model.OpCreateQuery, `{"name":"Open","type":"task","filters":[{"key":"done","value":false}]}`},
		// an op outside the type channel
		{v2model.OpUpdateType, `{"ops":[{"op":"set_properties","set":{"name":"x"}}]}`},
		// an op outside the object channel
		{v2model.OpPatchObject, `{"ops":[{"op":"add_property","property":"x"}]}`},
		// a bare op object instead of the envelope
		{v2model.OpPatchObject, `{"op":"set_properties","set":{"name":"x"}}`},
		{v2model.OpUpdateProperty, `{"format":"text"}`},
		{v2model.OpCreateType, `{"name":"Article","layout_width_percent":null}`},
		{v2model.OpCreateType, `{"kind":"object_type","type_settings":{"layout_width_percent":null}}`},
		// the slug is identity: create-only
		{v2model.OpUpdateType, `{"api_key":"changed"}`},
		{v2model.OpUpdateType, `{"type_settings":{"api_key":"changed"}}`},
		// a filter node the served kind refuses
		{v2model.OpCreateQuery, `{"name":"Open","type":"task","filters":[{"key":"done","value":false}]}`},
		// both filter channels, and views beside a top-level channel: ambiguous_input
		{v2model.OpCreateQuery, `{"name":"Open","type":"task","filter":"done = false","filters":[]}`},
		{v2model.OpCreateQuery, `{"name":"Open","type":"task","views":[{"name":"All"}],"sorts":[{"property":"name"}]}`},
		{v2model.OpCreateQuery, `{"name":"Open","type":"task","views":[{"name":"All"}],"filter":"done = false"}`},
		{v2model.OpCreateQuery, `{"name":"Open","type":"task","views":[{"name":"All"}],"filters":[]}`},
		// the partial document writes name and description only, as strings
		{v2model.OpUpdateType, `{"properties":{"status":"Done"}}`},
		{v2model.OpUpdateType, `{"properties":{"name":123}}`},
	}
	for _, tc := range refused {
		t.Run(tc.op+" "+tc.body, func(t *testing.T) {
			schema := compileOpenAPIBody(t, composed, composed.Bodies[tc.op])
			var v any
			require.NoError(t, json.Unmarshal([]byte(tc.body), &v))
			assert.Error(t, schema.Validate(v))
		})
	}
}

func TestOpenAPIBodiesHoistDefsIntoComponents(t *testing.T) {
	composed, err := ComposeOpenAPIBodies()
	require.NoError(t, err)
	_, ok := composed.Components["AnyValue"]
	assert.True(t, ok, "the query kind's anyValue def is a component")
	filterNode, ok := composed.Components["FilterNode"]
	assert.True(t, ok, "the filters kind's filterNode def is a component")
	assert.Contains(t, string(filterNode), `"#/components/schemas/FilterNode"`, "the recursive reference is re-aimed inside the def too")
	for op, body := range composed.Bodies {
		assert.NotContains(t, string(body), `#/$defs/`, "%s still references a root def a flattening reader would drop", op)
		assert.NotContains(t, string(body), `"$defs"`, op)
	}
	assert.Contains(t, string(composed.Bodies[v2model.OpCreateQuery]), `"#/components/schemas/AnyValue"`)
}

// TestOpenAPIBodiesNameOperationsByRoute: the document is read over HTTP, so
// a body names the operation it points at by route; /mcp/full re-spells the
// route as the tool (wrapper/full routes.go).
func TestOpenAPIBodiesNameOperationsByRoute(t *testing.T) {
	composed, err := ComposeOpenAPIBodies()
	require.NoError(t, err)
	for op, body := range composed.Bodies {
		text := string(body)
		assert.NotContains(t, text, "—", "%s carries an em dash the document prose rules refuse", op)
		for _, id := range []string{v2model.OpGetSchema, v2model.OpGetOpSchema} {
			assert.NotContains(t, text, id+" with", "%s names an operation by its operationId", op)
		}
	}
	pointer := string(composed.Bodies[v2model.OpCreateTemplate])
	assert.True(t, strings.Contains(pointer, "come from "+v2model.RefGetSchema("template").String()), pointer)
	assert.Contains(t, string(composed.Bodies[v2model.OpValidate]), "come from "+v2model.RefGetSchema("document").String(), "validate checks any kind, so it points at the unnarrowed schema")
	envelope := string(composed.Bodies[v2model.OpPatchObject])
	assert.True(t, strings.Contains(envelope, "come from "+v2model.RefGetOpSchema("").String()+" with its op name"), envelope)
	assert.Contains(t, envelope, "none is applied", "the object channel is atomic")
	// the union's document branch is open by design, so the flat branch's
	// requirement is asserted on its text
	assert.Contains(t, string(composed.Bodies[v2model.OpCreateType]), `"required":["name"]`)
	typeEnvelope := string(composed.Bodies[v2model.OpUpdateType])
	assert.Contains(t, typeEnvelope, "leaves the written property lists in place", "the type channel is not, and says so")
	assert.NotContains(t, typeEnvelope, "none is applied")
	assert.Contains(t, envelope, fmt.Sprintf(`"maxItems":%d`, v2MaxOpsPerPatch))
}

// TestKindSkeletonTypesTheContainers: a document body served as a lookup
// still says which members are objects and arrays, so a caller does not
// send blocks or properties as strings holding JSON.
func TestKindSkeletonTypesTheContainers(t *testing.T) {
	for _, kind := range []string{"object", "template", "type_document", apiV2ValidateKind} {
		t.Run(kind, func(t *testing.T) {
			skeleton, _, err := kindSkeleton(kind)
			require.NoError(t, err)
			assert.NotContains(t, skeleton, "formatVersion", "the version is assumed, never asked for")
			assert.Equal(t, map[string]any{"type": "object"}, skeleton["properties"])
			if kind != "type_document" {
				assert.Equal(t, map[string]any{"type": "array", "items": map[string]any{"type": "object"}}, skeleton["blocks"])
			}
			assert.NotContains(t, skeleton, "store", "an output-only member is left out")
		})
	}
	skeleton, required, err := kindSkeleton("template")
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"const": "template"}, skeleton["kind"])
	assert.Contains(t, required, "template_for", "a required member is listed, not left to the lookup")
	assert.Equal(t, "string", skeleton["template_for"].(map[string]any)["type"])
	skeleton, _, err = kindSkeleton(apiV2ValidateKind)
	require.NoError(t, err)
	assert.NotContains(t, skeleton, "kind", "a long enum is the lookup's to list")
}

// TestSearchBodyIsTheSearchRequest: the published search body names
// exactly the members the handler decodes, so the document cannot advertise
// a member the strict decoder refuses or hide one it takes.
func TestSearchBodyIsTheSearchRequest(t *testing.T) {
	var want []string
	typ := reflect.TypeOf(v2model.SearchRequest{})
	for i := 0; i < typ.NumField(); i++ {
		name, _, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ",")
		want = append(want, name)
	}
	sort.Strings(want)

	raw, err := (&openAPIBodyComposer{components: map[string]json.RawMessage{}}).searchBody()
	require.NoError(t, err)
	var body struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	require.NoError(t, json.Unmarshal(raw, &body))
	var got []string
	for name := range body.Properties {
		got = append(got, name)
	}
	sort.Strings(got)
	assert.Equal(t, want, got)
}

// TestUpdateTypeTakesTheIconItsReadServes pins the read-back loop on a
// type's icon: the format serves a named icon with the legacy emoji it
// superseded beside it, and a caller that sends that icon back to
// update_type must pass the schema it validates against as well as the
// endpoint. The flat type body keeps its wider icon for this reason; the
// create shortcut's authoring icon is closed per variant.
func TestUpdateTypeTakesTheIconItsReadServes(t *testing.T) {
	// given — a type whose icon is named and still carries its old emoji
	fx := newV2Fixture(t)
	fx.addTaskType(t)
	read := editRead(t, `{"formatVersion":"2.0","kind":"object_type","id":"type-chore","internal_key":"chore",`+
		`"properties":{"name":"Chore"},"icon":{"format":"icon","name":"book","emoji":"📚","color":"red"}}`)
	fx.readerMock.EXPECT().ReadObject(mock.Anything, testSpaceId, "type-chore").Return(read, nil).Maybe()

	// when — the icon as get_type serves it
	body, _, err := fx.GetType(context.Background(), testSpaceId, "chore", ObjectQuery{})
	require.NoError(t, err)
	var served struct {
		Icon json.RawMessage `json:"icon"`
	}
	require.NoError(t, json.Unmarshal(body, &served))
	require.Contains(t, string(served.Icon), `"emoji"`, "the read serves the legacy emoji beside the named icon")
	require.Contains(t, string(served.Icon), `"name"`)
	patch := json.RawMessage(`{"icon":` + string(served.Icon) + `}`)

	// then: the served type schema, the composed update_type body and the
	// endpoint all take it back
	entry, err := schemaKind("type")
	require.NoError(t, err)
	assert.NoError(t, validateAgainstSchema(t, entry.Schema, patch), "get_schema with kind type")
	composed, err := ComposeOpenAPIBodies()
	require.NoError(t, err)
	var instance any
	require.NoError(t, json.Unmarshal(patch, &instance))
	assert.NoError(t, compileOpenAPIBody(t, composed, composed.Bodies[v2model.OpUpdateType]).Validate(instance), "the update_type body")
	_, err = fx.UpdateType(context.Background(), testSpaceId, "chore", "", patch, true, false)
	assert.NoError(t, err, "the endpoint")
}

// TestUpdateTypeIconSchemaMatchesDryRun pins that the type body's icon
// schema advertises what update_type takes: each variant closed over its own
// member, the legacy emoji only beside a named icon (the read-back shape),
// and the format's bounds.
func TestUpdateTypeIconSchemaMatchesDryRun(t *testing.T) {
	entry, err := schemaKind("type")
	require.NoError(t, err)
	composed, err := ComposeOpenAPIBodies()
	require.NoError(t, err)
	updateBody := compileOpenAPIBody(t, composed, composed.Bodies[v2model.OpUpdateType])

	for _, tc := range []struct {
		name  string
		icon  string
		valid bool
	}{
		{"an emoji", `{"format":"emoji","emoji":"🌱"}`, true},
		{"a named icon in a colour", `{"format":"icon","name":"book","color":"red"}`, true},
		{"a named icon with its legacy emoji, as a read serves it", `{"format":"icon","name":"book","emoji":"📚"}`, true},
		{"a file icon", `{"format":"file","file":"bafyreiimage"}`, true},
		{"an emoji beside a file", `{"format":"emoji","emoji":"🌱","file":"bafyreiimage"}`, false},
		{"an emoji beside a name", `{"format":"emoji","emoji":"📚","name":"book"}`, false},
		{"a file icon with an emoji", `{"format":"file","file":"bafyreiimage","emoji":"🌱"}`, false},
		{"a named icon over 64 characters", `{"format":"icon","name":"` + strings.Repeat("a", 65) + `"}`, false},
		{"a named icon with a slash", `{"format":"icon","name":"a/b"}`, false},
		{"a file id over 255 characters", `{"format":"file","file":"` + strings.Repeat("b", 256) + `"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			fx := newV2Fixture(t)
			fx.addTaskType(t)
			patch := json.RawMessage(`{"icon":` + tc.icon + `}`)
			var instance any
			require.NoError(t, json.Unmarshal(patch, &instance))

			// when
			servedErr := validateAgainstSchema(t, entry.Schema, patch)
			bodyErr := updateBody.Validate(instance)
			_, updateErr := fx.UpdateType(context.Background(), testSpaceId, "chore", "", patch, true, false)

			// then
			if tc.valid {
				assert.NoError(t, servedErr, "get_schema with kind type refuses what update_type takes")
				assert.NoError(t, bodyErr, "the update_type body refuses what update_type takes")
				assert.NoError(t, updateErr)
				return
			}
			assert.Error(t, servedErr, "get_schema with kind type takes what update_type refuses")
			assert.Error(t, bodyErr, "the update_type body takes what update_type refuses")
			apiErr := v2Err(t, updateErr)
			require.NotEmpty(t, apiErr.Issues)
			assert.True(t, strings.HasPrefix(apiErr.Issues[0].Path, "/icon"), "%+v", apiErr.Issues)
		})
	}
}
