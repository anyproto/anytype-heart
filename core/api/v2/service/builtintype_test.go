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
// space did not have Recipe: list_types did not show it and get_type
// answered not found. The refusals say the space does not have the built-in,
// that nothing adds it, and what the caller can do instead — never that a
// create installs it.
func TestBuiltInTypeKeyRefusals(t *testing.T) {
	ctx := context.Background()

	for _, body := range []string{
		`{"name":"Recipe","api_key":"recipe"}`,
		`{"name":"Recipe"}`,
	} {
		t.Run("create_type on the key of a built-in the space does not have says the key is reserved: "+body, func(t *testing.T) {
			fx := newV2Fixture(t)

			_, err := fx.CreateType(ctx, testSpaceId, []byte(body), false, true)

			apiErr := v2Err(t, err)
			assert.Equal(t, http.StatusBadRequest, apiErr.Status)
			require.Len(t, apiErr.Issues, 1)
			issue := apiErr.Issues[0]
			assert.Contains(t, issue.Message, `is the key of the built-in type "Recipe", which this space does not have and the API does not add`)
			assert.NotContains(t, issue.Message, "already exists")
			assert.Equal(t, "give the type a key of its own (type_settings.api_key), or a name that derives a different key", issue.Hint)
			assert.NotContains(t, issue.Message+issue.Hint, "install")
			assert.Empty(t, issue.SeeAlso, "no operation installs the built-in, so none is offered")
		})
	}

	t.Run("a type may carry a built-in's name under a key of its own", func(t *testing.T) {
		// the KEY is what is reserved, which is what the refusal above says
		fx := newV2Fixture(t)

		result, err := fx.CreateType(ctx, testSpaceId, []byte(`{"name":"Recipe","api_key":"kitchen_recipe"}`), true, true)

		require.NoError(t, err)
		assert.Equal(t, "kitchen_recipe", result.Key)
		assert.True(t, result.DryRun)
	})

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

	t.Run("get_type of a built-in the space does not have says so, and what to use instead", func(t *testing.T) {
		fx := newV2Fixture(t)

		_, _, err := fx.GetType(ctx, testSpaceId, "recipe", ObjectQuery{})

		apiErr := v2Err(t, err)
		assert.Equal(t, http.StatusNotFound, apiErr.Status)
		assert.Equal(t, `type "recipe" is the built-in type "Recipe", which space "space1" does not have`, apiErr.Message)
		require.Len(t, apiErr.Issues, 1)
		issue := apiErr.Issues[0]
		assert.Contains(t, issue.Message, "the API does not add built-in types to a space")
		assert.Contains(t, issue.SeeAlso, v2model.RefListTypes(testSpaceId))
		assert.Contains(t, issue.SeeAlso, v2model.RefCreateType(testSpaceId))
		assert.NotContains(t, apiErr.Message+issue.Message+issue.Hint, "install")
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
// followed literally, so it offers only what the API does. recipe and
// contact are built-ins the space does not have: nothing installs them, and
// a create with one is refused with the same repair the lookup names. image
// is a system type whose objects come from uploads, so its hint names the
// upload instead.
func TestBuiltInTypeHintsOfferOnlyRepairsThatWork(t *testing.T) {
	ctx := context.Background()

	for _, key := range []string{"recipe", "contact"} {
		t.Run(key+": a create with the built-in is refused with the lookup's own repair", func(t *testing.T) {
			// no creator expectation: reaching the creator fails the test
			fx := newV2Fixture(t)

			_, _, err := fx.GetType(ctx, testSpaceId, key, ObjectQuery{})
			lookup := v2Err(t, err)
			require.Len(t, lookup.Issues, 1)

			for _, dryRun := range []bool{false, true} {
				_, err = fx.CreateObject(ctx, testSpaceId, []byte(fmt.Sprintf(`{"type":%q,"name":"First"}`, key)), dryRun, true)

				apiErr := v2Err(t, err)
				assert.Equal(t, http.StatusBadRequest, apiErr.Status)
				assert.Equal(t, v2model.CodeValidationFailed, apiErr.Code)
				require.Len(t, apiErr.Issues, 1)
				issue := apiErr.Issues[0]
				assert.Equal(t, "/type", issue.Path)
				assert.Contains(t, issue.Message, "which this space does not have")
				assert.Equal(t, lookup.Issues[0].Hint, issue.Hint, "one repair, whichever route refused")
				assert.NotContains(t, issue.Message+issue.Hint, "install")
			}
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
