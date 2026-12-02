package v2handler

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/anyproto/anytype-heart/core/api/pagination"
	v2model "github.com/anyproto/anytype-heart/core/api/v2/model"
	v2service "github.com/anyproto/anytype-heart/core/api/v2/service"
)

// storeListResponse is the list envelope of a store read of one space: the
// rows, plus the warning that the space is still loading on this device,
// since such a read answers from what is indexed so far and never waits.
func storeListResponse[T any](c *gin.Context, s *v2service.Service, rows []T, total, offset, limit int, hasMore bool, narrowHint string) v2model.ListResponse[T] {
	resp := v2model.NewListResponse(rows, total, offset, limit, hasMore, narrowHint)
	resp.Warnings = s.LoadingSpaceWarnings(c.Request.Context(), c.Param("space_id"))
	return resp
}

// ListSpacesHandler lists the live spaces granted to the API key.
//
//	@Summary		List spaces
//	@Description	The Anytype app calls a space a channel: a channel the user names is a space here, not a chat. Returns the live spaces this API key can access, including one still loading; deleted, left or still-joining ones do not appear. has_not_granted_spaces is true when the key's grant excludes other live spaces: if one is missing, ask the user to grant access. total counts accessible spaces only.
//	@Id				list_spaces
//	@Tags			Spaces
//	@Produce		json
//	@Param			ids		query		string						false	"compact (default) is the short space reference; full is the whole <cid>.<replicationKey> id, and the spelling to store outside this API"
//	@Param			offset	query		int							false	"Items to skip"		default(0)
//	@Param			limit	query		int							false	"Items to return"	default(25)
//	@Success		200		{object}	v2model.ListSpacesResponse	"Granted space rows and whether other live spaces require access"
//	@Security		bearerauth
//	@Router			/v2/spaces [get]
func ListSpacesHandler(s *v2service.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		offset := c.GetInt(pagination.QueryParamOffset)
		limit := c.GetInt(pagination.QueryParamLimit)
		rows, total, hasMore, hasNotGrantedSpaces, err := s.ListSpaces(c.Request.Context(), offset, limit)
		if err != nil {
			RespondError(c, err)
			return
		}
		c.JSON(http.StatusOK, v2model.ListSpacesResponse{
			ListResponse:        v2model.NewListResponse(rows, total, offset, limit, hasMore, "request the next offset"),
			HasNotGrantedSpaces: hasNotGrantedSpaces,
		})
	}
}

// ListMembersHandler lists space members as minimal rows
//
//	@Summary	List members
//	@Id			list_members
//	@Tags		Members
//	@Produce	json
//	@Param		space_id	path		string									true	"Space id, from GET /v2/spaces"
//	@Param		offset		query		int										false	"Items to skip"		default(0)
//	@Param		limit		query		int										false	"Items to return"	default(25)
//	@Success	200			{object}	v2model.ListResponse[v2model.MemberRow]	"Minimal member rows"
//	@Failure	404			{object}	v2model.Error							"Space not found or unavailable"
//	@Security	bearerauth
//	@Router		/v2/spaces/{space_id}/members [get]
func ListMembersHandler(s *v2service.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		offset := c.GetInt(pagination.QueryParamOffset)
		limit := c.GetInt(pagination.QueryParamLimit)
		rows, total, hasMore, err := s.ListMembers(c.Request.Context(), c.Param("space_id"), offset, limit)
		if err != nil {
			RespondError(c, err)
			return
		}
		c.JSON(http.StatusOK, storeListResponse(c, s, rows, total, offset, limit, hasMore,
			"request the next offset"))
	}
}

// GetMemberMeHandler returns the caller's own member row
//
//	@Summary		Get the current member
//	@Description	The identity is taken from the account this API runs against; there is no member id to send.
//	@Id				get_member_me
//	@Tags			Members
//	@Produce		json
//	@Param			space_id	path		string				true	"Space id, from GET /v2/spaces"
//	@Success		200			{object}	v2model.MemberRow	"The caller's member row"
//	@Failure		404			{object}	v2model.Error		"Space not found, or no account identity"
//	@Security		bearerauth
//	@Router			/v2/spaces/{space_id}/members/me [get]
func GetMemberMeHandler(s *v2service.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		row, err := s.GetMemberMe(c.Request.Context(), c.Param("space_id"))
		if err != nil {
			RespondError(c, err)
			return
		}
		c.JSON(http.StatusOK, row)
	}
}

// ListTypesHandler lists type keys and names
//
//	@Summary	List types
//	@Id			list_types
//	@Tags		Types
//	@Produce	json
//	@Param		space_id	path		string									true	"Space id, from GET /v2/spaces"
//	@Param		offset		query		int										false	"Items to skip"		default(0)
//	@Param		limit		query		int										false	"Items to return"	default(25)
//	@Success	200			{object}	v2model.ListResponse[v2model.TypeRow]	"Type rows"
//	@Failure	404			{object}	v2model.Error							"Space not found or unavailable"
//	@Security	bearerauth
//	@Router		/v2/spaces/{space_id}/types [get]
func ListTypesHandler(s *v2service.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		offset := c.GetInt(pagination.QueryParamOffset)
		limit := c.GetInt(pagination.QueryParamLimit)
		rows, total, hasMore, err := s.ListTypes(c.Request.Context(), c.Param("space_id"), offset, limit)
		if err != nil {
			RespondError(c, err)
			return
		}
		c.JSON(http.StatusOK, storeListResponse(c, s, rows, total, offset, limit, hasMore,
			"request the next offset"))
	}
}

// GetTypeHandler reads one type as its AnyBlock document
//
//	@Summary	Get a type
//	@Id			get_type
//	@Tags		Types
//	@Produce	json
//	@Param		space_id	path		string			true	"Space id, from GET /v2/spaces"
//	@Param		type		path		string			true	"Type key, from GET /v2/spaces/{space_id}/types"
//	@Param		ids			query		string			false	"compact (default) is the edit shape, with short labels for minted view and block ids; full is the export shape, with full ids"
//	@Success	200			{object}	map[string]any	"The kind:objectType AnyBlock document + etag"
//	@Failure	404			{object}	v2model.Error	"Type not found"
//	@Security	bearerauth
//	@Router		/v2/spaces/{space_id}/types/{type} [get]
func GetTypeHandler(s *v2service.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		body, etag, err := s.GetType(c.Request.Context(), c.Param("space_id"), c.Param("type"),
			v2service.ObjectQuery{Ids: c.Query("ids")})
		if err != nil {
			RespondError(c, err)
			return
		}
		c.Header("ETag", v2service.QuoteEtag(etag))
		c.Data(http.StatusOK, "application/json", body)
	}
}

// ListPropertiesHandler lists properties as key/name/format rows
//
//	@Summary	List properties
//	@Id			list_properties
//	@Tags		Properties
//	@Produce	json
//	@Param		space_id	path		string										true	"Space id, from GET /v2/spaces"
//	@Param		offset		query		int											false	"Items to skip"		default(0)
//	@Param		limit		query		int											false	"Items to return"	default(25)
//	@Success	200			{object}	v2model.ListResponse[v2model.PropertyRow]	"Property rows"
//	@Failure	404			{object}	v2model.Error								"Space not found or unavailable"
//	@Security	bearerauth
//	@Router		/v2/spaces/{space_id}/properties [get]
func ListPropertiesHandler(s *v2service.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		offset := c.GetInt(pagination.QueryParamOffset)
		limit := c.GetInt(pagination.QueryParamLimit)
		rows, total, hasMore, err := s.ListProperties(c.Request.Context(), c.Param("space_id"), offset, limit)
		if err != nil {
			RespondError(c, err)
			return
		}
		c.JSON(http.StatusOK, storeListResponse(c, s, rows, total, offset, limit, hasMore,
			"request the next offset"))
	}
}

// ListTemplatesHandler lists a space's templates
//
//	@Summary		List templates
//	@Description	`type` narrows the list to the templates of one type. Each row's id is what a create passes in `template`, and `default` marks the one a create of that type without a body or template starts from.
//	@Id				list_templates
//	@Tags			Templates
//	@Produce		json
//	@Param			space_id	path		string										true	"Space id, from GET /v2/spaces"
//	@Param			type		query		string										false	"Type key: list only the templates that start an object of this type"
//	@Param			offset		query		int											false	"Items to skip"		default(0)
//	@Param			limit		query		int											false	"Items to return"	default(25)
//	@Success		200			{object}	v2model.ListResponse[v2model.TemplateRow]	"Template rows"
//	@Failure		400			{object}	v2model.Error								"Unknown type key"
//	@Failure		404			{object}	v2model.Error								"Space not found or unavailable"
//	@Security		bearerauth
//	@Router			/v2/spaces/{space_id}/templates [get]
func ListTemplatesHandler(s *v2service.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		offset := c.GetInt(pagination.QueryParamOffset)
		limit := c.GetInt(pagination.QueryParamLimit)
		rows, total, hasMore, err := s.ListTemplates(c.Request.Context(), c.Param("space_id"), c.Query("type"), offset, limit)
		if err != nil {
			RespondError(c, err)
			return
		}
		c.JSON(http.StatusOK, storeListResponse(c, s, rows, total, offset, limit, hasMore,
			"narrow with type= or request the next offset"))
	}
}

// ListPropertyOptionsHandler lists option names of one property
//
//	@Summary	List property options
//	@Id			list_property_options
//	@Tags		Properties
//	@Produce	json
//	@Param		space_id	path		string									true	"Space id, from GET /v2/spaces"
//	@Param		key			path		string									true	"Property key, from GET /v2/spaces/{space_id}/properties"
//	@Param		prefix		query		string									false	"Case-insensitive name prefix filter"
//	@Param		offset		query		int										false	"Items to skip"		default(0)
//	@Param		limit		query		int										false	"Items to return"	default(25)
//	@Success	200			{object}	v2model.ListResponse[v2model.OptionRow]	"Option rows"
//	@Failure	404			{object}	v2model.Error							"Property not found"
//	@Security	bearerauth
//	@Router		/v2/spaces/{space_id}/properties/{key}/options [get]
func ListPropertyOptionsHandler(s *v2service.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		offset := c.GetInt(pagination.QueryParamOffset)
		limit := c.GetInt(pagination.QueryParamLimit)
		rows, total, hasMore, err := s.ListPropertyOptions(c.Request.Context(), c.Param("space_id"), c.Param("key"), c.Query("prefix"), offset, limit)
		if err != nil {
			RespondError(c, err)
			return
		}
		c.JSON(http.StatusOK, storeListResponse(c, s, rows, total, offset, limit, hasMore,
			"narrow with prefix= or request the next offset"))
	}
}
