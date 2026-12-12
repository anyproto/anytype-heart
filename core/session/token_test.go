package session

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSessionToken(t *testing.T) {
	t.Run("generated token validates with the same key", func(t *testing.T) {
		// given
		token, err := generateToken(signingKey)
		require.NoError(t, err)

		// when
		err = validateToken(signingKey, token)

		// then
		assert.NoError(t, err)
	})

	t.Run("two tokens from the same key differ", func(t *testing.T) {
		// when
		first, err := generateToken(signingKey)
		require.NoError(t, err)
		second, err := generateToken(signingKey)
		require.NoError(t, err)

		// then
		assert.NotEqual(t, first, second)
	})

	t.Run("token signed with another key is rejected", func(t *testing.T) {
		// given
		token, err := generateToken([]byte("another-key"))
		require.NoError(t, err)

		// when
		err = validateToken(signingKey, token)

		// then
		assert.Error(t, err)
	})

	t.Run("token with a tampered signature is rejected", func(t *testing.T) {
		// given
		token, err := generateToken(signingKey)
		require.NoError(t, err)
		parts := strings.Split(token, ".")
		require.Len(t, parts, 3)
		signature, err := base64.RawURLEncoding.DecodeString(parts[2])
		require.NoError(t, err)
		signature[0] ^= 0xff
		parts[2] = base64.RawURLEncoding.EncodeToString(signature)

		// when
		err = validateToken(signingKey, strings.Join(parts, "."))

		// then
		assert.Error(t, err)
	})

	t.Run("unsigned token with alg none is rejected", func(t *testing.T) {
		// given
		header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
		claims := base64.RawURLEncoding.EncodeToString([]byte(`{"seed":"x"}`))

		// when
		err := validateToken(signingKey, header+"."+claims+".")

		// then
		assert.Error(t, err)
	})

	t.Run("malformed token is rejected", func(t *testing.T) {
		// when
		err := validateToken(signingKey, "not-a-token")

		// then
		assert.Error(t, err)
	})
}
