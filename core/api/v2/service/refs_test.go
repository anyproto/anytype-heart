package v2service

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v2model "github.com/anyproto/anytype-heart/core/api/v2/model"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

func TestPropertyNotFoundInventoryDoesNotOverpromisePublicList(t *testing.T) {
	fx := newV2Fixture(t)
	properties := make([]objectstore.TestObject, 0, maxListedKeys+1)
	for i := 0; i <= maxListedKeys; i++ {
		key := fmt.Sprintf("repair_property_%02d", i)
		property := objectstore.TestObject{
			bundle.RelationKeyId:             domain.String("rel-" + key),
			bundle.RelationKeyRelationKey:    domain.String(key),
			bundle.RelationKeyName:           domain.String(key),
			bundle.RelationKeyRelationFormat: domain.Int64(int64(model.RelationFormat_longtext)),
			bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_relation)),
		}
		if i == 0 {
			property[bundle.RelationKeyIsHidden] = domain.Bool(true)
		}
		properties = append(properties, property)
	}
	fx.objectStore.AddObjects(t, testSpaceId, properties)

	apiErr := v2Err(t, fx.propertyNotFoundError(testSpaceId, "!!!!!!!!", errKeys{}))
	assert.Contains(t, apiErr.Message, "known property keys:")
	assert.NotContains(t, apiErr.Message, "list all")
	require.Len(t, apiErr.Issues, 1, "a truncated key list carries the list operation as an issue on the key parameter")
	assert.Equal(t, "key", apiErr.Issues[0].Path)
	assert.Contains(t, apiErr.Issues[0].Hint, "total above")
	assert.Contains(t, apiErr.Issues[0].Hint, "hidden addressable properties are excluded")
	assert.Equal(t, []v2model.Ref{v2model.RefListProperties(testSpaceId)}, apiErr.Issues[0].SeeAlso)

	closeMatch := v2Err(t, fx.propertyNotFoundError(testSpaceId, "repair_property_0x", errKeys{}))
	assert.Contains(t, closeMatch.Message, "did you mean repair_property_")
	assert.NotContains(t, closeMatch.Message, "hidden addressable properties", "a concrete suggestion wins over the fallback")
}

// TestPropertyNotFoundNamesAnUninstalledBuiltIn: a built-in property the
// space does not have is not an unknown key — the refusal names the
// property, says nothing adds it, and points at creating one of the
// caller's own.
func TestPropertyNotFoundNamesAnUninstalledBuiltIn(t *testing.T) {
	fx := newV2Fixture(t)

	apiErr := v2Err(t, fx.propertyNotFoundError(testSpaceId, "priority", errKeys{}))

	assert.Equal(t, http.StatusNotFound, apiErr.Status)
	assert.Equal(t, fmt.Sprintf(`property "priority" is the built-in property "Priority" (format number), which space %q does not have`, testSpaceId), apiErr.Message)
	require.Len(t, apiErr.Issues, 1)
	issue := apiErr.Issues[0]
	assert.Equal(t, "the API does not add built-in properties to a space", issue.Message)
	assert.Equal(t, []v2model.Ref{v2model.RefCreateProperty(testSpaceId), v2model.RefListProperties(testSpaceId)}, issue.SeeAlso)
	assert.NotContains(t, apiErr.Message+issue.Message+issue.Hint, "install")
}
