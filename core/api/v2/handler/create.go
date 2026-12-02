package v2handler

// create.go holds the create/update handlers. All
// POST routes run behind the C8 idempotency middleware; every mutation
// honors ?dry_run=true (C9) via the context flag the dry-run middleware
// sets.

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/gin-gonic/gin"

	v2model "github.com/anyproto/anytype-heart/core/api/v2/model"
	v2service "github.com/anyproto/anytype-heart/core/api/v2/service"
)

// v2DryRunContextKey mirrors the key the server's ensureDryRun middleware
// sets (C9); the handler package cannot import server (import cycle).
const v2DryRunContextKey = "dry_run"

// isV2DryRun reports whether the request asked for a dry run.
func isV2DryRun(c *gin.Context) bool {
	return c.GetBool(v2DryRunContextKey)
}

// v2CreateMissingOptionsContextKey mirrors the key the server's
// ensureCreateMissingOptions middleware sets.
const v2CreateMissingOptionsContextKey = "create_missing_options"

// mayCreateMissingOptions reports whether this request consented to minting select
// options for names that match nothing (A2). Absent means no.
func mayCreateMissingOptions(c *gin.Context) bool {
	return c.GetBool(v2CreateMissingOptionsContextKey)
}

// maxV2CreateBodySize bounds create request bodies (matches /v2/validate).
const maxV2CreateBodySize = 10 << 20 // 10 MiB

// maxV2StructuredBodySize caps the five typed JSON bodies (property
// create/update, set, collection, file-by-URL): each is a small descriptor,
// nothing like the 10 MiB document channel. Before these routes went through
// decodeStrictJSONBody they bound with ShouldBindJSON — unknown fields
// silently dropped while GET /v2/schemas advertises
// additionalProperties:false for exactly these kinds — and read UNBOUNDED
// bodies whenever no Idempotency-Key engaged the middleware cap (surface
// review M6).
const maxV2StructuredBodySize = 1 << 20 // 1 MiB

// maxV2UploadFilenameBytes bounds the multipart part's filename, which is
// staged as a real file on disk. 255 is the single-component limit on every
// filesystem heart ships against, so anything longer cannot be created and
// used to surface as a 500.
const maxV2UploadFilenameBytes = 255

// readV2Body reads a bounded request body; a nil return means the error
// response was already written.
func readV2Body(c *gin.Context) []byte {
	body, err := io.ReadAll(io.LimitReader(c.Request.Body, maxV2CreateBodySize+1))
	if err != nil {
		RespondError(c, v2model.ValidationFailed("read request body: "+err.Error()))
		return nil
	}
	if len(body) > maxV2CreateBodySize {
		RespondError(c, v2model.RequestTooLarge("request body exceeds the 10 MiB limit"))
		return nil
	}
	return body
}

// respondV2Create writes a create/update result: 201 on a real create, 200
// on dry runs and updates, with the ETag header when known.
func respondV2Create(c *gin.Context, result *v2model.CreateResult, createdStatus int) {
	if result.Etag != "" {
		c.Header("ETag", v2service.QuoteEtag(result.Etag))
	}
	status := createdStatus
	if result.DryRun {
		status = http.StatusOK
	}
	c.JSON(status, result)
}

// CreateObjectHandler creates an object from an AnyBlock document or the shortcut
//
//	@Summary		Create an object
//	@Description	Send an AnyBlock document or the shortcut {type, name, icon, properties, markdown, layout_width_percent}. Members such as `blocks` select the document form. `template` picks a template; omitted, the type's `default_template` applies unless you send a body. New select options require `create_missing_options=true`. Give it a body worth opening: sections under headings, with lists.
//	@Id				create_object
//	@Tags			Objects
//	@Accept			json
//	@Produce		json
//	@Param			space_id				path		string					true	"Space id, from GET /v2/spaces"
//	@Param			dry_run					query		bool					false	"Validate and report without committing"
//	@Param			create_missing_options	query		bool					false	"Create select options for names the property does not hold yet (default false: an unmatched name is refused)"
//	@Param			body					body		object					true	"The shortcut body, or an AnyBlock object document"
//	@Success		201						{object}	v2model.CreateResult	"Created object id + etag"
//	@Failure		400						{object}	v2model.Error			"Validation or reference failure"
//	@Security		bearerauth
//	@Router			/v2/spaces/{space_id}/objects [post]
func CreateObjectHandler(s *v2service.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		body := readV2Body(c)
		if body == nil {
			return
		}
		result, err := s.CreateObject(c.Request.Context(), c.Param("space_id"), body, isV2DryRun(c), mayCreateMissingOptions(c))
		if err != nil {
			RespondError(c, err)
			return
		}
		respondV2Create(c, result, http.StatusCreated)
	}
}

// CreateTemplateHandler creates a template from an AnyBlock document
//
//	@Summary		Create a template
//	@Description	`template_for` names the type key this template starts an object of.
//	@Id				create_template
//	@Tags			Templates
//	@Accept			json
//	@Produce		json
//	@Param			space_id				path		string					true	"Space id, from GET /v2/spaces"
//	@Param			dry_run					query		bool					false	"Validate and report without committing"
//	@Param			create_missing_options	query		bool					false	"Create select options for names the property does not hold yet (default false: an unmatched name is refused)"
//	@Param			body					body		object					true	"AnyBlock template document"
//	@Success		201						{object}	v2model.CreateResult	"Created template id"
//	@Failure		400						{object}	v2model.Error			"Validation or reference failure"
//	@Security		bearerauth
//	@Router			/v2/spaces/{space_id}/templates [post]
func CreateTemplateHandler(s *v2service.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		body := readV2Body(c)
		if body == nil {
			return
		}
		result, err := s.CreateTemplate(c.Request.Context(), c.Param("space_id"), body, isV2DryRun(c), mayCreateMissingOptions(c))
		if err != nil {
			RespondError(c, err)
			return
		}
		respondV2Create(c, result, http.StatusCreated)
	}
}

// CreateTypeHandler creates a type from a kind:"object_type" document
//
//	@Summary		Create a type
//	@Description	A `property_definitions` entry naming an unknown property creates it, with the options it lists. The body is the flat type body or an AnyBlock document with kind "object_type" (`kind` or `type_settings` picks it). A type's own views are where its objects are browsed: add a kanban grouped by its status and a table of its useful fields with update_type insert_view.
//	@Id				create_type
//	@Tags			Types
//	@Accept			json
//	@Produce		json
//	@Param			space_id				path		string					true	"Space id, from GET /v2/spaces"
//	@Param			dry_run					query		bool					false	"Validate and report without committing"
//	@Param			create_missing_options	query		bool					false	"Create options for names an existing select property lacks (default false: refused; a new property's declared options need no flag)"
//	@Param			body					body		object					true	"The flat type body, or the type as an AnyBlock document"
//	@Success		201						{object}	v2model.CreateResult	"Created type id + key"
//	@Failure		400						{object}	v2model.Error			"Validation failure"
//	@Security		bearerauth
//	@Router			/v2/spaces/{space_id}/types [post]
func CreateTypeHandler(s *v2service.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		body := readV2Body(c)
		if body == nil {
			return
		}
		result, err := s.CreateType(c.Request.Context(), c.Param("space_id"), body, isV2DryRun(c), mayCreateMissingOptions(c))
		if err != nil {
			RespondError(c, err)
			return
		}
		respondV2Create(c, result, http.StatusCreated)
	}
}

// UpdateTypeHandler updates a type (type-document semantics)
//
//	@Summary		Update a type
//	@Description	Takes an ops envelope or the type body. Ops add, remove and reorder one property at a time; a removal also drops its column from the views, except any view that groups, covers, sorts or filters by it. In the body, `property_definitions` replaces the whole field list rather than adding to it, and names under `removed` whatever that detached. `api_key` is create-only.
//	@Param			If-Match	header	string	false	"The etag the type must still carry"
//	@Id				update_type
//	@Tags			Types
//	@Accept			json
//	@Produce		json
//	@Param			space_id				path		string					true	"Space id, from GET /v2/spaces"
//	@Param			type					path		string					true	"Type key, from GET /v2/spaces/{space_id}/types"
//	@Param			dry_run					query		bool					false	"Validate and report without committing"
//	@Param			create_missing_options	query		bool					false	"Create options for names an existing select property lacks (default false: refused; a new property's declared options need no flag)"
//	@Param			body					body		object					true	"The fields of the type to change, or an ops envelope"
//	@Success		200						{object}	v2model.CreateResult	"Updated type"
//	@Failure		404						{object}	v2model.Error			"Type not found"
//	@Security		bearerauth
//	@Router			/v2/spaces/{space_id}/types/{type} [patch]
func UpdateTypeHandler(s *v2service.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		body := readV2Body(c)
		if body == nil {
			return
		}
		result, err := s.UpdateType(c.Request.Context(), c.Param("space_id"), c.Param("type"), c.GetHeader("If-Match"), body, isV2DryRun(c), mayCreateMissingOptions(c))
		if err != nil {
			RespondError(c, err)
			return
		}
		respondV2Create(c, result, http.StatusOK)
	}
}

// DeleteTypeHandler archives a type
//
//	@Summary	Delete a type
//	@Id			delete_type
//	@Tags		Types
//	@Produce	json
//	@Param		space_id	path		string					true	"Space id, from GET /v2/spaces"
//	@Param		type		path		string					true	"Type key, from GET /v2/spaces/{space_id}/types"
//	@Param		dry_run		query		bool					false	"Validate and report without committing"
//	@Success	200			{object}	v2model.CreateResult	"Archived type"
//	@Failure	404			{object}	v2model.Error			"No live type with this key. A type that is already deleted is a 404 too, not a second delete."
//	@Security	bearerauth
//	@Router		/v2/spaces/{space_id}/types/{type} [delete]
func DeleteTypeHandler(s *v2service.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		result, err := s.DeleteType(c.Request.Context(), c.Param("space_id"), c.Param("type"), isV2DryRun(c))
		if err != nil {
			RespondError(c, err)
			return
		}
		respondV2Create(c, result, http.StatusOK)
	}
}

// CreatePropertyHandler creates a property
//
//	@Summary		Create a property
//	@Description	Names are not identities: without an explicit key, a name a visible property already carries is refused. Supply a different available key to create another property with that name; the response carries a warning.
//	@Id				create_property
//	@Tags			Properties
//	@Accept			json
//	@Produce		json
//	@Param			space_id	path		string					true	"Space id, from GET /v2/spaces"
//	@Param			dry_run		query		bool					false	"Validate and report without committing"
//	@Param			body		body		object					true	"Property to create"
//	@Success		201			{object}	v2model.CreateResult	"Created property id + key"
//	@Failure		400			{object}	v2model.Error			"Validation failure"
//	@Failure		413			{object}	v2model.Error			"Request body exceeds the 1 MiB cap"
//	@Security		bearerauth
//	@Router			/v2/spaces/{space_id}/properties [post]
func CreatePropertyHandler(s *v2service.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req v2model.CreatePropertyRequest
		if !decodeStrictJSONBody(c, &req,
			v2model.Hintf("the property body is {key?, name, format, options?} — %s for the schema", v2model.RefGetSchema("property")),
			maxV2StructuredBodySize, "property") {
			return
		}
		result, err := s.CreateProperty(c.Request.Context(), c.Param("space_id"), req, isV2DryRun(c))
		if err != nil {
			RespondError(c, err)
			return
		}
		respondV2Create(c, result, http.StatusCreated)
	}
}

// UpdatePropertyHandler updates a property
//
//	@Summary		Update a property
//	@Description	Only the display name can change. The key is the property's identity, and its format is fixed once it exists.
//	@Id				update_property
//	@Tags			Properties
//	@Accept			json
//	@Produce		json
//	@Param			space_id	path		string					true	"Space id, from GET /v2/spaces"
//	@Param			key			path		string					true	"Property key, from GET /v2/spaces/{space_id}/properties"
//	@Param			body		body		object					true	"The new display name"
//	@Param			dry_run		query		bool					false	"Validate and report without committing"
//	@Success		200			{object}	v2model.CreateResult	"Updated property"
//	@Failure		400			{object}	v2model.Error			"Validation failure"
//	@Failure		404			{object}	v2model.Error			"Property not found"
//	@Failure		413			{object}	v2model.Error			"Request body exceeds the 1 MiB cap"
//	@Security		bearerauth
//	@Router			/v2/spaces/{space_id}/properties/{key} [patch]
func UpdatePropertyHandler(s *v2service.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req v2model.UpdatePropertyRequest
		if !decodeStrictJSONBody(c, &req,
			v2model.Plain("the property patch takes name — the key is identity and cannot change"),
			maxV2StructuredBodySize, "property") {
			return
		}
		result, err := s.UpdateProperty(c.Request.Context(), c.Param("space_id"), c.Param("key"), req, isV2DryRun(c))
		if err != nil {
			RespondError(c, err)
			return
		}
		respondV2Create(c, result, http.StatusOK)
	}
}

// DeletePropertyHandler archives a property
//
//	@Summary	Delete a property
//	@Id			delete_property
//	@Tags		Properties
//	@Produce	json
//	@Param		space_id	path		string					true	"Space id, from GET /v2/spaces"
//	@Param		key			path		string					true	"Property key, from GET /v2/spaces/{space_id}/properties"
//	@Param		dry_run		query		bool					false	"Validate and report without committing"
//	@Success	200			{object}	v2model.CreateResult	"Archived property"
//	@Failure	404			{object}	v2model.Error			"No live property with this key. A property that is already deleted is a 404 too, not a second delete."
//	@Security	bearerauth
//	@Router		/v2/spaces/{space_id}/properties/{key} [delete]
func DeletePropertyHandler(s *v2service.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		result, err := s.DeleteProperty(c.Request.Context(), c.Param("space_id"), c.Param("key"), isV2DryRun(c))
		if err != nil {
			RespondError(c, err)
			return
		}
		respondV2Create(c, result, http.StatusOK)
	}
}

// CreateQueryHandler creates a query with its views in one change set
//
//	@Summary		Create a query
//	@Description	Filter and sort property keys are checked against the type the query runs over; a key that type does not carry is refused.
//	@Id				create_query
//	@Tags			Lists
//	@Accept			json
//	@Produce		json
//	@Param			space_id				path		string					true	"Space id, from GET /v2/spaces"
//	@Param			dry_run					query		bool					false	"Validate and report without committing"
//	@Param			create_missing_options	query		bool					false	"Create select options for names the property does not hold yet (default false: an unmatched name is refused)"
//	@Param			body					body		object					true	"Query to create"
//	@Success		201						{object}	v2model.CreateResult	"Created query id"
//	@Failure		400						{object}	v2model.Error			"Validation or reference failure"
//	@Failure		413						{object}	v2model.Error			"Request body exceeds the 1 MiB cap"
//	@Security		bearerauth
//	@Router			/v2/spaces/{space_id}/queries [post]
func CreateQueryHandler(s *v2service.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req v2model.CreateQueryRequest
		if !decodeStrictJSONBody(c, &req,
			v2model.Hintf("the query body is {name, type, filter?/filters?, sorts?, views?} — %s for the schema", v2model.RefGetSchema("query")),
			maxV2StructuredBodySize, "query") {
			return
		}
		result, err := s.CreateQuery(c.Request.Context(), c.Param("space_id"), req, isV2DryRun(c), mayCreateMissingOptions(c))
		if err != nil {
			RespondError(c, err)
			return
		}
		respondV2Create(c, result, http.StatusCreated)
	}
}

// CreateCollectionHandler creates a collection
//
//	@Summary		Create a collection
//	@Description	Item ids are checked against the space; an id that does not resolve there is refused rather than dropped.
//	@Id				create_collection
//	@Tags			Lists
//	@Accept			json
//	@Produce		json
//	@Param			space_id	path		string					true	"Space id, from GET /v2/spaces"
//	@Param			dry_run		query		bool					false	"Validate and report without committing"
//	@Param			body		body		object					true	"Collection to create"
//	@Success		201			{object}	v2model.CreateResult	"Created collection id"
//	@Failure		400			{object}	v2model.Error			"Validation or reference failure"
//	@Failure		413			{object}	v2model.Error			"Request body exceeds the 1 MiB cap"
//	@Security		bearerauth
//	@Router			/v2/spaces/{space_id}/collections [post]
func CreateCollectionHandler(s *v2service.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req v2model.CreateCollectionRequest
		if !decodeStrictJSONBody(c, &req,
			v2model.Hintf("the collection body is {name, items?} — %s for the schema", v2model.RefGetSchema("collection")),
			maxV2StructuredBodySize, "collection") {
			return
		}
		result, err := s.CreateCollection(c.Request.Context(), c.Param("space_id"), req, isV2DryRun(c))
		if err != nil {
			RespondError(c, err)
			return
		}
		respondV2Create(c, result, http.StatusCreated)
	}
}

// UploadFileHandler uploads a file (multipart or URL)
//
//	@Summary		Upload a file
//	@Description	Send multipart/form-data field `file` or JSON {"url":…}. Failed or refused fetches return 400 at /url. Only server faults return 500. Use the returned id in file and image blocks and icon_image. `storage` includes this file in the space's quota. With over_limit=true, backup waits for room. Multipart dry runs check fit before upload.
//	@Id				upload_file
//	@Tags			Files
//	@Accept			multipart/form-data,json
//	@Produce		json
//	@Param			space_id	path		string						true	"Space id, from GET /v2/spaces"
//	@Param			dry_run		query		bool						false	"Validate and report without committing"
//	@Param			file		formData	file						false	"File bytes for the multipart form"
//	@Param			request		body		v2model.UploadFileRequest	false	"URL source for the JSON form"
//	@Success		201			{object}	v2model.FileUploadResult	"Created file object id"
//	@Failure		400			{object}	v2model.Error				"Validation failure, or a source URL that did not yield the file"
//	@Failure		413			{object}	v2model.Error				"JSON request body exceeds the 1 MiB cap"
//	@Security		bearerauth
//	@Router			/v2/spaces/{space_id}/files [post]
func UploadFileHandler(s *v2service.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		spaceId := c.Param("space_id")
		dryRun := isV2DryRun(c)

		if strings.HasPrefix(c.ContentType(), "multipart/") {
			localPath, cleanup, ok := stageV2Upload(c)
			if !ok {
				return
			}
			defer cleanup()
			// the multipart form carries the name in the part's filename,
			// which stageV2Upload already put on the staged path
			result, err := s.UploadFile(c.Request.Context(), spaceId, localPath, "", "", dryRun)
			if err != nil {
				RespondError(c, err)
				return
			}
			respondUpload(c, result)
			return
		}

		var req v2model.UploadFileRequest
		if !decodeStrictJSONBody(c, &req,
			v2model.Hintf("send multipart/form-data with a file field, or JSON {\"url\": …} — %s for the schema", v2model.RefGetSchema("file")),
			maxV2StructuredBodySize, "file") {
			return
		}
		result, err := s.UploadFile(c.Request.Context(), spaceId, "", req.Url, req.Name, dryRun)
		if err != nil {
			RespondError(c, err)
			return
		}
		respondUpload(c, result)
	}
}

func respondUpload(c *gin.Context, result *v2model.FileUploadResult) {
	status := http.StatusCreated
	if result.DryRun {
		status = http.StatusOK
	}
	c.JSON(status, result)
}

// stageV2Upload copies the multipart file into a private temp dir so the
// upload pipeline sees the caller-supplied filename (mirrors the v1
// handler's staging, including the path-traversal guard).
func stageV2Upload(c *gin.Context) (localPath string, cleanup func(), ok bool) {
	fileHeader, err := c.FormFile("file")
	if err != nil {
		RespondError(c, v2model.ValidationFailed("missing file field in multipart form"))
		return "", nil, false
	}
	file, err := fileHeader.Open()
	if err != nil {
		RespondError(c, v2model.ValidationFailed("read uploaded file: "+err.Error()))
		return "", nil, false
	}
	defer file.Close()

	tempDir, err := os.MkdirTemp("", "anytype-upload-")
	if err != nil {
		RespondError(c, err)
		return "", nil, false
	}
	cleanup = func() { _ = os.RemoveAll(tempDir) }

	name := filepath.Base(fileHeader.Filename)
	if name == "." || name == ".." || name == "" || strings.ContainsRune(name, 0) {
		name = "upload"
	}
	// a filename past what the filesystem takes made os.Create fail, and
	// RespondError turned that into a 500 carrying an os error string — a
	// caller-controlled input answered as a server fault. The JSON form
	// refuses an over-long name with a 400 naming the field; this is the
	// same refusal for the channel that carries the name as a filename.
	if len(name) > maxV2UploadFilenameBytes {
		RespondError(c, v2model.ValidationFailed("the file's name is too long",
			v2model.Issue{
				Path:    "file",
				Message: fmt.Sprintf("the multipart filename is %d bytes; at most %d are accepted", len(name), maxV2UploadFilenameBytes),
				Hint:    "send a shorter filename, or upload by URL with a JSON name",
			}))
		cleanup()
		return "", nil, false
	}
	tempPath := filepath.Join(tempDir, name)
	tempFile, err := os.Create(tempPath)
	if err != nil {
		cleanup()
		RespondError(c, err)
		return "", nil, false
	}
	_, err = io.Copy(tempFile, file)
	tempFile.Close()
	if err != nil {
		cleanup()
		RespondError(c, err)
		return "", nil, false
	}
	return tempPath, cleanup, true
}

// SchemaIndexHandler lists the discoverable schemas
//
//	@Summary	List schemas
//	@Id			list_schemas
//	@Tags		Schemas
//	@Produce	json
//	@Success	200	{object}	v2model.SchemaIndex	"Schema index"
//	@Security	bearerauth
//	@Router		/v2/schemas [get]
func SchemaIndexHandler(s *v2service.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.JSON(http.StatusOK, s.SchemaIndex())
	}
}

// SchemaKindHandler serves one kind's schema + worked example, or a guide's
// markdown (kind guide)
//
//	@Summary	Get a schema
//	@Id			get_schema
//	@Tags		Schemas
//	@Produce	json
//	@Param		kind	path		string				true	"Schema kind, as listed by GET /v2/schemas; guide: how to build for someone"
//	@Success	200		{object}	v2model.SchemaEntry	"Schema + example, or a guide's markdown"
//	@Failure	404		{object}	v2model.Error		"Unknown kind"
//	@Security	bearerauth
//	@Router		/v2/schemas/{kind} [get]
func SchemaKindHandler(s *v2service.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		entry, err := s.SchemaKind(c.Param("kind"))
		if err != nil {
			RespondError(c, err)
			return
		}
		c.JSON(http.StatusOK, entry)
	}
}

// SchemaOpHandler serves one PATCH op's schema + minimal example
//
//	@Summary		Get an edit operation schema
//	@Description	The example is a single op object, ready to drop into an edit request's `ops` array, not a whole request body.
//	@Id				get_op_schema
//	@Tags			Schemas
//	@Produce		json
//	@Param			op	path		string				true	"Op name: set_properties, set_layout_width, set_type, update_block, replace_subtree, insert_blocks, move_block, delete_block, replace_text, set_cell, update_view, insert_view, move_view, delete_view, add_items, remove_items"
//	@Success		200	{object}	v2model.SchemaEntry	"Schema + example"
//	@Failure		404	{object}	v2model.Error		"Unknown op"
//	@Security		bearerauth
//	@Router			/v2/schemas/ops/{op} [get]
func SchemaOpHandler(s *v2service.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		entry, err := s.SchemaOp(c.Param("op"))
		if err != nil {
			RespondError(c, err)
			return
		}
		c.JSON(http.StatusOK, entry)
	}
}
