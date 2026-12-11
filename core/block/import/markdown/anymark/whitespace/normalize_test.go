package whitespace

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestWhitespaceNormalizeString(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
		want string
	}{
		{
			name: "keeps zero width non-joiner in a Persian word",
			in:   "می\u200cروم",
			want: "می\u200cروم",
		},
		{
			name: "keeps zero width non-joiner in a Devanagari conjunct",
			in:   "क्\u200cष",
			want: "क्\u200cष",
		},
		{
			name: "keeps zero width non-joiner between words of a sentence",
			in:   "من می\u200cروم\r\n",
			want: "من می\u200cروم\n",
		},
		{
			name: "keeps the Mongolian vowel separator inside a word",
			in:   "ᠬᠠᠷ\u180eᠠ",
			want: "ᠬᠠᠷ\u180eᠠ",
		},
		{
			name: "keeps the narrow no-break space before a Mongolian suffix",
			in:   "ᠰᠠᠷ\u180eᠠ\u202fᠶᠢᠨ",
			want: "ᠰᠠᠷ\u180eᠠ\u202fᠶᠢᠨ",
		},
		{
			name: "keeps the narrow no-break space before French punctuation",
			in:   "Attention\u202f: oui\u202f!",
			want: "Attention\u202f: oui\u202f!",
		},
		{
			name: "turns a line of only a narrow no-break space into a blank line",
			in:   "a\n\u202f\nb",
			want: "a\n \nb",
		},
		{
			name: "turns a line of only whitespace with a narrow no-break space into a blank line",
			in:   "a\n \u202f\t\nb",
			want: "a\n   \nb",
		},
		{
			name: "drops a zero width non-joiner or vowel separator alone on a line",
			in:   "a\n\u200c\n\u180e \nb",
			want: "a\n\n \nb",
		},
		{
			name: "keeps a narrow no-break space next to visible text on its line",
			in:   "a\n\u202f!\nb\u202f",
			want: "a\n\u202f!\nb\u202f",
		},
		{
			name: "ditches carriage return, zero width space, word joiner and BOM",
			in:   "a\rb\u200bc\u2060d\ufeffe",
			want: "abcde",
		},
		{
			name: "replaces unicode spaces with a regular space",
			in:   "a\u00a0b\u2003c\tד",
			want: "a b c ד",
		},
		{
			name: "translates form feed and line tabulation to a newline",
			in:   "a\u000cb\u000bc",
			want: "a\nb\nc",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// when
			got := WhitespaceNormalizeString(tc.in)

			// then
			assert.Equal(t, tc.want, got)
		})
	}
}
