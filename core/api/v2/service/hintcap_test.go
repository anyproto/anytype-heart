package v2service

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pkg/lib/anyblockjson"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
)

// TestColumnTypoHintIsCapped: a misspelled column key is tipped toward the
// dataview's own columns, and the hint lists them. A dataview can carry
// hundreds of columns; the hint names at most maxListedKeys of them and the
// total, the same cap every candidate list on this surface keeps.
func TestColumnTypoHintIsCapped(t *testing.T) {
	keys := []string{
		"name", "type", "createdDate", "creator", "lastModifiedDate", "lastModifiedBy", "lastOpenedDate",
		"backlinks", "links", "tag", "description", "done", "dueDate", "assignee", "status",
		"source", "author", "url", "email", "phone",
	}
	require.Greater(t, len(keys), maxListedKeys)
	properties := make([]string, 0, len(keys))
	for _, key := range keys {
		rel, err := bundle.GetRelation(domain.RelationKey(key))
		require.NoError(t, err, key)
		properties = append(properties, fmt.Sprintf(`{"property":%q,"format":%q}`, key, anyblockjson.FormatName(rel.Format)))
	}
	doc := `{"formatVersion":"2.0","id":"obj1","type":"collection","properties":{"name":"Wide"},"blocks":[` +
		`{"id":"dataview","type":"dataview","is_collection":true,"properties":[` + strings.Join(properties, ",") + `],` +
		`"views":[{"id":"viewAll1","name":"All","columns":[{"property":"name"}]}]}]}`

	fx := newV2Fixture(t)
	fx.expectMutate(editRead(t, doc))

	_, err := fx.PatchObject(context.Background(), testSpaceId, "obj1",
		patchBody(`{"op":"update_view","columns":{"lastOpendDate":{"hidden":true}}}`), "", false, true)

	apiErr := v2Err(t, err)
	assert.Equal(t, http.StatusBadRequest, apiErr.Status)
	require.Len(t, apiErr.Issues, 1)
	issue := apiErr.Issues[0]
	assert.Contains(t, issue.Message, `did you mean "lastOpenedDate"?`)
	assert.NotContains(t, issue.Message, "—")
	require.True(t, strings.HasPrefix(issue.Hint, "this dataview's columns: "), issue.Hint)
	listed := strings.Split(strings.TrimPrefix(issue.Hint, "this dataview's columns: "), ", ")
	assert.Len(t, listed, maxListedKeys+1, "the capped names and the total")
	assert.Equal(t, fmt.Sprintf("… (%d total)", len(keys)), listed[maxListedKeys])
}
