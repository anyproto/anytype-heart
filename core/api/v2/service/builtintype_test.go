package v2service

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v2model "github.com/anyproto/anytype-heart/core/api/v2/model"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
)

// TestBuiltInTypeKeyRefusals: create_type with a built-in type's key said
// the key "is taken by bundled type 'Recipe' — it already exists", while the
// space had not installed Recipe: list_types did not show it and get_type
// answered not found. The caller then minted kitchen_recipe (and, for
// contact, a second type named "Contact"). The refusals now say the space
// does not have the built-in yet and how to use it: a create_object with
// its type installs it.
func TestBuiltInTypeKeyRefusals(t *testing.T) {
	ctx := context.Background()

	for _, body := range []string{
		`{"name":"Recipe","api_key":"recipe"}`,
		`{"name":"Recipe"}`,
	} {
		t.Run("create_type names the uninstalled built-in and the create that installs it: "+body, func(t *testing.T) {
			fx := newV2Fixture(t)

			_, err := fx.CreateType(ctx, testSpaceId, []byte(body), false, true)

			apiErr := v2Err(t, err)
			assert.Equal(t, http.StatusBadRequest, apiErr.Status)
			require.Len(t, apiErr.Issues, 1)
			issue := apiErr.Issues[0]
			assert.Contains(t, issue.Message, `is the key of the built-in type "Recipe", which this space has not installed yet`)
			assert.NotContains(t, issue.Message, "already exists")
			assert.Contains(t, issue.Hint, `create an object with type "recipe"`)
			assert.Contains(t, issue.Hint, "which installs it")
			assert.Contains(t, issue.Hint, "or choose another key and a name of its own")
			assert.Contains(t, issue.SeeAlso, v2model.NewRef(v2model.OpCreateObject, "space_id", testSpaceId))
			assert.Contains(t, issue.SeeAlso, v2model.RefUpdateType(testSpaceId, "recipe"))
		})
	}

	t.Run("create_type on a removed built-in says it was removed, not how to install it", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.addType(t, testSpaceId, objectstore.TestObject{
			bundle.RelationKeyId:            domain.String("drv-ot-recipe"),
			bundle.RelationKeyUniqueKey:     domain.String("ot-recipe"),
			bundle.RelationKeyName:          domain.String("Recipe"),
			bundle.RelationKeyIsUninstalled: domain.Bool(true),
		})

		_, err := fx.CreateType(ctx, testSpaceId, []byte(`{"name":"Recipe","api_key":"recipe"}`), false, true)

		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Contains(t, apiErr.Issues[0].Message, `built-in type "Recipe", which this space removed`)
		assert.NotContains(t, apiErr.Issues[0].Hint, "installs")
	})

	t.Run("get_type of an uninstalled built-in says how to install it", func(t *testing.T) {
		fx := newV2Fixture(t)

		_, _, err := fx.GetType(ctx, testSpaceId, "recipe", ObjectQuery{})

		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusNotFound, apiErr.Status)
		assert.Contains(t, apiErr.Message, `"recipe" is the built-in type "Recipe", not installed in space`)
		assert.Contains(t, apiErr.Message, `creating an object with type "recipe" installs it`)
	})

	t.Run("an installed built-in is an ordinary taken key", func(t *testing.T) {
		fx := newV2Fixture(t)
		fx.addType(t, testSpaceId, objectstore.TestObject{
			bundle.RelationKeyId:        domain.String("drv-ot-recipe"),
			bundle.RelationKeyUniqueKey: domain.String("ot-recipe"),
			bundle.RelationKeyName:      domain.String("Recipe"),
		})

		_, err := fx.CreateType(ctx, testSpaceId, []byte(`{"name":"Recipe","api_key":"recipe"}`), false, true)

		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		assert.Contains(t, apiErr.Issues[0].Message, `is taken by type "Recipe"`)
		assert.Contains(t, apiErr.Issues[0].Hint, "update it with")
	})
}

// TestBuiltInTypeHintsOfferOnlyRepairsThatWork: a built-in type hint is
// followed literally, so it offers a repair only when create_object accepts
// it. recipe and contact install through a create; image is a built-in too,
// but create_object refuses it (its objects come from uploads), so its hint
// names the upload instead.
func TestBuiltInTypeHintsOfferOnlyRepairsThatWork(t *testing.T) {
	ctx := context.Background()

	for _, key := range []string{"recipe", "contact"} {
		t.Run(key+": the hint's create is accepted", func(t *testing.T) {
			fx := newV2Fixture(t)

			_, _, err := fx.GetType(ctx, testSpaceId, key, ObjectQuery{})
			apiErr := v2Err(t, err)
			assert.Contains(t, apiErr.Message, fmt.Sprintf("creating an object with type %q installs it", key))

			// follow it: the create reaches the creator, which installs a
			// bundled type it is handed
			captured := fx.expectCreate("obj-" + key)
			fx.expectEtagRead("obj-" + key)
			res, err := fx.CreateObject(ctx, testSpaceId, []byte(fmt.Sprintf(`{"type":%q,"name":"First"}`, key)), false, true)
			require.NoError(t, err)
			assert.Equal(t, "obj-"+key, res.Id)
			require.NotNil(t, *captured)
		})
	}

	t.Run("image: get_type names the upload, never a create_object create_object refuses", func(t *testing.T) {
		fx := newV2Fixture(t)

		_, _, err := fx.GetType(ctx, testSpaceId, "image", ObjectQuery{})

		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusNotFound, apiErr.Status)
		assert.Contains(t, apiErr.Message, `is the built-in type "Image", not installed in space`)
		assert.NotContains(t, apiErr.Message, "installs it")
		require.Len(t, apiErr.Issues, 1)
		assert.Contains(t, apiErr.Issues[0].Message, "come from file uploads")
		assert.Contains(t, apiErr.Issues[0].SeeAlso, v2model.RefUploadFile(testSpaceId))

		// the repair the hint used to offer is refused
		_, err = fx.CreateObject(ctx, testSpaceId, []byte(`{"type":"image","name":"First"}`), false, true)
		assert.Equal(t, http.StatusBadRequest, v2Err(t, err).Status)
	})

	t.Run("image: create_type's key refusal names the upload", func(t *testing.T) {
		fx := newV2Fixture(t)

		_, err := fx.CreateType(ctx, testSpaceId, []byte(`{"name":"Image","api_key":"image"}`), false, true)

		apiErr := v2Err(t, err)
		require.Len(t, apiErr.Issues, 1)
		issue := apiErr.Issues[0]
		assert.Contains(t, issue.Message, `built-in type "Image", which this space has not installed yet`)
		assert.NotContains(t, issue.Hint, "create an object")
		assert.Contains(t, issue.Hint, "file uploads")
		assert.Contains(t, issue.SeeAlso, v2model.RefUploadFile(testSpaceId))
		assert.NotContains(t, issue.SeeAlso, v2model.NewRef(v2model.OpCreateObject, "space_id", testSpaceId))
	})
}
