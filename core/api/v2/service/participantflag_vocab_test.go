package v2service

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v2model "github.com/anyproto/anytype-heart/core/api/v2/model"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/localstore/objectstore"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

// participantFlagSpellings are what a caller may send for the flag of the account's own
// participant: its stored key, its slug, its name and a fold of the key.
var participantFlagSpellings = []string{
	bundle.RelationKeyParticipantWriteGrantRequired.String(),
	"participant_write_grant_required",
	"Participant write grant required",
	"PARTICIPANTWRITEGRANTREQUIRED",
}

// The flag of the account's own participant is a bundled relation the API's vocabulary
// leaves out: no lookup of a name a caller sends finds it, by any spelling.
func TestParticipantFlagIsInNoApiVocabulary(t *testing.T) {
	// the control: a bundled relation the vocabulary has is found by the same lookups
	control := bundle.RelationKeyDescription.String()
	require.True(t, propertyKeyExistsIn(nil, control))
	_, named := bundledPropertyNamed(control)
	require.True(t, named)
	vocab := newV2Fixture(t).apiKeys(testSpaceId, nil)
	require.True(t, vocab.PropertyTermFacts(control).LiveStoredKey)
	require.True(t, dormantBundledProperty(bundle.RelationKeyTasks.String(), nil), "the control is no dormant built-in")

	for _, spelling := range participantFlagSpellings {
		t.Run(spelling, func(t *testing.T) {
			// when
			key, named := bundledPropertyNamed(spelling)

			// then
			assert.False(t, named, "named the built-in %q", key)
			assert.False(t, propertyKeyExistsIn(nil, spelling))
			assert.False(t, vocab.PropertyTermFacts(spelling).LiveStoredKey)
			assert.False(t, dormantBundledProperty(spelling, nil))
		})
	}
}

// In a space that has no such property, the key of the flag and its spellings are a key
// nobody knows: the answer is word for word the one any unknown key gets, as it was before
// the flag existed. It names no built-in property.
func TestV2ListPropertyOptions_ParticipantFlagAbsent(t *testing.T) {
	const unknown = "zzNobodyHasThisKeyAtAll"
	notFound := func(t *testing.T, fx *v2Fixture, key string) *v2model.Error {
		_, _, _, err := fx.ListPropertyOptions(context.Background(), testSpaceId, key, "", 0, 25)
		var v2Err *v2model.Error
		require.ErrorAs(t, err, &v2Err)
		return v2Err
	}
	for _, spelling := range participantFlagSpellings {
		t.Run(spelling, func(t *testing.T) {
			// given: a space with a property of its own, and none like the flag
			fx := newV2Fixture(t)
			fx.objectStore.AddObjects(t, testSpaceId, []objectstore.TestObject{{
				bundle.RelationKeyId:             domain.String("rel-priority"),
				bundle.RelationKeyRelationKey:    domain.String("priority"),
				bundle.RelationKeyName:           domain.String("Priority"),
				bundle.RelationKeyRelationFormat: domain.Int64(int64(model.RelationFormat_status)),
				bundle.RelationKeyResolvedLayout: domain.Int64(int64(model.ObjectType_relation)),
			}})
			want := notFound(t, fx, unknown)

			// when
			got := notFound(t, fx, spelling)

			// then
			assert.Equal(t, 404, got.Status)
			assert.Equal(t, want.Code, got.Code)
			assert.Equal(t, strings.ReplaceAll(want.Message, unknown, spelling), got.Message)
			assert.Equal(t, len(want.Issues), len(got.Issues))
			assert.NotContains(t, got.Message, "built-in")
			for _, issue := range got.Issues {
				assert.NotContains(t, issue.Message, "built-in")
			}
		})
	}
}
