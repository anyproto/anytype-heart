package spacedomain

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestValidSpaceId(t *testing.T) {
	for name, tc := range map[string]struct {
		id   string
		want bool
	}{
		"a space id":            {"bafyreifhyhdwrhwc23yi52w42osr4erqhiu2domqd3vwnngdee23kulpre.3aop5yrnf383q", true},
		"empty":                 {"", false},
		"a parent directory":    {"..", false},
		"the current directory": {".", false},
		"a path":                {"../other", false},
		"a separator":           {"a/b", false},
		"a backslash":           {`a\b`, false},
		"a space":               {"a b", false},
		"an underscore":         {"a_b", false},
		"too long":              {strings.Repeat("a", maxSpaceIdLen+1), false},
		"the longest":           {strings.Repeat("a", maxSpaceIdLen), true},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, ValidSpaceId(tc.id))
		})
	}
}
