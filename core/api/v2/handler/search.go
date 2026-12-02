package v2handler

// search.go holds the search handlers. Search
// is a READ carried by POST only because the request needs a body: the
// routes attach no idempotency middleware, and a supplied ?dry_run=true is
// ignored (a read is its own dry run). Pagination is the C10 query params —
// a body `limit` is rejected by the strict request schema with a steering
// hint.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/anyproto/anytype-heart/core/api/pagination"
	v2model "github.com/anyproto/anytype-heart/core/api/v2/model"
	v2service "github.com/anyproto/anytype-heart/core/api/v2/service"
)

// maxSearchRequestBody caps the search request body. The search routes carry
// no idempotency middleware (and with it no body-size guard), so without a
// cap here io.ReadAll is attacker-sized — and the body feeds the recursive
// filter parser. A legitimate search body (filter ≤ 4096 bytes, bounded
// sorts/fields) is orders of magnitude smaller.
const maxSearchRequestBody = 1 << 20 // 1 MiB

// decodeSearchRequest decodes the search body strictly (C13): unknown
// fields are rejected, with C10 steering when the field is a pagination
// param that belongs in the query string.
func decodeSearchRequest(c *gin.Context) (v2model.SearchRequest, bool) {
	var req v2model.SearchRequest
	body, err := io.ReadAll(io.LimitReader(c.Request.Body, maxSearchRequestBody+1))
	if err != nil {
		RespondError(c, v2model.ValidationFailed("read request body",
			v2model.Issue{Message: err.Error()}))
		return req, false
	}
	if len(body) > maxSearchRequestBody {
		RespondError(c, v2model.RequestTooLarge(
			fmt.Sprintf("search request body exceeds the %d-byte limit", maxSearchRequestBody)))
		return req, false
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return req, true // an empty body is a match-everything search
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		issue := v2model.Issue{Message: err.Error(), Hint: "the search body takes query, type, filter, filters, sorts, fields"}
		if field, ok := unknownFieldName(err); ok {
			issue.Path = v2model.MemberPointer(field)
			if field == "limit" || field == "offset" {
				issue = issue.Hintf("pagination is a query parameter, not a body field — resend with %s", v2model.Resend(field, "25"))
			}
		}
		RespondError(c, v2model.ValidationFailed("invalid search request", issue))
		return req, false
	}
	return req, true
}

// unknownFieldName extracts the field name from encoding/json's
// unknown-field error text (the decoder exposes no typed error for it).
func unknownFieldName(err error) (string, bool) {
	const marker = `unknown field "`
	msg := err.Error()
	idx := strings.Index(msg, marker)
	if idx < 0 {
		return "", false
	}
	rest := msg[idx+len(marker):]
	end := strings.Index(rest, `"`)
	if end < 0 {
		return "", false
	}
	return rest[:end], true
}

// SearchObjectsHandler searches one space
//
//	@Summary		Search objects in a space
//	@Description	`filter` (compact string) and `filters` (structured array) spell one filter; send one. Pagination is a query parameter, refused in the body. Without type, filter or filters, types whose name matches query lead as rows with kind type; search_space with type set to a row's key lists its objects, create_object with it adds one.
//	@Id				search_space
//	@Tags			Search
//	@Accept			json
//	@Produce		json
//	@Param			space_id	path		string									true	"Space id, from GET /v2/spaces (every space: POST /v2/search)"
//	@Param			request		body		object									true	"Search request"
//	@Param			offset		query		int										false	"Items to skip"		default(0)
//	@Param			limit		query		int										false	"Items to return"	default(25)
//	@Success		200			{object}	v2model.ListResponse[v2model.ObjectRow]	"Minimal object rows, led by the types a text query matches by name (kind type)"
//	@Failure		400			{object}	v2model.Error							"Invalid request (validation_failed / ambiguous_input)"
//	@Failure		404			{object}	v2model.Error							"Space not found"
//	@Security		bearerauth
//	@Router			/v2/spaces/{space_id}/search [post]
func SearchObjectsHandler(s *v2service.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		req, ok := decodeSearchRequest(c)
		if !ok {
			return
		}
		offset := c.GetInt(pagination.QueryParamOffset)
		limit := c.GetInt(pagination.QueryParamLimit)
		rows, total, hasMore, warnings, err := s.SearchObjects(c.Request.Context(), c.Param("space_id"), req, offset, limit)
		if err != nil {
			RespondError(c, err)
			return
		}
		resp := v2model.NewListResponse(rows, total, offset, limit, hasMore, v2service.SearchNarrowHint)
		// Full-text search counts the fetched candidates, including lookahead.
		if hasMore && req.Query != "" {
			resp.Message = "at least " + resp.Message
		}
		resp.Warnings = warnings
		c.JSON(http.StatusOK, resp)
	}
}

// GlobalSearchObjectsHandler searches every space
//
//	@Summary		Search objects across spaces
//	@Description	Searches loaded spaces; type keys and option names resolve per space. Warnings report skipped or unavailable spaces. total is a lower bound when clipped; page while has_more. Rows carry space_id. Without type, filter or filters, types whose name matches query lead as rows with kind type; search_space with type set to a row's key lists its objects, create_object with it adds one.
//	@Id				search_global
//	@Tags			Search
//	@Accept			json
//	@Produce		json
//	@Param			request	body		object									true	"Search request"
//	@Param			offset	query		int										false	"Items to skip"		default(0)
//	@Param			limit	query		int										false	"Items to return"	default(25)
//	@Param			ids		query		string									false	"How each row's space_id is spelled: compact (default) is the short space reference; full is the whole <cid>.<replicationKey> id, and the spelling to store outside this API"
//	@Success		200		{object}	v2model.ListResponse[v2model.ObjectRow]	"Minimal object rows with space_id, led by the types a text query matches by name (kind type)"
//	@Failure		400		{object}	v2model.Error							"Invalid request"
//	@Security		bearerauth
//	@Router			/v2/search [post]
func GlobalSearchObjectsHandler(s *v2service.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		req, ok := decodeSearchRequest(c)
		if !ok {
			return
		}
		offset := c.GetInt(pagination.QueryParamOffset)
		limit := c.GetInt(pagination.QueryParamLimit)
		rows, total, hasMore, warnings, err := s.GlobalSearchObjects(c.Request.Context(), req, offset, limit)
		if err != nil {
			RespondError(c, err)
			return
		}
		resp := v2model.NewListResponse(rows, total, offset, limit, hasMore, v2service.GlobalSearchNarrowHint(offset, limit))
		// Cross-space search does not compute an exact total when clipped.
		if hasMore {
			resp.Message = "at least " + resp.Message
		}
		resp.Warnings = warnings
		c.JSON(http.StatusOK, resp)
	}
}
