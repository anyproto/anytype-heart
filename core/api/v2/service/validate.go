package v2service

// validate.go implements POST /v2/validate: structural + format-semantic
// validation of an AnyBlock document. It exposes
// anyblockjson.Validate directly — the package cannot see the space, so
// referential validation (option names, a type's actual property keys) is
// the space-aware write layer, not this endpoint.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"

	v2model "github.com/anyproto/anytype-heart/core/api/v2/model"
	"github.com/anyproto/anytype-heart/pkg/lib/anyblockjson"
)

// ValidateDocument checks an AnyBlock document and returns the issue list
// in the C6 shape. Validation findings are the endpoint's result, not an
// error — the generate → validate → repair loop consumes them as data.
func (s *Service) ValidateDocument(data []byte) v2model.ValidateResponse {
	resp := v2model.ValidateResponse{Issues: []v2model.Issue{}, Warnings: []v2model.Issue{}}
	// both rewrites below decode the root into a map, which keeps one of two
	// members with the same name: a body that has such a pair goes to the
	// validator as sent, so the duplicate is reported rather than erased
	if !hasDuplicateRootMember(data) {
		// a caller writes the current format: an absent formatVersion means
		// it, as on every create. A body that is not an object is the
		// validator's to report.
		if defaulted, err := withCurrentFormat(data); err == nil {
			data = defaulted
		}
		// a read's own members (link, discussion, warnings) are ignored by
		// every write, so an untouched read validates; the validation
		// schema declares them (apiV2ValidateSchema)
		if fields, err := parseEnvelope(data); err == nil && stripValidationIgnored(fields) {
			if stripped, err := encodeEnvelope(fields); err == nil {
				data = stripped
			}
		}
	}
	err := anyblockjson.ValidateWarn(data, collectWidthWarnings(&resp.Warnings))
	if err == nil {
		return resp
	}

	var validationErr *anyblockjson.ValidationError
	if !errors.As(err, &validationErr) {
		resp.Issues = append(resp.Issues, v2model.Issue{Message: fmt.Sprintf("validate document: %v", err)})
		return resp
	}
	// the repair names the schema the validator applied: the document kind,
	// unnarrowed. The create kinds are narrower (a type document with
	// blocks is valid here and refused on create), so they would misdirect.
	resp.Issues = append(resp.Issues, enumTipIssues(documentIssues(apiV2ValidateKind, validationErr.Issues), docLookup(data))...)
	if validationErr.NewerFormat {
		// The formatVersion issue already names both
		// versions; the hint steers the repair loop.
		for i := range resp.Issues {
			if resp.Issues[i].Path == "/formatVersion" {
				resp.Issues[i].Hint = "the document was produced by a newer version of the AnyBlock format — upgrade this application or re-export with an older version"
			}
		}
	}
	return resp
}

// apiV2ValidationIgnored are the members validate drops before the codec
// sees a body: the API's added read members and a read's warnings. Every
// create drops them too (normalizeCreateBody), and the validation schema
// declares them, so the endpoint and its schema agree.
func apiV2ValidationIgnored() map[string]map[string]any {
	members := map[string]map[string]any{
		"warnings": {
			"type":          "array",
			"items":         map[string]any{"type": "object"},
			"x-output-only": true,
			"description":   "A read's warnings. Ignored on validation and on every write.",
		},
	}
	for name, schema := range apiV2AddedMembers {
		members[name] = schema
	}
	return members
}

// stripValidationIgnored deletes apiV2ValidationIgnored's members,
// reporting whether any was there.
func stripValidationIgnored(fields map[string]json.RawMessage) bool {
	stripped := false
	for member := range apiV2ValidationIgnored() {
		if _, ok := fields[member]; ok {
			delete(fields, member)
			stripped = true
		}
	}
	return stripped
}

// hasDuplicateRootMember reports whether a JSON object names one root
// member twice. Anything that is not an object answers false.
func hasDuplicateRootMember(data []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(data))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return false
	}
	seen := map[string]bool{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return false
		}
		key, ok := tok.(string)
		if !ok {
			return false
		}
		if seen[key] {
			return true
		}
		seen[key] = true
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return false
		}
	}
	return false
}
