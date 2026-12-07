package full

import "strings"

// modelText is a success body as the model reads it: the same JSON text
// with the HTML-safety escapes Go's encoder writes for the ampersand and
// the angle brackets (\u0026, \u003c, \u003e) spelled as the characters
// they stand for. Both spellings decode to the same value, but a model
// copies text, not values: a deep link served with \u0026 between its
// two parameters and pasted into a reply opens nothing, and every escape
// costs five more bytes. The REST bytes are left as they are; only the
// tool text changes. An escape pair is consumed whole, so an escaped
// backslash followed by u0026 stays exactly as written.
func modelText(body []byte) string {
	if !strings.Contains(string(body), `\u00`) {
		return string(body)
	}
	var out strings.Builder
	out.Grow(len(body))
	for i := 0; i < len(body); i++ {
		c := body[i]
		if c != '\\' || i+1 >= len(body) {
			out.WriteByte(c)
			continue
		}
		if body[i+1] == 'u' && i+5 < len(body) {
			if r, ok := htmlEscapes[strings.ToLower(string(body[i+2:i+6]))]; ok {
				out.WriteByte(r)
				i += 5
				continue
			}
		}
		out.WriteByte(c)
		out.WriteByte(body[i+1])
		i++
	}
	return out.String()
}

// htmlEscapes are the escapes encoding/json writes for HTML safety alone;
// JSON itself needs none of them.
var htmlEscapes = map[string]byte{"0026": '&', "003c": '<', "003e": '>'}
