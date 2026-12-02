package v2service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	apicore "github.com/anyproto/anytype-heart/core/api/core"
	v2model "github.com/anyproto/anytype-heart/core/api/v2/model"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/anyblockjson"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/util/pbtypes"
)

// addSelectProperty registers a select property "severity" with one existing
// option "High" in the test space.
func (fx *v2Fixture) addSelectProperty(t *testing.T) {
	fx.objectStore.AddObjects(t, testSpaceId, []objectstore.TestObject{
		{
			bundle.RelationKeyId:             domain.String("rel-severity"),
			bundle.RelationKeyRelationKey:    domain.String("severity"),
			bundle.RelationKeyName:           domain.String("Severity"),
			bundle.RelationKeyRelationFormat: domain.Int64(int64(model.RelationFormat_status)),
			bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_relation)),
		},
		{
			bundle.RelationKeyId:             domain.String("opt-high"),
			bundle.RelationKeyRelationKey:    domain.String("severity"),
			bundle.RelationKeyName:           domain.String("High"),
			bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_relationOption)),
		},
	})
}

// addTagProperty registers a multiSelect property "tags" with two existing
// options "Urgent" and "Later" in the test space.
func (fx *v2Fixture) addTagProperty(t *testing.T) {
	fx.objectStore.AddObjects(t, testSpaceId, []objectstore.TestObject{
		{
			bundle.RelationKeyId:             domain.String("rel-tags"),
			bundle.RelationKeyRelationKey:    domain.String("tags"),
			bundle.RelationKeyName:           domain.String("Tags"),
			bundle.RelationKeyRelationFormat: domain.Int64(int64(model.RelationFormat_tag)),
			bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_relation)),
		},
		{
			bundle.RelationKeyId:             domain.String("opt-urgent"),
			bundle.RelationKeyRelationKey:    domain.String("tags"),
			bundle.RelationKeyName:           domain.String("Urgent"),
			bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_relationOption)),
		},
		{
			bundle.RelationKeyId:             domain.String("opt-later"),
			bundle.RelationKeyRelationKey:    domain.String("tags"),
			bundle.RelationKeyName:           domain.String("Later"),
			bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_relationOption)),
		},
	})
}

// expectCreate captures the snapshot handed to the creator and returns id.
func (fx *v2Fixture) expectCreate(id string) **model.SmartBlockSnapshotBase {
	var captured *model.SmartBlockSnapshotBase
	fx.creatorMock.EXPECT().CreateObjectFromSnapshot(mock.Anything, testSpaceId, mock.Anything, mock.Anything).
		RunAndReturn(func(ctx context.Context, spaceId string, snapshot *model.SmartBlockSnapshotBase, templateId string) (apicore.CreateOutcome, error) {
			captured = snapshot
			return apicore.CreateOutcome{Id: id}, nil
		})
	return &captured
}

// expectCreateWithTemplate captures the template id handed to the creator
// beside the snapshot: what a create actually starts the object from, as
// opposed to what the result says it did.
func (fx *v2Fixture) expectCreateWithTemplate(id string, templateBlocks ...int) *string {
	var captured string
	blocks := 0
	if len(templateBlocks) > 0 {
		blocks = templateBlocks[0]
	}
	fx.creatorMock.EXPECT().CreateObjectFromSnapshot(mock.Anything, testSpaceId, mock.Anything, mock.Anything).
		RunAndReturn(func(ctx context.Context, spaceId string, snapshot *model.SmartBlockSnapshotBase, templateId string) (apicore.CreateOutcome, error) {
			captured = templateId
			return apicore.CreateOutcome{Id: id, TemplateBlocks: blocks}, nil
		})
	return &captured
}

// expectCreateCapture captures both the template id a create started from
// and the snapshot it carried: which template applied, and that the
// caller's own body arrived beside it.
func (fx *v2Fixture) expectCreateCapture(id string, templateBlocks int) (*string, **model.SmartBlockSnapshotBase) {
	var (
		templateId string
		captured   *model.SmartBlockSnapshotBase
	)
	fx.creatorMock.EXPECT().CreateObjectFromSnapshot(mock.Anything, testSpaceId, mock.Anything, mock.Anything).
		RunAndReturn(func(ctx context.Context, spaceId string, snapshot *model.SmartBlockSnapshotBase, template string) (apicore.CreateOutcome, error) {
			templateId = template
			captured = snapshot
			return apicore.CreateOutcome{Id: id, TemplateBlocks: templateBlocks}, nil
		})
	return &templateId, &captured
}

func (fx *v2Fixture) expectEtagRead(objectId string) {
	fx.readerMock.EXPECT().ReadObject(mock.Anything, testSpaceId, objectId).
		Return(apicore.ObjectRead{Heads: []string{"headX"}}, nil)
}

func v2Err(t *testing.T, err error) *v2model.Error {
	t.Helper()
	var apiErr *v2model.Error
	require.ErrorAs(t, err, &apiErr)
	return apiErr
}

func TestV2CreateObjectShortcut(t *testing.T) {
	t.Run("shortcut creates a typed object with name", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		captured := fx.expectCreate("newObj")
		fx.expectEtagRead("newObj")

		// when
		result, err := fx.CreateObject(context.Background(), testSpaceId,
			[]byte(`{"type":"task","name":"Buy milk"}`), false, true)

		// then
		require.NoError(t, err)
		assert.Equal(t, "newObj", result.Id)
		assert.Equal(t, "task", result.Type)
		assert.Equal(t, ComputeEtag([]string{"headX"}), result.Etag)
		require.NotNil(t, *captured)
		snapshot := *captured
		assert.Equal(t, []string{"ot-task"}, snapshot.ObjectTypes)
		assert.Equal(t, "Buy milk", pbtypes.GetString(snapshot.Details, "name"))
	})

	t.Run("custom type result uses the served API key", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.objectStore.AddObjects(t, testSpaceId, []objectstore.TestObject{{
			bundle.RelationKeyId:             domain.String("type-candidate"),
			bundle.RelationKeyUniqueKey:      domain.String("ot-6a941a2861fab2a6d6059813"),
			bundle.RelationKeyApiObjectKey:   domain.String("candidate_create_result_type_key"),
			bundle.RelationKeyName:           domain.String("Candidate"),
			bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_objectType)),
		}})
		fx.expectCreate("newObj")
		fx.expectEtagRead("newObj")

		result, err := fx.CreateObject(context.Background(), testSpaceId,
			[]byte(`{"type":"candidate_create_result_type_key","name":"Candidate"}`), false, true)

		require.NoError(t, err)
		assert.Equal(t, "candidate_create_result_type_key", result.Type)
	})

	t.Run("markdown is parsed into the create snapshot (one change set)", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		captured := fx.expectCreate("newObj")
		fx.expectEtagRead("newObj")

		// when — no BlockCreate/BlockPaste expectations: the paste path is gone
		result, err := fx.CreateObject(context.Background(), testSpaceId,
			[]byte(`{"type":"page","name":"Doc","markdown":"# Hello\n\n- [ ] first task"}`), false, true)

		// then
		require.NoError(t, err)
		assert.Equal(t, "newObj", result.Id)
		snapshot := *captured
		require.NotNil(t, snapshot)
		var heading, checkbox *model.Block
		for _, b := range snapshot.Blocks {
			if text := b.GetText(); text != nil {
				switch {
				case text.Style == model.BlockContentText_Header1 && text.Text == "Hello":
					heading = b
				case text.Style == model.BlockContentText_Checkbox && text.Text == "first task":
					checkbox = b
				}
			}
		}
		require.NotNil(t, heading, "markdown heading must be part of the create snapshot")
		require.NotNil(t, checkbox, "markdown checkbox must be part of the create snapshot")
	})

	t.Run("dry run validates the markdown body too", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)

		// when
		result, err := fx.CreateObject(context.Background(), testSpaceId,
			[]byte(`{"type":"page","name":"Doc","markdown":"- [x] done item"}`), true, true)

		// then
		require.NoError(t, err)
		assert.True(t, result.DryRun)
		assert.Empty(t, result.Id)
		assert.Empty(t, result.Warnings, "the two-change-set dry-run caveat warning is gone")
	})

	t.Run("whitespace-only markdown is rejected, not a silent empty create", func(t *testing.T) {
		// given: no create expectation — nothing may reach the creator
		fx := newV2Fixture(t)

		// when
		_, err := fx.CreateObject(context.Background(), testSpaceId,
			[]byte(`{"type":"page","name":"Doc","markdown":"   \n\t\n"}`), false, true)

		// then: the same contract as the insert_blocks markdown channel (C6)
		apiErr := v2Err(t, err)
		assert.Equal(t, v2model.CodeValidationFailed, apiErr.Code)
		assert.Equal(t, "markdown produced no blocks", apiErr.Message)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "/markdown", apiErr.Issues[0].Path)
		assert.Contains(t, apiErr.Issues[0].Message, "give at least one non-blank line")
	})

	t.Run("markdown over the create block cap is rejected with the limit", func(t *testing.T) {
		// given: 3 bytes per block would reach ~350k blocks in 1 MiB without
		// the parsed-run cap; no create expectation — nothing may be built
		fx := newV2Fixture(t)
		body, err := json.Marshal(map[string]any{
			"type": "page", "name": "Doc",
			"markdown": strings.Repeat("- x\n", v2MaxCreateMarkdownBlocks+1),
		})
		require.NoError(t, err)

		// when
		_, err = fx.CreateObject(context.Background(), testSpaceId, body, false, true)

		// then
		apiErr := v2Err(t, err)
		assert.Equal(t, "markdown produced too many blocks", apiErr.Message)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "/markdown", apiErr.Issues[0].Path)
		assert.Contains(t, apiErr.Issues[0].Message, "2048")
		assert.Contains(t, apiErr.Issues[0].Message, "insert_blocks")
	})

	t.Run("markdown-derived issue paths readdress /blocks to /markdown", func(t *testing.T) {
		// the caller sent markdown, never a blocks array — a /blocks path into
		// the synthesized document is unactionable (C6)
		err := rebaseMarkdownCreateError(v2model.ValidationFailed("the document failed AnyBlock validation",
			v2model.Issue{Path: "/blocks/1", Message: "nested under a divider block"},
			v2model.Issue{Path: "/blocks/3/text", Message: "too long"},
			v2model.Issue{Path: "/type", Message: "untouched"}), 0)
		apiErr := v2Err(t, err)
		assert.Equal(t, "/markdown[1]", apiErr.Issues[0].Path)
		assert.Equal(t, "/markdown[3]/text", apiErr.Issues[1].Path)
		assert.Equal(t, "/type", apiErr.Issues[2].Path)
	})

	t.Run("a lifted title shifts the readdressed positions back", func(t *testing.T) {
		// the caller counts from their own first parsed block; the document
		// was synthesized from the ones kept after the title was lifted
		err := rebaseMarkdownCreateError(v2model.ValidationFailed("the document failed AnyBlock validation",
			v2model.Issue{Path: "/blocks/0", Message: "nested under a divider block"},
			v2model.Issue{Path: "/blocks/2/text", Message: "too long"}), 1)
		apiErr := v2Err(t, err)
		assert.Equal(t, "/markdown[1]", apiErr.Issues[0].Path)
		assert.Equal(t, "/markdown[3]/text", apiErr.Issues[1].Path)
	})

	t.Run("unknown shortcut key steers to the full document", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)

		// when
		_, err := fx.CreateObject(context.Background(), testSpaceId,
			[]byte(`{"type":"task","title":"oops"}`), false, true)

		// then
		apiErr := v2Err(t, err)
		assert.Equal(t, v2model.CodeValidationFailed, apiErr.Code)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "/title", apiErr.Issues[0].Path)
		assert.Contains(t, apiErr.Issues[0].Hint, "send the full document form")
	})

	t.Run("missing type is rejected", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)

		// when
		_, err := fx.CreateObject(context.Background(), testSpaceId, []byte(`{"name":"x"}`), false, true)

		// then
		apiErr := v2Err(t, err)
		assert.Equal(t, v2model.CodeValidationFailed, apiErr.Code)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "/type", apiErr.Issues[0].Path)
	})
}

// TestV2CreateObjectShortcutIcon pins the icon on the shortcut: the
// document's own member, same slot and shape. Beside a name and a markdown
// body it used to pick the document form, which then refused the name and
// the body rather than the icon (38 of 57 runs of one host).
func TestV2CreateObjectShortcutIcon(t *testing.T) {
	t.Run("an icon beside name and markdown stays a shortcut create", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		captured := fx.expectCreate("newObj")
		fx.expectEtagRead("newObj")

		// when
		result, err := fx.CreateObject(context.Background(), testSpaceId,
			[]byte(`{"type":"page","name":"Home","icon":{"format":"emoji","emoji":"🎯"},"markdown":"## Start\n- one"}`), false, false)

		// then
		require.NoError(t, err)
		assert.Equal(t, "newObj", result.Id)
		snapshot := *captured
		require.NotNil(t, snapshot)
		assert.Equal(t, "Home", pbtypes.GetString(snapshot.Details, bundle.RelationKeyName.String()))
		assert.Equal(t, "🎯", pbtypes.GetString(snapshot.Details, bundle.RelationKeyIconEmoji.String()))
		var heading bool
		for _, b := range snapshot.Blocks {
			if text := b.GetText(); text != nil && text.Style == model.BlockContentText_Header2 && text.Text == "Start" {
				heading = true
			}
		}
		assert.True(t, heading, "the markdown body is kept")
	})

	t.Run("a malformed icon is refused at /icon, where the caller sent it", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)

		// when — no create expectation: a refusal creates nothing
		_, err := fx.CreateObject(context.Background(), testSpaceId,
			[]byte(`{"type":"page","name":"Home","icon":{"format":"emoji"},"markdown":"## Start"}`), false, false)

		// then
		apiErr := v2Err(t, err)
		require.NotEmpty(t, apiErr.Issues)
		for _, issue := range apiErr.Issues {
			assert.True(t, strings.HasPrefix(issue.Path, "/icon"), "%+v", issue)
		}
	})

	t.Run("a typed body of properties and an icon stays the document form", func(t *testing.T) {
		// given — with no name or markdown beside it the icon is the
		// document's member, and the body keeps the document's checks
		t.Run("a duplicate property member is refused, not silently last-wins", func(t *testing.T) {
			fx := newV2Fixture(t)

			// when — no create expectation: nothing may be created
			_, err := fx.CreateObject(context.Background(), testSpaceId,
				[]byte(`{"type":"page","icon":{"format":"emoji","emoji":"🎯"},"properties":{"name":"First","name":"Second"}}`), false, false)

			// then
			apiErr := v2Err(t, err)
			assert.Equal(t, v2model.CodeValidationFailed, apiErr.Code)
			require.Len(t, apiErr.Issues, 1, "%+v", apiErr.Issues)
			assert.Equal(t, "/properties/name", apiErr.Issues[0].Path)
			assert.Contains(t, apiErr.Issues[0].Message, "duplicate")
		})

		t.Run("a null properties member is refused, not dropped", func(t *testing.T) {
			fx := newV2Fixture(t)

			_, err := fx.CreateObject(context.Background(), testSpaceId,
				[]byte(`{"type":"page","icon":{"format":"emoji","emoji":"🎯"},"properties":null}`), false, false)

			apiErr := v2Err(t, err)
			assert.Equal(t, v2model.CodeValidationFailed, apiErr.Code)
			require.NotEmpty(t, apiErr.Issues)
			assert.Equal(t, "/properties", apiErr.Issues[0].Path, "%+v", apiErr.Issues)
		})

		t.Run("a pasted read's etag and warnings are stripped, as on any document", func(t *testing.T) {
			fx := newV2Fixture(t)
			captured := fx.expectCreate("newObj")
			fx.expectEtagRead("newObj")

			_, err := fx.CreateObject(context.Background(), testSpaceId,
				[]byte(`{"type":"page","icon":{"format":"emoji","emoji":"🎯"},"properties":{"name":"Home"},"etag":"abcd1234","warnings":[{"message":"from the read"}]}`), false, false)

			require.NoError(t, err)
			require.NotNil(t, *captured)
			assert.Equal(t, "Home", pbtypes.GetString((*captured).Details, bundle.RelationKeyName.String()))
			assert.Equal(t, "🎯", pbtypes.GetString((*captured).Details, bundle.RelationKeyIconEmoji.String()))
		})
	})

	t.Run("the document form with an icon and blocks still creates both", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		captured := fx.expectCreate("newObj")
		fx.expectEtagRead("newObj")

		// when
		_, err := fx.CreateObject(context.Background(), testSpaceId,
			[]byte(`{"type":"page","properties":{"name":"Home"},"icon":{"format":"emoji","emoji":"🎯"},"blocks":[{"type":"paragraph","text":"x"}]}`), false, false)

		// then
		require.NoError(t, err)
		assert.Equal(t, "🎯", pbtypes.GetString((*captured).Details, bundle.RelationKeyIconEmoji.String()))
		assert.Equal(t, []string{"x"}, snapshotTexts(*captured))
	})

	t.Run("an icon with no type is the typeless document it always was", func(t *testing.T) {
		// given — the document defaults an absent type to page, the
		// shortcut requires one
		fx := newV2Fixture(t)
		captured := fx.expectCreate("newObj")
		fx.expectEtagRead("newObj")

		// when
		_, err := fx.CreateObject(context.Background(), testSpaceId,
			[]byte(`{"properties":{"name":"Home"},"icon":{"format":"emoji","emoji":"🎯"}}`), false, false)

		// then
		require.NoError(t, err)
		snapshot := *captured
		require.NotNil(t, snapshot)
		assert.Equal(t, []string{"ot-page"}, snapshot.ObjectTypes)
		assert.Equal(t, "🎯", pbtypes.GetString(snapshot.Details, bundle.RelationKeyIconEmoji.String()))
	})

	t.Run("the shortcut kind declares the icon, and it agrees with the create", func(t *testing.T) {
		// given — what get_schema with kind shortcut advertises must be what
		// the create takes: each variant closed over its own member, with the
		// format's bounds
		entry, err := schemaKind("shortcut")
		require.NoError(t, err)
		var schema struct {
			Properties map[string]json.RawMessage `json:"properties"`
		}
		require.NoError(t, json.Unmarshal(entry.Schema, &schema))
		require.Contains(t, schema.Properties, "icon", "get_schema with kind shortcut must advertise what the shortcut takes")

		longName := strings.Repeat("a", 65)
		for _, tc := range []struct {
			name  string
			icon  string
			valid bool
		}{
			{"an emoji", `{"format":"emoji","emoji":"🎯"}`, true},
			{"an emoji with a colour", `{"format":"emoji","emoji":"🎯","color":"red"}`, true},
			{"a named icon", `{"format":"icon","name":"rocket"}`, true},
			{"an emoji without its emoji", `{"format":"emoji"}`, false},
			{"an emoji beside a name", `{"format":"emoji","emoji":"🎯","name":"rocket"}`, false},
			{"an emoji beside a file", `{"format":"emoji","emoji":"🎯","file":"bafyreiimage"}`, false},
			{"a named icon over 64 characters", `{"format":"icon","name":"` + longName + `"}`, false},
			{"a named icon with a slash", `{"format":"icon","name":"a/b"}`, false},
			{"a named icon with the legacy emoji a read serves beside it", `{"format":"icon","name":"rocket","emoji":"🚀"}`, true},
			{"a file icon", `{"format":"file","file":"bafyreiimage"}`, true},
			{"a file icon with an emoji", `{"format":"file","file":"bafyreiimage","emoji":"🎯"}`, false},
			{"a file id over 255 characters", `{"format":"file","file":"` + strings.Repeat("b", 256) + `"}`, false},
			{"a file id with a slash", `{"format":"file","file":"a/b"}`, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				body := `{"type":"page","name":"Home","icon":` + tc.icon + `,"markdown":"## Start"}`

				// when
				schemaErr := validateAgainstSchema(t, entry.Schema, json.RawMessage(body))
				fx := newV2Fixture(t)
				_, createErr := fx.CreateObject(context.Background(), testSpaceId, []byte(body), true, false)

				// then
				if tc.valid {
					assert.NoError(t, schemaErr, "the schema refuses what the create takes")
					assert.NoError(t, createErr)
					return
				}
				assert.Error(t, schemaErr, "the schema takes what the create refuses")
				apiErr := v2Err(t, createErr)
				require.NotEmpty(t, apiErr.Issues)
				assert.True(t, strings.HasPrefix(apiErr.Issues[0].Path, "/icon"), "%+v", apiErr.Issues)
			})
		}
	})
}

func TestV2CreateObjectShortcutBoundaries(t *testing.T) {
	t.Run("a typeless body of properties alone stays with the shortcut and is refused at type", func(t *testing.T) {
		// given — only an icon or a width keeps a typeless body a document
		fx := newV2Fixture(t)

		// when
		_, err := fx.CreateObject(context.Background(), testSpaceId, []byte(`{"properties":{"name":"Home"}}`), false, false)

		// then
		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "/type", apiErr.Issues[0].Path)
	})

	t.Run("the shortcut drops a read's envelope members as the document form does", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		captured := fx.expectCreate("newObj")
		fx.expectEtagRead("newObj")

		// when
		_, err := fx.CreateObject(context.Background(), testSpaceId,
			[]byte(`{"type":"page","name":"Home","markdown":"body","etag":"abcd1234","warnings":[{"message":"from the read"}]}`), false, false)

		// then
		require.NoError(t, err)
		assert.Equal(t, "Home", pbtypes.GetString((*captured).Details, bundle.RelationKeyName.String()))
		assert.Equal(t, []string{"body"}, snapshotTexts(*captured))
	})

	t.Run("a discussion member keeps the body on the document form and its checks", func(t *testing.T) {
		// given — discussion is the document's member: the shortcut's map
		// decode would keep the last of two names, the document refuses both
		fx := newV2Fixture(t)

		// when
		_, err := fx.CreateObject(context.Background(), testSpaceId,
			[]byte(`{"type":"page","discussion":"chat1","properties":{"name":"First","name":"Second"}}`), false, false)

		// then
		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1, "%+v", apiErr.Issues)
		assert.Equal(t, "/properties/name", apiErr.Issues[0].Path)
	})

	t.Run("a subtree read is refused by name on the shortcut too", func(t *testing.T) {
		fx := newV2Fixture(t)

		_, err := fx.CreateObject(context.Background(), testSpaceId,
			[]byte(`{"type":"page","name":"Home","subtree":true}`), false, false)

		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "/subtree", apiErr.Issues[0].Path)
	})
}

// TestV2CreateObjectMixedForms pins the refusal of a body that mixes the
// two forms: it is addressed to the member that picked the document form,
// never to the name or markdown the caller had right.
func TestV2CreateObjectMixedForms(t *testing.T) {
	// hintNames asserts a repair names each member, whatever its punctuation
	hintNames := func(t *testing.T, hint string, members ...string) {
		t.Helper()
		for _, member := range members {
			assert.Contains(t, hint, member, "the repair must name %s: %s", member, hint)
		}
	}
	// dryRunSucceeds follows a repair: the repaired body must be a valid create
	dryRunSucceeds := func(t *testing.T, fx *v2Fixture, body string) {
		t.Helper()
		_, err := fx.CreateObject(context.Background(), testSpaceId, []byte(body), true, false)
		require.NoError(t, err, "following the repair must succeed: %s", body)
	}

	t.Run("a cover beside name and markdown is refused at the cover, and both repairs succeed", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)

		// when — no create expectation: nothing may be created
		_, err := fx.CreateObject(context.Background(), testSpaceId,
			[]byte(`{"type":"page","name":"Home","cover":{"format":"color","color":"red"},"markdown":"## Start"}`), false, false)

		// then
		apiErr := v2Err(t, err)
		assert.Equal(t, v2model.CodeValidationFailed, apiErr.Code)
		require.Len(t, apiErr.Issues, 1, "%+v", apiErr.Issues)
		issue := apiErr.Issues[0]
		assert.Equal(t, "/cover", issue.Path)
		hintNames(t, issue.Message, "cover", "name", "markdown")
		hintNames(t, issue.Hint, "drop", "cover", "properties.name", "blocks")
		dryRunSucceeds(t, fx, `{"type":"page","name":"Home","markdown":"## Start"}`)
		dryRunSucceeds(t, fx, `{"type":"page","properties":{"name":"Home"},"cover":{"format":"color","color":"red"},"blocks":[{"type":"heading_2","text":"Start"}]}`)
	})

	t.Run("blocks beside a name are refused at blocks, and the repair names only the name", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)

		// when
		_, err := fx.CreateObject(context.Background(), testSpaceId,
			[]byte(`{"type":"page","name":"Home","icon":{"format":"emoji","emoji":"🎯"},"blocks":[{"type":"paragraph","text":"x"}]}`), false, false)

		// then
		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1, "%+v", apiErr.Issues)
		assert.Equal(t, "/blocks", apiErr.Issues[0].Path)
		assert.NotContains(t, apiErr.Issues[0].Message, "markdown")
		hintNames(t, apiErr.Issues[0].Hint, "drop", "blocks", "properties.name")
		assert.NotContains(t, apiErr.Issues[0].Hint, "as blocks", "no markdown to move")
		dryRunSucceeds(t, fx, `{"type":"page","name":"Home","icon":{"format":"emoji","emoji":"🎯"}}`)
	})

	t.Run("a markdown body beside a cover is asked for blocks, not for a name", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)

		// when
		_, err := fx.CreateObject(context.Background(), testSpaceId,
			[]byte(`{"type":"page","markdown":"## Start","cover":{"format":"color","color":"red"}}`), false, false)

		// then
		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1, "%+v", apiErr.Issues)
		hintNames(t, apiErr.Issues[0].Hint, "blocks")
		assert.NotContains(t, apiErr.Issues[0].Hint, "properties.name")
	})

	t.Run("every member that picked the document form is named, each with the whole repair, and following it succeeds", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)

		// when
		_, err := fx.CreateObject(context.Background(), testSpaceId,
			[]byte(`{"type":"page","name":"Home","kind":"page","cover":{"format":"color","color":"red"},"markdown":"x"}`), true, false)

		// then
		apiErr := v2Err(t, err)
		paths := make([]string, 0, len(apiErr.Issues))
		for _, issue := range apiErr.Issues {
			paths = append(paths, issue.Path)
			hintNames(t, issue.Hint, "drop", "cover", "kind")
		}
		assert.Equal(t, []string{"/cover", "/kind"}, paths)
		dryRunSucceeds(t, fx, `{"type":"page","name":"Home","markdown":"x"}`)
	})

	t.Run("a body with no type is told the shortcut needs one, and following that succeeds", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)

		// when
		_, err := fx.CreateObject(context.Background(), testSpaceId,
			[]byte(`{"name":"Home","kind":"page","blocks":[]}`), true, false)

		// then
		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 2, "%+v", apiErr.Issues)
		for _, issue := range apiErr.Issues {
			hintNames(t, issue.Hint, "drop", "blocks", "kind", "add type")
		}
		dryRunSucceeds(t, fx, `{"name":"Home","type":"page"}`)
	})

	t.Run("a read's metadata does not survive into the shortcut repair", func(t *testing.T) {
		// given — an etag copied from a read: both forms drop it, so the
		// repair names only what picked the document form
		for _, body := range []string{
			`{"type":"page","name":"Home","cover":{"format":"color","color":"red"},"etag":"abcd1234"}`,
			`{"type":"page","name":"Home","blocks":[],"etag":"abcd1234","warnings":[]}`,
		} {
			fx := newV2Fixture(t)

			// when
			_, err := fx.CreateObject(context.Background(), testSpaceId, []byte(body), true, false)

			// then
			apiErr := v2Err(t, err)
			require.Len(t, apiErr.Issues, 1, "%s: %+v", body, apiErr.Issues)
			assert.NotContains(t, apiErr.Issues[0].Hint, "etag", body)
			dryRunSucceeds(t, fx, `{"type":"page","name":"Home","etag":"abcd1234"}`)
		}
	})

	t.Run("a member neither form takes joins the shortcut repair", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)

		// when
		_, err := fx.CreateObject(context.Background(), testSpaceId,
			[]byte(`{"type":"page","name":"Home","cover":{"format":"color","color":"red"},"title":"Home"}`), true, false)

		// then: the issue is the cover's, the repair drops both
		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1, "%+v", apiErr.Issues)
		assert.Equal(t, "/cover", apiErr.Issues[0].Path)
		hintNames(t, apiErr.Issues[0].Hint, "drop", "cover", "title")
		dryRunSucceeds(t, fx, `{"type":"page","name":"Home"}`)
	})

	t.Run("a version marker the reader cannot take keeps the format's own verdict", func(t *testing.T) {
		// the members are only known to be the document's under the current
		// grammar, so dropping the marker is never the repair
		for _, tc := range []struct {
			name, body, path, says string
			code                   string
		}{
			{"a newer formatVersion", `{"formatVersion":"9.0","type":"page","name":"Home"}`, "", "9.0", v2model.CodeVersionUnsupported},
			{"an older formatVersion", `{"formatVersion":"1.0","type":"page","name":"Home"}`, "/formatVersion", "1.0", v2model.CodeValidationFailed},
			{"the legacy draft marker", `{"version":1,"type":"page","name":"Home"}`, "/version", "re-export", v2model.CodeValidationFailed},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// given
				fx := newV2Fixture(t)

				// when
				_, err := fx.CreateObject(context.Background(), testSpaceId, []byte(tc.body), false, false)

				// then
				apiErr := v2Err(t, err)
				assert.Equal(t, tc.code, apiErr.Code)
				if tc.path == "" {
					assert.Contains(t, apiErr.Message, tc.says)
					return
				}
				require.Len(t, apiErr.Issues, 1, "%+v", apiErr.Issues)
				assert.Equal(t, tc.path, apiErr.Issues[0].Path)
				assert.Contains(t, apiErr.Issues[0].Message, tc.says)
				assert.NotContains(t, apiErr.Issues[0].Hint, "keep the shortcut", "no form repair for a grammar the reader cannot read")
				assert.NotContains(t, apiErr.Issues[0].Hint, "omit", "an explicit version is never to be dropped")
				assert.NotContains(t, apiErr.Issues[0].Hint, `send "2.0"`, "nor relabeled")
			})
		}
	})

	t.Run("the current format version beside a name is an ordinary mixed body", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)

		// when
		_, err := fx.CreateObject(context.Background(), testSpaceId,
			[]byte(`{"formatVersion":"2.0","type":"page","name":"Home"}`), false, false)

		// then
		apiErr := v2Err(t, err)
		assert.Equal(t, v2model.CodeValidationFailed, apiErr.Code)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "/formatVersion", apiErr.Issues[0].Path)
		hintNames(t, apiErr.Issues[0].Hint, "drop", "formatVersion")
	})
}

// TestV2CreateObjectVersionPrecedence pins that an unreadable version marker
// is the verdict before any other refusal on POST /objects: every other
// check reads the members under the current grammar.
func TestV2CreateObjectVersionPrecedence(t *testing.T) {
	t.Run("the legacy draft marker beside a duplicate member is judged on its own", func(t *testing.T) {
		// given — the format checks the body's JSON before its marker, so the
		// duplicate would be reported first and the marker never judged
		fx := newV2Fixture(t)

		// when
		_, err := fx.CreateObject(context.Background(), testSpaceId,
			[]byte(`{"version":1,"type":"page","name":"Home","properties":{"note":"a","note":"b"}}`), false, false)

		// then
		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1, "%+v", apiErr.Issues)
		assert.Equal(t, "/version", apiErr.Issues[0].Path)
		assert.Contains(t, apiErr.Issues[0].Message, "re-export")
		assert.NotContains(t, apiErr.Issues[0].Hint, "drop")
	})

	t.Run("a newer version beside a subtree marker is still version_unsupported", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)

		// when
		_, err := fx.CreateObject(context.Background(), testSpaceId,
			[]byte(`{"formatVersion":"9.0","type":"page","name":"Home","subtree":true}`), false, false)

		// then
		apiErr := v2Err(t, err)
		assert.Equal(t, v2model.CodeVersionUnsupported, apiErr.Code)
		assert.Contains(t, apiErr.Message, "9.0")
		assert.Contains(t, apiErr.Message, "2.0")
	})

	t.Run("an unversioned subtree read is refused with the whole-object repair", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)

		// when
		_, err := fx.CreateObject(context.Background(), testSpaceId,
			[]byte(`{"type":"page","name":"Home","subtree":true}`), false, false)

		// then
		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "/subtree", apiErr.Issues[0].Path)
		require.NotEmpty(t, apiErr.Issues[0].SeeAlso)
		assert.Equal(t, v2model.OpGetObject, apiErr.Issues[0].SeeAlso[0].Op, "read the source whole")
	})

	t.Run("a repeated marker is refused as repeated, before either value is read", func(t *testing.T) {
		// the decoded body keeps only the last of two equal keys; the probe
		// is built from the raw members, so the repeat reaches the format
		for _, tc := range []struct{ body, path string }{
			{`{"formatVersion":"9.0","formatVersion":"2.0","type":"page","name":"Home"}`, "/formatVersion"},
			{`{"version":2,"version":1,"type":"page","name":"Home"}`, "/version"},
		} {
			// given
			fx := newV2Fixture(t)

			// when
			_, err := fx.CreateObject(context.Background(), testSpaceId, []byte(tc.body), false, false)

			// then
			apiErr := v2Err(t, err)
			assert.Equal(t, v2model.CodeValidationFailed, apiErr.Code, tc.body)
			require.Len(t, apiErr.Issues, 1, "%s: %+v", tc.body, apiErr.Issues)
			assert.Equal(t, tc.path, apiErr.Issues[0].Path, tc.body)
			assert.Contains(t, apiErr.Issues[0].Message, "duplicate", tc.body)
			assert.NotContains(t, apiErr.Issues[0].Hint, "keep the shortcut", tc.body)
		}
	})

	t.Run("a readable formatVersion beside the legacy marker leaves the subtree repair in place", func(t *testing.T) {
		// given — the legacy version beside a readable formatVersion is
		// redundant, not unreadable, so the version verdict has nothing to say
		fx := newV2Fixture(t)

		// when
		_, err := fx.CreateObject(context.Background(), testSpaceId,
			[]byte(`{"formatVersion":"2.0","version":2,"subtree":true}`), false, false)

		// then
		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1, "%+v", apiErr.Issues)
		assert.Equal(t, "/subtree", apiErr.Issues[0].Path)
		require.NotEmpty(t, apiErr.Issues[0].SeeAlso)
		assert.Equal(t, v2model.OpGetObject, apiErr.Issues[0].SeeAlso[0].Op)
	})

	t.Run("a document with an older canonical version is told to re-export, not to relabel", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)

		// when
		_, err := fx.CreateObject(context.Background(), testSpaceId,
			[]byte(`{"formatVersion":"1.0","type":"page","properties":{"name":"Home"},"blocks":[{"type":"paragraph","text":"x"}]}`), false, false)

		// then
		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "/formatVersion", apiErr.Issues[0].Path)
		assert.Contains(t, apiErr.Issues[0].Hint, "re-export")
		assert.NotContains(t, apiErr.Issues[0].Hint, "omit")
	})
}

// TestV2CreateObjectMixedFormRepairIsBounded pins that a mixed body with any
// number of root members gets a refusal of bounded size: the repair names
// the first few members the shortcut does not take and counts the rest.
func TestV2CreateObjectMixedFormRepairIsBounded(t *testing.T) {
	// given — a property map pasted at the root beside a name and blocks
	const pasted = 5000
	var body strings.Builder
	body.WriteString(`{"type":"page","name":"Home","blocks":[]`)
	for i := 0; i < pasted; i++ {
		fmt.Fprintf(&body, `,"field_%04d":"value"`, i)
	}
	body.WriteString(`}`)
	fx := newV2Fixture(t)

	// when
	_, err := fx.CreateObject(context.Background(), testSpaceId, []byte(body.String()), true, false)

	// then: one issue, at the member that picked the form, with a short repair
	apiErr := v2Err(t, err)
	require.Len(t, apiErr.Issues, 1)
	assert.Equal(t, "/blocks", apiErr.Issues[0].Path)
	hint := apiErr.Issues[0].Hint
	assert.Less(t, len(hint), 1024, "the repair must not grow with the body")
	assert.Contains(t, hint, "blocks")
	assert.Contains(t, hint, fmt.Sprintf("%d more", pasted+1-maxRepairMembers))
}

// TestV2CreateObjectMixedFormRepairBoundsNameBytes pins the byte bound: a
// member name is the caller's text, as long as the body allows, and the
// repair rides every issue, so a pasted key is cut rather than copied whole
// into each of them.
func TestV2CreateObjectMixedFormRepairBoundsNameBytes(t *testing.T) {
	// the document members that picked the form, each with an issue
	const documentMembers = `"blocks":[],"kind":"page","cover":{"format":"color","color":"red"},"collection_items":[]`
	refusal := func(t *testing.T, body string) *v2model.Error {
		t.Helper()
		fx := newV2Fixture(t)
		_, err := fx.CreateObject(context.Background(), testSpaceId, []byte(body), true, false)
		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 4, "one issue per member that picked the form")
		encoded, jerr := json.Marshal(apiErr)
		require.NoError(t, jerr)
		assert.Less(t, len(encoded), 8<<10, "the refusal must not carry the pasted keys")
		return apiErr
	}

	t.Run("a 4 MiB key is cut at a character boundary, and every member is still named", func(t *testing.T) {
		// given — the key sorts first
		longKey := "a" + strings.Repeat("é", 2<<20)

		// when
		apiErr := refusal(t, `{"type":"page","name":"Home","markdown":"x",`+documentMembers+`,"`+longKey+`":"pasted","z_second":"y"}`)

		// then
		for _, issue := range apiErr.Issues {
			assert.True(t, utf8.ValidString(issue.Hint))
			assert.Contains(t, issue.Hint, "aé")
			assert.Contains(t, issue.Hint, "...", "the long name is shown cut")
			assert.Contains(t, issue.Hint, "z_second")
		}
	})

	t.Run("several long keys fill the byte budget, and the rest are counted", func(t *testing.T) {
		// given — eight 1 MiB keys, each cut to the same size, more than the
		// budget holds
		var keys strings.Builder
		for i := 0; i < 8; i++ {
			fmt.Fprintf(&keys, `,"%c%s":"pasted"`, 'a'+i, strings.Repeat("x", 1<<20))
		}

		// when
		apiErr := refusal(t, `{"type":"page","name":"Home","markdown":"x",`+documentMembers+keys.String()+`}`)

		// then
		for _, issue := range apiErr.Issues {
			assert.Contains(t, issue.Hint, "more the shortcut does not take", "what the budget left out is counted")
		}
	})
}

func TestV2CreateObjectDocument(t *testing.T) {
	t.Run("a pasted read body creates a copy — etag and warnings are stripped", func(t *testing.T) {
		// reproduced live before the fix: POST /objects 400ed on the etag of
		// every GET shape — "read a document, create a copy" required
		// knowing which envelope fields to hand-strip.
		fx := newV2Fixture(t)
		captured := fx.expectCreate("cloneObj")
		fx.expectEtagRead("cloneObj")
		body := `{"formatVersion":"2.0","etag":"abcd1234","id":"sourceObj","type":"page",` +
			`"warnings":[{"message":"from the read"}],` +
			`"blocks":[{"id":"blockHeading1","type":"heading_1","text":"Section"}]}`

		result, err := fx.CreateObject(context.Background(), testSpaceId, []byte(body), false, true)

		require.NoError(t, err, "a GET body must clone without hand-stripping envelope fields")
		assert.Equal(t, "cloneObj", result.Id)
		assert.Empty(t, result.Warnings, "the read's warnings are the source's, not the clone's")
		require.NotNil(t, *captured)
	})

	t.Run("label-shaped block ids on create ride a warning", func(t *testing.T) {
		// a clone from a DEFAULT-shape read adopts the compact labels as the
		// new object's real ids — legal (the clone has no other id holders),
		// but almost never intended, so the adoption is named
		fx := newV2Fixture(t)
		fx.expectCreate("cloneObj")
		fx.expectEtagRead("cloneObj")
		body := `{"formatVersion":"2.0","type":"page","blocks":[` +
			`{"id":"aaaa1","type":"paragraph","text":"x"},` +
			`{"id":"keeper","type":"paragraph","text":"y"},` +
			`{"id":"tblOne1","type":"table","columns":[{"id":"colA"}],` +
			`"rows":[{"id":"rowA","cells":[[{"type":"toggle","text":"cell"},` +
			`{"indent":1,"id":"bbbb1","type":"paragraph","text":"inside"}]]}]}]}`

		result, err := fx.CreateObject(context.Background(), testSpaceId, []byte(body), false, true)

		require.NoError(t, err)
		require.Len(t, result.Warnings, 1)
		assert.Contains(t, result.Warnings[0].Message, `"aaaa1"`)
		assert.Contains(t, result.Warnings[0].Message, `"bbbb1"`, "a label inside a cell's descendants is flagged too")
		assert.NotContains(t, result.Warnings[0].Message, `"keeper"`, "only label-shaped ids are flagged")
		assert.Contains(t, result.Warnings[0].Hint, "?ids=full")
	})

	t.Run("the label-id warning describes the create, so a dry run does not claim an adoption", func(t *testing.T) {
		// given
		body := []byte(`{"formatVersion":"2.0","type":"page","blocks":[{"id":"aaaa1","type":"paragraph","text":"x"}]}`)
		want := []v2model.Issue{v2model.Issue{
			Path:    "/blocks",
			Message: `ids "aaaa1" look like compact labels from a default read and become this object's real ids`,
		}.Hintf("to clone with the source's real ids, read it with %s; to mint fresh ids, omit them", v2model.NewRef(v2model.OpGetObject).With("ids", "full"))}

		// when
		got := warnLabelShapedIds(body)

		// then
		assert.Equal(t, want, got)
	})

	t.Run("label-shaped ids beside a template: those the template's blocks hold get fresh ids, on both runs", func(t *testing.T) {
		// the merge remints a request block whose id a block of the applied
		// template already holds, so such an id never becomes the object's
		labelHint := v2model.Issue{}.Hintf("to clone with the source's real ids, read it with %s; to mint fresh ids, omit them", v2model.NewRef(v2model.OpGetObject).With("ids", "full"))
		body := []byte(`{"formatVersion":"2.0","type":"memo","template":"tpl-weekly","blocks":[` +
			`{"id":"aaaa1","type":"paragraph","text":"x"},{"id":"bbbb2","type":"paragraph","text":"y"}]}`)
		cases := []struct {
			dryRun bool
			want   []v2model.Issue
		}{
			{dryRun: true, want: []v2model.Issue{
				{Path: "/blocks", Message: `ids "aaaa1" look like compact labels from a default read and would become this object's real ids`, Hint: labelHint.Hint, SeeAlso: labelHint.SeeAlso},
				{Path: "/blocks", Message: `ids "bbbb2" look like compact labels from a default read; blocks of the applied template already hold them, so the request's blocks would get fresh ids`},
			}},
			{dryRun: false, want: []v2model.Issue{
				{Path: "/blocks", Message: `ids "aaaa1" look like compact labels from a default read and became this object's real ids`, Hint: labelHint.Hint, SeeAlso: labelHint.SeeAlso},
				v2model.Issue{Path: "/blocks", Message: `ids "bbbb2" look like compact labels from a default read; blocks of the applied template already held them, so the request's blocks got fresh ids`}.
					Hintf("read the object with %s for the ids it holds", v2model.NewRef(v2model.OpGetObject).With("ids", "full")),
			}},
		}
		for _, tc := range cases {
			// given: the template holds a bbbb2 of its own
			fx := newV2Fixture(t)
			fx.addTemplateType(t)
			fx.addMemoType(t)
			fx.addTemplate(t, "tpl-weekly", "Weekly memo", testMemoTypeId)
			fx.readerMock.EXPECT().ReadObject(mock.Anything, testSpaceId, "tpl-weekly").Return(apicore.ObjectRead{
				Snapshot: &model.SmartBlockSnapshotBase{Blocks: []*model.Block{{Id: "tpl-weekly", ChildrenIds: []string{"bbbb2"}}, {Id: "bbbb2"}}},
			}, nil).Maybe()
			if !tc.dryRun {
				fx.expectCreateWithTemplate("newObj")
				fx.expectEtagRead("newObj")
			}

			// when
			result, err := fx.CreateObject(context.Background(), testSpaceId, body, tc.dryRun, false)

			// then
			require.NoError(t, err, "dryRun=%v", tc.dryRun)
			require.GreaterOrEqual(t, len(result.Warnings), 2, "dryRun=%v: %v", tc.dryRun, result.Warnings)
			assert.Equal(t, tc.want, result.Warnings[:2], "dryRun=%v", tc.dryRun)
		}
	})

	t.Run("a label-shaped view id is never reported reminted: the merge renames blocks only", func(t *testing.T) {
		// given: the template holds a block whose id the request uses for a
		// VIEW, which the merge leaves alone
		labelHint := v2model.Issue{}.Hintf("to clone with the source's real ids, read it with %s; to mint fresh ids, omit them", v2model.NewRef(v2model.OpGetObject).With("ids", "full"))
		fx := newV2Fixture(t)
		fx.readerMock.EXPECT().ReadObject(mock.Anything, testSpaceId, "tpl-weekly").Return(apicore.ObjectRead{
			Snapshot: &model.SmartBlockSnapshotBase{Blocks: []*model.Block{{Id: "tpl-weekly", ChildrenIds: []string{"cccc3"}}, {Id: "cccc3"}}},
		}, nil).Once()
		body := []byte(`{"formatVersion":"2.0","type":"set","blocks":[{"id":"dataview","type":"dataview","views":[{"id":"cccc3","name":"All"}]}]}`)
		want := []v2model.Issue{{Path: "/blocks", Message: `ids "cccc3" look like compact labels from a default read and would become this object's real ids`, Hint: labelHint.Hint, SeeAlso: labelHint.SeeAlso}}

		// when
		got := fx.labelShapedIdWarnings(context.Background(), testSpaceId, body, "tpl-weekly", true)

		// then
		assert.Equal(t, want, got)
	})

	t.Run("the title notice says what a dry run would do and what a create did", func(t *testing.T) {
		for _, tc := range []struct {
			name, body, dry, real string
		}{
			{
				name: "a promoted heading", body: `{"type":"page","markdown":"# Draft\n\nbody"}`,
				dry:  `the first heading would become the object's name: "Draft"`,
				real: `the first heading became the object's name: "Draft"`,
			},
			{
				name: "a heading that repeats the name", body: `{"type":"page","name":"Draft","markdown":"# Draft\n\nbody"}`,
				dry:  "the first heading repeats the object's name and would be dropped",
				real: "the first heading repeated the object's name and was dropped",
			},
		} {
			for _, dryRun := range []bool{false, true} {
				// given
				fx := newV2Fixture(t)
				if !dryRun {
					fx.expectCreate("newObj")
					fx.expectEtagRead("newObj")
				}
				want := tc.real
				if dryRun {
					want = tc.dry
				}

				// when
				result, err := fx.CreateObject(context.Background(), testSpaceId, []byte(tc.body), dryRun, false)

				// then
				require.NoError(t, err, "%s, dryRun=%v", tc.name, dryRun)
				require.Len(t, result.Warnings, 1, "%s, dryRun=%v", tc.name, dryRun)
				assert.Equal(t, want, result.Warnings[0].Message, "%s, dryRun=%v", tc.name, dryRun)
			}
		}
	})

	t.Run("an unknown option's resend keeps a dry run a dry run", func(t *testing.T) {
		// a resend copied as a REST query in place of the request's would
		// drop dry_run and create the object; the preview's carries it
		options := v2model.RefListPropertyOptions(testSpaceId, "severity")
		for _, tc := range []struct {
			dryRun bool
			hint   string
			resend v2model.Ref
		}{
			{hint: "check the spelling against %s, or resend with %s to create it", resend: v2model.Resend("create_missing_options", "true")},
			{dryRun: true, hint: "check the spelling against %s, or resend with %s to preview creating it", resend: v2model.Resend("create_missing_options", "true").With("dry_run", "true")},
		} {
			// given: no create expectation, so a create fails the test
			fx := newV2Fixture(t)
			fx.addSelectProperty(t)
			want := v2model.Issue{Path: "/properties/severity", Message: `property "severity" has no option named "Nope", and this request did not ask to create one`}.
				Hintf(tc.hint, options, tc.resend)

			// when
			_, err := fx.CreateObject(context.Background(), testSpaceId, []byte(`{"type":"page","properties":{"severity":"Nope"}}`), tc.dryRun, false)

			// then
			apiErr := v2Err(t, err)
			require.NotEmpty(t, apiErr.Issues, "dryRun=%v", tc.dryRun)
			assert.Equal(t, want, apiErr.Issues[0], "dryRun=%v", tc.dryRun)
		}
	})

	t.Run("a ?block= subtree read cannot be cloned (partial marker)", func(t *testing.T) {
		// a ?block= read is a fragment of another document: schema-valid on
		// its face, so the envelope carries an explicit partial marker and
		// create names it, the way the equally partial outline is named.
		fx := newV2Fixture(t)
		fx.readerMock.EXPECT().ReadObject(mock.Anything, testSpaceId, "obj1").Return(editRead(t, editBaseDoc), nil)
		subtree, _, err := fx.GetObject(context.Background(), testSpaceId, "obj1", ObjectQuery{Block: "blockParent1"})
		require.NoError(t, err)
		assert.Contains(t, string(subtree), `"subtree":true`, "the subtree envelope carries the partial marker")
		require.Error(t, anyblockjson.Validate(subtree),
			"the partial envelope must not validate as a whole document (the way outline does not)")

		_, err = fx.CreateObject(context.Background(), testSpaceId, subtree, false, true)

		apiErr := v2Err(t, err)
		require.NotEmpty(t, apiErr.Issues)
		assert.Equal(t, "/subtree", apiErr.Issues[0].Path)
	})

	t.Run("full document creates with blocks", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		captured := fx.expectCreate("newObj")
		fx.expectEtagRead("newObj")

		// when
		result, err := fx.CreateObject(context.Background(), testSpaceId,
			[]byte(`{"formatVersion":"2.0","type":"page","properties":{"name":"Doc"},"blocks":[{"type":"paragraph","text":"hi"}]}`), false, true)

		// then
		require.NoError(t, err)
		assert.Equal(t, "newObj", result.Id)
		snapshot := *captured
		require.NotNil(t, snapshot)
		require.Len(t, snapshot.Blocks, 2, "root + paragraph")
		assert.NotNil(t, snapshot.Blocks[0].GetSmartblock())
		assert.Equal(t, "hi", snapshot.Blocks[1].GetText().GetText())
	})

	t.Run("absent type defaults to page", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		captured := fx.expectCreate("newObj")
		fx.expectEtagRead("newObj")

		// when
		result, err := fx.CreateObject(context.Background(), testSpaceId,
			[]byte(`{"formatVersion":"2.0","blocks":[{"type":"paragraph","text":"hi"}]}`), false, true)

		// then
		require.NoError(t, err)
		assert.Equal(t, "page", result.Type)
		assert.Equal(t, []string{"ot-page"}, (*captured).ObjectTypes)
	})

	t.Run("unknown type key gets a did-you-mean 400", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		fx.objectStore.AddObjects(t, testSpaceId, []objectstore.TestObject{{
			bundle.RelationKeyId:             domain.String("type-recipe"),
			bundle.RelationKeyName:           domain.String("Recipe"),
			bundle.RelationKeyUniqueKey:      domain.String("ot-recipe"),
			bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_objectType)),
		}})

		// when
		_, err := fx.CreateObject(context.Background(), testSpaceId,
			[]byte(`{"formatVersion":"2.0","type":"recipes","blocks":[]}`), false, true)

		// then
		apiErr := v2Err(t, err)
		assert.Equal(t, v2model.CodeValidationFailed, apiErr.Code)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "/type", apiErr.Issues[0].Path)
		assert.Contains(t, apiErr.Issues[0].Message, "recipe")
		assert.Contains(t, apiErr.Issues[0].Hint, "recipe")
	})

	t.Run("unknown property key is rejected, never silently created", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)

		// when
		_, err := fx.CreateObject(context.Background(), testSpaceId,
			[]byte(`{"formatVersion":"2.0","type":"page","properties":{"name":"ok","madeUpProp":"x"}}`), false, true)

		// then
		apiErr := v2Err(t, err)
		assert.Equal(t, v2model.CodeValidationFailed, apiErr.Code)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "/properties/madeUpProp", apiErr.Issues[0].Path)
		assert.Contains(t, apiErr.Issues[0].Hint, "POST /v2/spaces/"+testSpaceId+"/properties")
	})

	t.Run("structurally invalid document returns path-addressed issues", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)

		// when
		_, err := fx.CreateObject(context.Background(), testSpaceId,
			[]byte(`{"formatVersion":"2.0","type":"page","blocks":[{"type":"wat"}]}`), false, true)

		// then
		apiErr := v2Err(t, err)
		assert.Equal(t, v2model.CodeValidationFailed, apiErr.Code)
		require.NotEmpty(t, apiErr.Issues)
		assert.Contains(t, apiErr.Issues[0].Path, "/blocks/0")
	})

	t.Run("newer format version is version_unsupported", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)

		// when
		_, err := fx.CreateObject(context.Background(), testSpaceId,
			[]byte(`{"formatVersion":"2.1","type":"page"}`), false, true)

		// then
		apiErr := v2Err(t, err)
		assert.Equal(t, v2model.CodeVersionUnsupported, apiErr.Code)
		assert.Contains(t, apiErr.Message, "document formatVersion 2.1")
		assert.Contains(t, apiErr.Message, "supported formatVersion 2.0")
	})

	t.Run("restricted type cannot be created", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)

		// when
		_, err := fx.CreateObject(context.Background(), testSpaceId,
			[]byte(`{"formatVersion":"2.0","type":"participant"}`), false, true)

		// then
		apiErr := v2Err(t, err)
		assert.Equal(t, v2model.CodeValidationFailed, apiErr.Code)
	})

	t.Run("object_type kind steers to POST types", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)

		// when
		_, err := fx.CreateObject(context.Background(), testSpaceId,
			[]byte(`{"formatVersion":"2.0","kind":"object_type","type_settings":{"api_key":"thing","property_definitions":[]}}`), false, true)

		// then
		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Contains(t, apiErr.Issues[0].Hint, "/types")
	})

	t.Run("items on a non-collection document is rejected", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)

		// when
		_, err := fx.CreateObject(context.Background(), testSpaceId,
			[]byte(`{"formatVersion":"2.0","type":"page","collection_items":["obj1"]}`), false, true)

		// then
		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "/collection_items", apiErr.Issues[0].Path)
	})

	t.Run("unknown select option names are created (SPEC §3)", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)
		captured := fx.expectCreate("newObj")
		fx.expectEtagRead("newObj")
		fx.mwMock.EXPECT().ObjectCreateRelationOption(mock.Anything, mock.MatchedBy(func(req *pb.RpcObjectCreateRelationOptionRequest) bool {
			return req.SpaceId == testSpaceId &&
				pbtypes.GetString(req.Details, bundle.RelationKeyRelationKey.String()) == "severity" &&
				pbtypes.GetString(req.Details, bundle.RelationKeyName.String()) == "Blocker"
		})).Return(&pb.RpcObjectCreateRelationOptionResponse{
			ObjectId: "opt-blocker",
			Error:    &pb.RpcObjectCreateRelationOptionResponseError{Code: pb.RpcObjectCreateRelationOptionResponseError_NULL},
		})

		// when
		result, err := fx.CreateObject(context.Background(), testSpaceId,
			[]byte(`{"formatVersion":"2.0","type":"task","properties":{"severity":["High","Blocker"]}}`), false, true)

		// then
		require.NoError(t, err)
		require.NotNil(t, result.Created)
		assert.Equal(t, []v2model.CreatedOption{{Property: "severity", Name: "Blocker"}}, result.Created.Options)
		values := pbtypes.GetStringList((*captured).Details, "severity")
		assert.Equal(t, []string{"opt-high", "opt-blocker"}, values, "existing option resolved, missing one created")
	})

	t.Run("dry run creates nothing and reports would-be side effects", func(t *testing.T) {
		// given: no creator or RPC expectations — any call would fail the test
		fx := newV2Fixture(t)
		fx.addSelectProperty(t)

		// when
		result, err := fx.CreateObject(context.Background(), testSpaceId,
			[]byte(`{"formatVersion":"2.0","type":"task","properties":{"severity":["Blocker"]}}`), true, true)

		// then
		require.NoError(t, err)
		assert.True(t, result.DryRun)
		assert.Empty(t, result.Id)
		require.NotNil(t, result.Created)
		assert.Equal(t, []v2model.CreatedOption{{Property: "severity", Name: "Blocker"}}, result.Created.Options)
	})
}

func TestV2CreateTemplate(t *testing.T) {
	t.Run("endpoint defaults template type before validating templateFor", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		captured := fx.expectCreate("newTemplate")
		fx.expectEtagRead("newTemplate")
		// the fixture's derived-id stub answers TypeIdByKey ("drv-ot-task") —
		// a per-test override cannot shadow it (see newV2FixtureBare)

		// when
		result, err := fx.CreateTemplate(context.Background(), testSpaceId,
			[]byte(`{"formatVersion":"2.0","template_for":"task","layout_width_percent":137.5,"properties":{"name":"Weekly"}}`), false, true)

		// then
		require.NoError(t, err)
		assert.Equal(t, "newTemplate", result.Id)
		assert.Equal(t, "template", result.Type)
		snapshot := *captured
		assert.Equal(t, 0.375, pbtypes.GetFloat64(snapshot.Blocks[0].Fields, "width"))
		assert.Equal(t, []string{"ot-template", "ot-task"}, snapshot.ObjectTypes)
		assert.Equal(t, "drv-ot-task", pbtypes.GetString(snapshot.Details, bundle.RelationKeyTargetObjectType.String()))
	})

	t.Run("templateFor is required", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)

		// when
		_, err := fx.CreateTemplate(context.Background(), testSpaceId,
			[]byte(`{"formatVersion":"2.0","type":"template","properties":{"name":"Weekly"}}`), false, true)

		// then
		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "/template_for", apiErr.Issues[0].Path)
	})

	t.Run("templateFor under properties names the level it belongs at", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)

		// when
		_, err := fx.CreateTemplate(context.Background(), testSpaceId,
			[]byte(`{"formatVersion":"2.0","type":"template","properties":{"name":"Weekly","template_for":"task"}}`), false, true)

		// then
		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "/properties/template_for", apiErr.Issues[0].Path)
		assert.Contains(t, apiErr.Issues[0].Message, "top-level member beside properties")
	})

	t.Run("explicit non-template type is not overwritten by the endpoint default", func(t *testing.T) {
		fx := newV2Fixture(t)

		_, err := fx.CreateTemplate(context.Background(), testSpaceId,
			[]byte(`{"formatVersion":"2.0","type":"page","template_for":"task"}`), false, true)

		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "/type", apiErr.Issues[0].Path)
	})

	t.Run("unknown space is a 404", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)

		// when
		_, err := fx.CreateObject(context.Background(), "ghost", []byte(`{"type":"page"}`), false, true)

		// then
		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusNotFound, apiErr.Status)
	})
}

func TestV2CreateRefusesExportLegends(t *testing.T) {
	// A legend is not inert on create: property_internal_keys rebinds every
	// spelling in the document to the stored key it names, so a caller could
	// aim a value at a bundled property it never spelled in `properties`.
	// Verified against the codec: {"Foo":"bar"} with {"Foo":"description"}
	// stores under `description`, not `Foo`.
	t.Run("property_internal_keys is refused, and the verdict names the member", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		body := `{"formatVersion":"2.0","type":"page","properties":{"Foo":"bar"},` +
			`"property_internal_keys":{"Foo":"description"}}`

		// when
		_, err := fx.CreateObject(context.Background(), testSpaceId, []byte(body), false, true)

		// then
		apiErr := v2Err(t, err)
		assert.Equal(t, v2model.CodeValidationFailed, apiErr.Code)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "/property_internal_keys", apiErr.Issues[0].Path)
		assert.Contains(t, apiErr.Issues[0].Message, "export legend")
		assert.Contains(t, apiErr.Issues[0].Hint, "`properties`")
	})

	t.Run("option_ids is refused the same way", func(t *testing.T) {
		// given
		fx := newV2Fixture(t)
		body := `{"formatVersion":"2.0","type":"page","properties":{"Tag":["Red"]},` +
			`"option_ids":{"Tag":{"Red":"optRed"}}}`

		// when
		_, err := fx.CreateObject(context.Background(), testSpaceId, []byte(body), false, true)

		// then
		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Equal(t, "/option_ids", apiErr.Issues[0].Path)
	})

	t.Run("a pasted read body still clones — inert envelope fields are untouched", func(t *testing.T) {
		// the legend refusal must not regress the read-then-copy path: etag,
		// id, warnings and block ids are stripped, not refused.
		// given
		fx := newV2Fixture(t)
		fx.expectCreate("cloneObj")
		fx.expectEtagRead("cloneObj")
		body := `{"formatVersion":"2.0","etag":"abcd1234","id":"sourceObj","type":"page",` +
			`"warnings":[{"message":"from the read"}],` +
			`"blocks":[{"id":"blockHeading1","type":"heading_1","text":"Section"}]}`

		// when
		_, err := fx.CreateObject(context.Background(), testSpaceId, []byte(body), false, true)

		// then
		require.NoError(t, err)
	})
}
