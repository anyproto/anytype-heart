package v2service

// validate.go implements POST /v2/validate: structural + format-semantic
// validation of an AnyBlock document. It exposes
// anyblockjson.Validate directly — the package cannot see the space, so
// referential validation (option names, a type's actual property keys) is
// the space-aware write layer, not this endpoint.

import (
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
	// a caller writes the current format: an absent formatVersion means it,
	// as on every create. A body that is not an object is the validator's
	// to report.
	if defaulted, err := withCurrentFormat(data); err == nil {
		data = defaulted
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
