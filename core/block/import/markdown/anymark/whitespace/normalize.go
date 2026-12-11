package whitespace

import (
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

var (
	// Unicode ditch table.
	//
	// U+200C (zero width non-joiner) must not be here: it is part of correct
	// spelling in Persian, Urdu, Kurdish and Pashto and controls conjuncts in
	// Indic scripts, so dropping it changes the text.
	unicodeWhitespaceDitch = map[rune]struct{}{
		'\r':     struct{}{},
		'\u200B': struct{}{}, // Zero width space.
		'\u2060': struct{}{}, // Word joiner.
		'\uFEFF': struct{}{}, // Zero width no-break.
	}

	// Whitespace replacement character map.
	//
	// U+180E (Mongolian vowel separator) must not be here: it has not been
	// whitespace since Unicode 6.3, and it selects the final form of the vowel
	// after it, so replacing it with a space splits the word.
	//
	// U+202F (narrow no-break space) must not be here either: in Mongolian it
	// joins a stem to its suffix and affects shaping, and French puts it before
	// ":;?!". It is Unicode whitespace, so markdown emphasis next to it parses
	// as it does next to a regular space.
	unicodeWhitespaceRepl = map[rune]struct{}{
		'\u0009': struct{}{}, // Character tabulation (HT.)
		'\u00A0': struct{}{}, // No-break space.
		'\u2000': struct{}{}, // En quad.
		'\u2001': struct{}{}, // Em quad.
		'\u2002': struct{}{}, // En space.
		'\u2003': struct{}{}, // Em space.
		'\u2004': struct{}{}, // Three-per-em space.
		'\u2005': struct{}{}, // Four-per-em space.
		'\u2006': struct{}{}, // Six-per-em space.
		'\u2007': struct{}{}, // Figure space.
		'\u2008': struct{}{}, // Punctuation space.
		'\u2009': struct{}{}, // Thin space.
		'\u200A': struct{}{}, // Hair space.
		'\u2028': struct{}{}, // Line separator.
		'\u2029': struct{}{}, // Paragraph separator.
		'\u205F': struct{}{}, // Medium mathemtical space.
		'\u3000': struct{}{}, // Ideographic space.
	}
)

// Normalize string.
//
// Normalizes the string to NFC and replaces characters in the provided Unicode
// whitespace character table with regular spaces, and ditches any character
// in the ditch table.
func normalizeString(in string, spaceTbl, ditchTbl map[rune]struct{}) string {
	result := make([]rune, 0, len(in))

	for _, r := range norm.NFC.String(in) {
		if r == '\u000B' || r == '\u000C' {
			// Translate form feed and line tabulation.
			r = '\n'
		}

		if _, ws := spaceTbl[r]; ws {
			result = append(result, ' ')
		} else if _, ditch := ditchTbl[r]; !ditch {
			result = append(result, r)
		}
	}

	return string(result)
}

// Whitespace normalize string.
//
// Normalizes the string to NFC and replaces all non-line-breaking Unicode
// whitespace characters with regular spaces, and ditches any carriage returns.
func WhitespaceNormalizeString(in string) string {
	return blankInvisibleLines(normalizeString(in, unicodeWhitespaceRepl, unicodeWhitespaceDitch))
}

// keptInvisibles are kept inside text but show nothing on a line of their own.
const keptInvisibles = "\u202F\u200C\u180E"

// blankInvisibleLines keeps a line without visible content a blank line for
// markdown. Such a line used to become spaces; with U+202F, U+200C and U+180E
// kept it would be content, and could, say, add a row to the table above it.
// On those lines U+202F becomes a regular space and U+200C and U+180E go.
func blankInvisibleLines(in string) string {
	if !strings.ContainsAny(in, keptInvisibles) {
		return in
	}
	lines := strings.Split(in, "\n")
	for i, line := range lines {
		if strings.TrimFunc(line, isInvisible) != "" {
			continue
		}
		lines[i] = strings.Map(func(r rune) rune {
			switch r {
			case '\u202F':
				return ' '
			case '\u200C', '\u180E':
				return -1
			}
			return r
		}, line)
	}
	return strings.Join(lines, "\n")
}

func isInvisible(r rune) bool {
	return unicode.IsSpace(r) || strings.ContainsRune(keptInvisibles, r)
}
