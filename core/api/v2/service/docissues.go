package v2service

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/anyproto/any-block/codec/anyblockjson"

	v2model "github.com/anyproto/anytype-heart/core/api/v2/model"
)

// docissues.go turns the format's validation issues into the C6 shape and
// attaches the repair each recurring one needs. The format speaks for the
// document; this layer knows which endpoint took it (the schema kind the
// caller can read) and adds that. Round-two eval F6, F9 and F10 were all the
// same finding: a verdict that names the fault but not the fix costs the
// caller a round trip per fault, and the fix was one literal away.

// formatVersionRequired is the repair for a wrong formatVersion: the one
// legal value, spelled once, or no member at all.
var formatVersionRequired = fmt.Sprintf(`omit formatVersion (the current version is assumed) or send %q`, anyblockjson.FormatVersion)

// formatVersionUnreadable is the repair for a well-formed format version this
// reader does not read: a conversion, never a new label.
var formatVersionUnreadable = fmt.Sprintf(`re-export the document from a current Anytype, which writes formatVersion %q; changing the marker alone would read it under a grammar it was not written in`, anyblockjson.FormatVersion)

// missingMemberIssue matches the validator's "missing property 'x'" verdict.
var missingMemberIssue = regexp.MustCompile(`^missing property '([^']+)'$`)

// keyMemberNotAllowed is the format's verdict on a `key` member — its prose
// explains the format's own history and cancels itself ("spelled property
// in every structure … spelled it key earlier"); the repair is one sentence.
const keyMemberNotAllowed = `property "key" is not allowed`

// documentIssues maps the format's issues onto v2 issues for a document the
// `kind` schema describes ("object", "type"; "" for a fragment nothing
// documents whole).
func documentIssues(kind string, issues []anyblockjson.Issue) []v2model.Issue {
	out := make([]v2model.Issue, 0, len(issues))
	// the validator states a one-of-three identity requirement on a type's
	// definition as three "missing property" verdicts at one path — a caller
	// who obeys all three writes three members where one was asked for
	missingAt := map[string][]string{}
	for _, issue := range issues {
		if m := missingMemberIssue.FindStringSubmatch(issue.Message); m != nil {
			missingAt[issue.Path] = append(missingAt[issue.Path], m[1])
		}
	}
	collapsed := map[string]bool{}
	for _, issue := range issues {
		v := v2model.Issue{Path: issue.Path, Message: issue.Message}
		switch {
		case issue.Path == "/formatVersion" && strings.HasPrefix(issue.Message, "formatVersion "):
			if strings.Contains(issue.Message, "newer than") {
				break
			}
			if strings.Contains(issue.Message, "not supported by this reader") {
				// a well-formed version the reader cannot read: the body was
				// written in another grammar, so omitting or relabeling the
				// marker would read its members under one they were not
				// written for
				v = v.WithHint(v2model.Plain(formatVersionUnreadable))
				break
			}
			if kind == "" {
				v = v.WithHint(v2model.Plain(formatVersionRequired))
			} else {
				v = v.Hintf("%s — %s shows the document shape", formatVersionRequired, v2model.RefGetSchema(kind))
			}
		case strings.HasPrefix(issue.Message, keyMemberNotAllowed):
			v.Message = keyMemberNotAllowed + ` — the member that names a property is spelled "property"; rename the member and keep its value`
			v = schemaRef(v, kind)
		case len(missingAt[issue.Path]) > 1 && missingMemberIssue.MatchString(issue.Message):
			if collapsed[issue.Path] {
				continue
			}
			collapsed[issue.Path] = true
			members := missingAt[issue.Path]
			v.Message = fmt.Sprintf("missing property: one of %s is required", strings.Join(quoteAll(members), ", "))
			if isTypeDefinitionPath(issue.Path) {
				v.Message = `missing property — a definition names its property: give "name" (its display name; an unknown one is created) or "property" (a key the space serves)`
			}
			v = schemaRef(v, kind)
		case strings.Contains(issue.Message, "is not allowed"):
			v = schemaRef(v, kind)
		}
		out = append(out, v)
	}
	return out
}

// schemaRef points an issue at the schema of the document's kind, when one
// documents it whole.
func schemaRef(v v2model.Issue, kind string) v2model.Issue {
	if kind == "" || v.Hint != "" {
		return v
	}
	return v.Hintf("%s shows the members this document takes", v2model.RefGetSchema(kind))
}

func isTypeDefinitionPath(path string) bool {
	return strings.HasPrefix(path, "/type_settings/property_definitions/") || strings.HasPrefix(path, "/property_definitions/")
}

// rebaseIssuePaths rewrites every issue path of a v2 error through fn, so a
// refusal addresses the request the caller sent rather than the document
// the endpoint built from it.
func rebaseIssuePaths(err error, fn func(string) string) error {
	var v2Err *v2model.Error
	if !errors.As(err, &v2Err) {
		return err
	}
	for i := range v2Err.Issues {
		v2Err.Issues[i].Path = fn(v2Err.Issues[i].Path)
	}
	return v2Err
}

// rebaseWarningPaths is rebaseIssuePaths for a result's warnings.
func rebaseWarningPaths(warnings []v2model.Issue, fn func(string) string) {
	for i := range warnings {
		warnings[i].Path = fn(warnings[i].Path)
	}
}

// typeDefinitionMemberIssues catches the two guesses a type definition
// invites before the format sees them: `key` for the member that names the
// property, and `type` for its format. The format refuses `key` on its own,
// but prunes `type` as unreliable beside the other fault — so a caller was
// told to rename one member and nothing about the other, dropped it, and
// every field silently became text (F10). Both are named here, at the path
// the caller sent them.
func typeDefinitionMemberIssues(definitions []map[string]any, pathPrefix, kind string) []v2model.Issue {
	var issues []v2model.Issue
	for i, def := range definitions {
		at := fmt.Sprintf("%s/%d", pathPrefix, i)
		_, hasKey := def["key"]
		_, hasProperty := def["property"]
		_, hasName := def["name"]
		if hasKey && !hasProperty && !hasName {
			issues = append(issues, v2model.Issue{
				Path:    at + "/key",
				Message: keyMemberNotAllowed + ` — the member that names a property is spelled "property"; rename the member and keep its value`,
			})
		}
		_, hasType := def["type"]
		_, hasFormat := def["format"]
		if hasType && !hasFormat {
			issues = append(issues, v2model.Issue{
				Path:    at + "/type",
				Message: `property "type" is not allowed — a definition's value kind is spelled "format" (text, number, select, multi_select, date, checkbox, url, email, phone, objects, files); rename the member and keep its value`,
			})
		}
	}
	for i := range issues {
		issues[i] = schemaRef(issues[i], kind)
	}
	return issues
}

// typeBodyKind names the schema kind that documents a type body: the flat
// body is kind type, the interchange document kind type_document — the two
// differ in every member, so a repair pointing at the wrong one contradicts
// itself.
func typeBodyKind(flat bool) string {
	if flat {
		return "type"
	}
	return "type_document"
}

// rawTypeDefinitions decodes a type body's property_definitions as sent,
// for the member pre-scan; nil when absent or not an array.
func rawTypeDefinitions(fields map[string]json.RawMessage) []map[string]any {
	raw, ok := fields["type_settings"]
	if !ok {
		return nil
	}
	var settings struct {
		Definitions []map[string]any `json:"property_definitions"`
	}
	if json.Unmarshal(raw, &settings) != nil {
		return nil
	}
	return settings.Definitions
}

// readWarningIsNoise reports a format warning a read should not serve: one
// addressed at a member this API strips from every document it serves
// (apiV2ExcludedMembers — the legends and the stored type key). A warning
// about an entry that was not written into a member the caller never sees
// names nothing they can act on (round-two eval F18: forty-two of them
// across two runs, acted on by none). Keyed on the PATH, not the prose:
// the format's wording is not this layer's to match, and a warning about a
// served member is kept whatever it says.
func readWarningIsNoise(iss anyblockjson.Issue) bool {
	member, _, _ := strings.Cut(strings.TrimPrefix(iss.Path, "/"), "/")
	return member != "" && apiV2ExcludedSet[member]
}

// readWarningPath re-addresses a format warning under /properties/ at the
// member the read serves, as one escaped JSON Pointer token. The format names
// the property by its stored key in some warnings (a bson id, for a
// space-minted property) and by its served spelling, unescaped, in others (a
// display name holding a "/" under ?keys=name). Both are matched against the
// object's own properties, longest first, so "Start/End" is one member and
// not "Start" followed by a step into it.
func readWarningPath(path string, keys []string, spell func(stored string) string) string {
	rest, ok := strings.CutPrefix(path, "/properties/")
	if !ok {
		return path
	}
	matched, served := "", ""
	for _, stored := range keys {
		spelled := spell(stored)
		for _, candidate := range []string{stored, spelled} {
			if len(candidate) > len(matched) && (rest == candidate || strings.HasPrefix(rest, candidate+"/")) {
				matched, served = candidate, spelled
			}
		}
	}
	if matched == "" {
		return path
	}
	return "/properties/" + v2model.PointerToken(served) + rest[len(matched):]
}

// readWarningIssue is a read warning in the C6 shape, with the repair for
// the one degradation an exposed operation fixes: a date stored in
// milliseconds where seconds belong is a value set_properties rewrites.
func readWarningIssue(iss anyblockjson.Issue) v2model.Issue {
	issue := v2model.Issue{Path: iss.Path, Message: iss.Message}
	if strings.Contains(iss.Message, "milliseconds where seconds belong") {
		issue = issue.Hintf("set the value in seconds with the set_properties op (%s)", v2model.RefGetOpSchema("set_properties"))
	}
	return issue
}
