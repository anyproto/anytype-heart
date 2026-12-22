package v2model

// model.go holds the API v2 DTOs: the C6 error contract, the C10 list
// envelope, and the read shapes.

import (
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
)

// V2 error codes (APIV2.md C6). Error text is API surface; tests assert it.
const (
	CodeValidationFailed    = "validation_failed"
	CodeVersionUnsupported  = "version_unsupported"
	CodeIdempotencyConflict = "idempotency_conflict"
	CodeEtagMismatch        = "etag_mismatch"
	CodeAmbiguousInput      = "ambiguous_input"
	CodeNotFound            = "not_found"
	CodeForbidden           = "forbidden"
	CodeNotImplemented      = "not_implemented"
	CodeInternalError       = "internal_error"
	CodeRequestTooLarge     = "request_too_large"
	CodePublicationTooLarge = "publication_too_large"
	CodePublishURLTaken     = "publish_url_taken"
	// CodeTooManyStreams is the 429 for a CONCURRENCY cap: too many
	// long-lived connections held at once. Deliberately not the shared
	// limiter's "rate_limit_exceeded" — that one means "back off and retry
	// the same request", this one means "retrying can never succeed, close
	// something" — and a client that cannot tell them apart retries forever.
	CodeTooManyStreams = "too_many_streams"
	// The space-grant codes. Messages NAME the actual grant: error-guided
	// self-correction is the v2 design language, and enumeration resistance
	// is a non-goal for a localhost single-user API.
	CodeSpaceNotGranted             = "space_not_granted"
	CodeWriteNotGranted             = "write_not_granted"
	CodeV1NotAvailableForScopedKeys = "v1_not_available_for_scoped_keys"
	// CodeWriteGrantRequired is the 403 for a write into a shared space
	// that is read-only for the account until it has a write grant: every
	// key is read-only for that space meanwhile. Distinct from
	// write_not_granted, which is about the key and is settled by another key.
	CodeWriteGrantRequired = "grant_required"
	// Permanent object deletion is limited to objects the calling API key
	// created, and the message names what IS recorded so the repair is
	// discoverable.
	CodeNotCreatedByThisKey = "not_created_by_this_key"
	// CodeObjectArchived is the 409 for an edit of an object in the Bin: the
	// state is the conflict, and restoring the object resolves it.
	CodeObjectArchived = "object_archived"
	// CodeFileInUse is the 409 for a permanent delete of a file other
	// objects still use: removing the uses resolves it.
	CodeFileInUse = "file_in_use"
	// CodeObjectDeleted is the 410 for a route addressing an object that was
	// deleted for good. Not a 404: a 404 says the id is wrong and invites a
	// lookup, which for a deleted object can only find a different one.
	CodeObjectDeleted = "object_deleted"
	// CodeSpaceLoading is the 503 for a request that needs a space this
	// device is still loading: the wait was bounded and the bound passed.
	// Temporary — the response carries Retry-After, and the same request
	// succeeds once the load ends.
	CodeSpaceLoading = "space_loading"
)

// SpaceLoadingRetryAfterSeconds is the Retry-After of a space_loading 503.
const SpaceLoadingRetryAfterSeconds = 5

// Issue is one path-addressed problem (C6): path into the request
// document or the query-parameter name, a message naming allowed values,
// and an optional repair hint. SeeAlso is the hint's operations as data
// (ref.go): every route the hint spells is one entry, rendered by Ref.String,
// so a caller without routes re-spells the hint by lookup instead of
// inference.
type Issue struct {
	Path    string `json:"path,omitempty"`
	Message string `json:"message"`
	Hint    string `json:"hint,omitempty"`
	// The operations the hint names, as data: each renders in the hint as its method and path with params substituted and `?k=v` query sorted by key, so a caller with tools instead of routes can find and replace it by op.
	SeeAlso []Ref `json:"see_also,omitempty"`
}

// Error is the C6 error envelope, returned by every v2 endpoint.
//
// Issues carries no omitempty and NewError never leaves it nil, so `issues`
// is present on every v2 error — empty when the refusal has no path to
// address. A field whose PRESENCE is conditional is a branch, and the
// documented consumer form, err.issues.map(...), is the one that throws on
// the absent case (§8.53). The shared authentication, key-scope and
// rate-limit refusals are a different envelope entirely (§8.9) and are
// unaffected.
type Error struct {
	Status  int     `json:"status"`
	Code    string  `json:"code"`
	Message string  `json:"message"`
	Issues  []Issue `json:"issues"`
	// RetryAfterSeconds, when above zero, is sent as the Retry-After header
	// where the error becomes bytes. It is not part of the body.
	RetryAfterSeconds int `json:"-"`
}

func (e *Error) Error() string {
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// MarshalJSON keeps `issues` an ARRAY even on a value this package did not
// build. NewError materializes the empty slice, but Issues is exported and
// Error is a plain struct, so one `&Error{Status: …}` literal in a future
// handler would emit `issues: null` — the same crash as the absence this
// replaced, wearing a different hat. The invariant belongs to the type, the
// way ListResponse.Data already does it (pagination.PaginatedResponse).
func (e Error) MarshalJSON() ([]byte, error) {
	type alias Error
	if e.Issues == nil {
		e.Issues = []Issue{}
	}
	return json.Marshal(alias(e))
}

// NewError builds a C6 error. It materializes the empty slice so a value
// read back in Go is never nil either; MarshalJSON is what guarantees the
// wire shape.
func NewError(status int, code, message string, issues ...Issue) *Error {
	if issues == nil {
		issues = []Issue{}
	}
	return &Error{Status: status, Code: code, Message: message, Issues: issues}
}

// AmbiguousInput is the 400 for illegal parameter combinations (C6),
// naming the conflicting params.
func AmbiguousInput(message string, issues ...Issue) *Error {
	return NewError(http.StatusBadRequest, CodeAmbiguousInput, message, issues...)
}

// ValidationFailed is the 400 for malformed parameters or bodies.
func ValidationFailed(message string, issues ...Issue) *Error {
	return NewError(http.StatusBadRequest, CodeValidationFailed, message, issues...)
}

// NotFound is the 404 for missing resources. The issues ARGUMENT is optional
// (the array itself is always on the wire, §8.53) — a 404 that has a repair
// loop to describe (which read actually lists the thing the caller could not
// find) carries it C6-shaped rather than in prose.
func NotFound(message string, issues ...Issue) *Error {
	return NewError(http.StatusNotFound, CodeNotFound, message, issues...)
}

// SpaceNotGranted is the 403 for a request outside the key's space grant —
// a space the grant does not cover, or a no-space route scoped keys cannot
// use. The message must name the actual grant.
func SpaceNotGranted(message string) *Error {
	return NewError(http.StatusForbidden, CodeSpaceNotGranted, message)
}

// SpaceLoading is the 503 for a write or a live-object read into a space
// that did not finish loading on this device within the bounded wait.
func SpaceLoading(spaceId string) *Error {
	e := NewError(http.StatusServiceUnavailable, CodeSpaceLoading,
		fmt.Sprintf("space %q is still loading on this device", spaceId),
		Issue{Path: "space_id", Message: "the space is not loaded yet; nothing was read or written", Hint: "retry the same request after the Retry-After delay"})
	e.RetryAfterSeconds = SpaceLoadingRetryAfterSeconds
	return e
}

// WriteNotGranted is the 403 for a write-classified route reached with a
// read-only grant.
func WriteNotGranted(message string) *Error {
	return NewError(http.StatusForbidden, CodeWriteNotGranted, message)
}

// WriteGrantRequiredMessage is the message of the grant_required 403, the
// same on both API versions: it says what the space is and why the write
// was refused, in the words of the protection it is part of.
const WriteGrantRequiredMessage = "write grant required: this shared space is read-only for your account until it has a write grant"

// WriteGrantRequired is the 403 for a write into a shared space that is
// read-only for the account until it has a write grant. The key is not at
// fault and no other key helps: reads keep working, and the same write goes
// through once the account has the grant.
func WriteGrantRequired(spaceId string) *Error {
	return NewError(http.StatusForbidden, CodeWriteGrantRequired, WriteGrantRequiredMessage,
		Issue{Path: "space_id", Message: fmt.Sprintf("space %q is shared with your account, which has no write grant: every API key is read-only for it meanwhile", spaceId),
			Hint: "reads of the space keep working; send the same write again once the account has a write grant"})
}

// V1NotAvailableForScopedKeys is the 403 a granted key gets on every /v1
// route: the grant can only be honored on /v2 (a legacy nil-grant key is
// served on /v1 unchanged).
func V1NotAvailableForScopedKeys(message string) *Error {
	return NewError(http.StatusForbidden, CodeV1NotAvailableForScopedKeys, message)
}

// NotCreatedByThisKey is the 403 for a permanent object DELETE outside the
// calling key's own output. Not a scope failure: the
// WWW-Authenticate insufficient_scope channel is deliberately NOT used.
func NotCreatedByThisKey(message string, issues ...Issue) *Error {
	return NewError(http.StatusForbidden, CodeNotCreatedByThisKey, message, issues...)
}

// ObjectArchived is the 409 for an edit of an object in the Bin. Archived
// objects carry every edit restriction, so without this the edit met a
// restriction 403 saying the refusal was permanent — false, and the one
// repair, restoring the object, went unnamed. restorable says whether the
// restore op takes this object; types and properties are restored in the
// app, and naming an op that refuses them sent callers in a loop.
func ObjectArchived(spaceId, objectId string, restorable, dryRun bool) *Error {
	issue := Issue{Path: "object_id", Message: "the object is archived"}
	if restorable {
		// a preview's restore carries dry_run itself, so following it from a
		// dry run restores nothing
		restore := RefRestoreObject(spaceId, objectId)
		if dryRun {
			restore = restore.With("dry_run", "true")
		}
		issue = issue.Hintf("restore it with %s, then resend this request", restore)
	} else {
		issue = issue.WithHint(Plain("restore it from the Bin in the Anytype app, then resend this request"))
	}
	return NewError(http.StatusConflict, CodeObjectArchived,
		fmt.Sprintf("object %q is in the Bin and cannot be edited until it is restored", objectId), issue)
}

// ObjectDeleted is the 410 for a route addressing an object that was deleted
// for good (APIV2_OBJECT_DELETE.md §0.1). It carries no issue and no hint:
// nothing restores the object, and a hint to search would steer an agent to
// some other object. The message still says what to do, because callers are
// told every error does.
func ObjectDeleted(spaceId, objectId string) *Error {
	return NewError(http.StatusGone, CodeObjectDeleted,
		fmt.Sprintf("object %q in space %q was deleted permanently and cannot be restored; drop references to it", objectId, spaceId))
}

// RequestTooLarge is the 413 for an oversized request body (C3).
func RequestTooLarge(message string) *Error {
	return NewError(http.StatusRequestEntityTooLarge, CodeRequestTooLarge, message)
}

// EtagMismatch is the 409 for a stale If-Match (C7), carrying the current
// etag so the agent can re-read and retry.
func EtagMismatch(currentEtag string) *Error {
	return NewError(http.StatusConflict, CodeEtagMismatch,
		fmt.Sprintf("the object changed since the etag in If-Match was read — current etag is %q; re-read the object and retry", currentEtag))
}

// VersionUnsupported is the 400 for a document produced by a newer format
// version (C6: surfaces SPEC §10's wording, naming both versions).
func VersionUnsupported(documentVersion, supportedVersion string) *Error {
	return NewError(http.StatusBadRequest, CodeVersionUnsupported,
		fmt.Sprintf("the document was produced by a newer version of the AnyBlock format: document formatVersion %s is newer than the supported formatVersion %s", documentVersion, supportedVersion))
}

// ListResponse is the C10 paginated list envelope: default limit 25,
// has_more, and a steering message when the result is truncated. Warnings
// carry warning-grade C6 issues (C11 — e.g. an ignored date preset
// on search, or spaces a global search skipped).
type ListResponse[T any] struct {
	Data     []T     `json:"data"`
	Total    int     `json:"total"`
	Offset   int     `json:"offset"`
	Limit    int     `json:"limit"`
	HasMore  bool    `json:"has_more"`
	Message  string  `json:"message,omitempty"`
	Warnings []Issue `json:"warnings,omitempty"`
}

// ViewObject is the OpenAPI stand-in for one §6.2 view object: the runtime
// rows are pre-serialized JSON (json.RawMessage), which swag cannot resolve
// as a generic argument, so the view-listing annotations name this untyped
// object instead. The wire shape is identical — one JSON object per row.
type ViewObject map[string]any

// NewListResponse assembles the envelope and, when truncated, the C10
// steering message.
func NewListResponse[T any](data []T, total, offset, limit int, hasMore bool, narrowHint string) ListResponse[T] {
	if data == nil {
		data = []T{}
	}
	resp := ListResponse[T]{Data: data, Total: total, Offset: offset, Limit: limit, HasMore: hasMore}
	if hasMore {
		resp.Message = fmt.Sprintf("%d matches — showing %d from offset %d; %s", total, len(data), offset, narrowHint)
	}
	return resp
}

// ObjectRow is the C5 minimal list row: id, name, type (a type key) plus
// requested property values. SpaceId is set only on global search rows —
// the addressing info a follow-up space-scoped read needs. Discussion is set
// only on search rows (space, global and the search stream), for an object
// that has one, the way the object read serves it.
//
// A search with a text query and neither a type nor filters also serves the
// types whose name or plural name matches, ahead of its objects. Such a TYPE
// ROW is marked with Kind "type" and carries the type's Key and PluralName
// instead of Type, properties and discussion. An object row has no Kind, so
// every row the surfaces served before keeps its shape. MarshalJSON writes
// the two shapes.
type ObjectRow struct {
	Id         string         `json:"id"`
	Name       string         `json:"name"`
	Kind       string         `json:"kind,omitempty" enums:"type"` // Search rows only: type on a row that is a type the query matched by name or plural name, not an object. Absent on an object row.
	Type       string         `json:"type"`                        // The object's type key, empty when its type is gone. Absent on a type row.
	Key        string         `json:"key,omitempty"`               // Type rows only: the type key. search_space with it as type lists the type's objects; create_object with it as type adds one.
	PluralName string         `json:"plural_name,omitempty"`       // Type rows only: the type's plural name, empty when it has none.
	SpaceId    string         `json:"space_id,omitempty"`
	Discussion string         `json:"discussion,omitempty"` // Search rows only: the object's discussion (comment thread) chat id, when it has one. Read and post through the chat routes with it as chat_id.
	Properties map[string]any `json:"properties,omitempty"`
}

// RowKindType is the Kind of a row that is a type, not an object.
const RowKindType = "type"

// objectRowWire is an object row on the wire: the row every list served
// before type rows existed, byte for byte (type is present even when empty).
type objectRowWire struct {
	Id         string         `json:"id"`
	Name       string         `json:"name"`
	Type       string         `json:"type"`
	SpaceId    string         `json:"space_id,omitempty"`
	Discussion string         `json:"discussion,omitempty"`
	Properties map[string]any `json:"properties,omitempty"`
}

// typeRowWire is a type row on the wire: kind, key and plural_name always
// (plural_name empty when the type has none), no type, properties or
// discussion.
type typeRowWire struct {
	Id         string `json:"id"`
	Name       string `json:"name"`
	Kind       string `json:"kind"`
	Key        string `json:"key"`
	PluralName string `json:"plural_name"`
	SpaceId    string `json:"space_id,omitempty"`
}

// MarshalJSON writes a type row (Kind set) in the type row's shape and any
// other row in the object row's.
func (r ObjectRow) MarshalJSON() ([]byte, error) {
	if r.Kind != "" {
		return json.Marshal(typeRowWire{Id: r.Id, Name: r.Name, Kind: r.Kind, Key: r.Key, PluralName: r.PluralName, SpaceId: r.SpaceId})
	}
	return json.Marshal(objectRowWire{Id: r.Id, Name: r.Name, Type: r.Type, SpaceId: r.SpaceId, Discussion: r.Discussion, Properties: r.Properties})
}

// SpaceRow is a minimal space list row. Description rides the row because
// it is free (same tech-space record) and it is what disambiguates spaces on
// the canonical "list my spaces, pick one to write to" trace — withholding
// it would force a GET-one per space (the N+1 pushed onto the agent).
type SpaceRow struct {
	// Id is the space's short reference: the last six characters of the
	// first half of its id. It is the full id instead when that tail is
	// shared with another visible space, or when the request asked for
	// `?ids=full`. Either spelling is accepted back on every route that
	// takes a space.
	Id          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	IconImage   string `json:"icon_image,omitempty"` // Icon id; download with GET /v2/spaces/{space_id}/files/{file_id}/content.
}

// ListSpacesResponse lists the live spaces accessible to the API key.
type ListSpacesResponse struct {
	ListResponse[SpaceRow]
	HasNotGrantedSpaces bool `json:"has_not_granted_spaces"` // True when other live user spaces are excluded by this key's grant, independently of the requested page. Ask the user to grant access if a requested space is missing.
}

// Space describes one live space for the caller.
type Space struct {
	SpaceRow
	Role               string `json:"role" readonly:"true" enums:"owner,admin,editor,viewer,no_permissions" binding:"required"` // The caller's role, or no_permissions until their participant is indexed.
	MemberCount        int    `json:"member_count" readonly:"true" minimum:"0" binding:"required"`                              // Number of active participants in the local index.
	WriteGrantRequired bool   `json:"write_grant_required,omitempty" readonly:"true"`                                           // While true, this device makes no changes in the space until the account has a write grant. The role is unchanged. Omitted when false.
}

// SpaceReceipt describes a space creation or update, including a dry run.
type SpaceReceipt struct {
	Id          string `json:"id,omitempty"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	IconImage   string `json:"icon_image,omitempty"` // Icon id; download with GET /v2/spaces/{space_id}/files/{file_id}/content.
	DryRun      bool   `json:"dry_run,omitempty"`
}

// CreateSpaceRequest is the POST /v2/spaces body.
type CreateSpaceRequest struct {
	Name        string `json:"name" binding:"required"`
	Description string `json:"description,omitempty"`
}

// UpdateSpaceRequest is the PATCH /v2/spaces/{space_id} body: omitted
// fields stay unchanged (pointers distinguish absent from present-but-empty;
// at least one field is required).
type UpdateSpaceRequest struct {
	Name        *string `json:"name,omitempty"`
	Description *string `json:"description,omitempty"`
}

//
// ---- P1c: whoami (GET /v2/auth/whoami) ----
//

// WhoamiResponse describes the authenticated CREDENTIAL — never the person;
// there is only ever one "who" on a single-account localhost API. KeyStatus
// and Notice repeat the Anytype-Key-Status / Anytype-Notice header signal in
// the body, because agents read bodies, not headers.
type WhoamiResponse struct {
	Key   WhoamiKey   `json:"key"`
	Scope string      `json:"scope"` // "jsonApi" | "full" | "limited"
	Grant WhoamiGrant `json:"grant"`
	Api   WhoamiApi   `json:"api"`
	// Credential kind: scoped means a grant record exists (all-spaces grants included), legacy means none. Use grant.restricted for the space boundary
	KeyStatus string `json:"key_status"`
	Notice    string `json:"notice,omitempty"` // the legacy sentence, verbatim printable
}

// WhoamiKey names the credential. CreatedAt/ExpiresAt are RFC 3339 UTC;
// null means unknown (CreatedAt) / never (ExpiresAt).
type WhoamiKey struct {
	// An identifier of the key record, the one the key list in Settings shows: the hex sha256 of the key's raw bytes, never the token itself
	Id        string  `json:"id"`
	Name      string  `json:"name"`
	CreatedAt *string `json:"created_at"`
	ExpiresAt *string `json:"expires_at"`
}

// WhoamiGrant is the credential's space grant as enforced. Scoped is the
// REQUIRED explicit boolean and the load-bearing field: "legacy unscoped
// key" is NEVER encoded as spaces:null, because consumers get the
// null-vs-empty test backwards and that failure direction is fail-open (the
// agent concludes it may touch every space). When Scoped is false, Spaces
// is [] and Permission is null.
type WhoamiGrant struct {
	// A grant record exists. An all-spaces grant is scoped too; branch on restricted for the space boundary
	Scoped bool `json:"scoped"`
	// The key reaches only the spaces listed: scoped, and not all_spaces. False for a legacy key and for an all-spaces grant alike
	Restricted bool `json:"restricted"`
	AllSpaces  bool `json:"all_spaces"` // the boundary field of an all-spaces grant: the key covers every space in the account, including spaces created later (the tech space excepted). Never infer the boundary from spaces
	// For an all-spaces grant: how many live spaces the key covers now, zero included. spaces lists them only when the spaces parameter is true
	SpaceCount *int               `json:"space_count,omitempty"`
	Permission *string            `json:"permission"` // the compact form agents string-match on
	Spaces     []WhoamiGrantSpace `json:"spaces"`     // the granted spaces of a restricted key; for an all-spaces grant, the current live spaces when the spaces parameter is true, else empty
}

// WhoamiGrantSpace is one granted space. Spaces are OBJECTS with a
// per-entry permission even though the grant's perms are uniform today —
// the shape that lets P2 add per-space permissions without a breaking wire
// change. Name comes from the same grant-intersected path GET /v2/spaces
// uses; a granted space absent from the live list keeps its entry with an
// empty name.
type WhoamiGrantSpace struct {
	Id         string `json:"id"`
	Name       string `json:"name"`
	Permission string `json:"permission"`
}

// WhoamiApi carries the serving API version — the same value as the
// Anytype-Version response header.
type WhoamiApi struct {
	Version string `json:"version"`
}

// MemberRow is a minimal member list row; agents need member ids for
// assignee/creator property values.
type MemberRow struct {
	Id        string `json:"id"`
	Name      string `json:"name"`
	Role      string `json:"role"`
	Identity  string `json:"identity,omitempty"`
	IconImage string `json:"icon_image,omitempty"` // Icon id; download with GET /v2/spaces/{space_id}/files/{file_id}/content.
}

// TypeRow is a minimal type list row: keys + names.
type TypeRow struct {
	Key  string `json:"key"`
	Name string `json:"name"`
}

// PropertyRow is a minimal property list row: key, name, format.
type PropertyRow struct {
	Key    string `json:"key"`
	Name   string `json:"name"`
	Format string `json:"format"`
}

// OptionRow is a select/multiSelect option list row: names are the
// option vocabulary (C2), color optional.
type OptionRow struct {
	Name  string `json:"name"`
	Color string `json:"color,omitempty"`
}

// ValidateResponse is the POST /v2/validate result: structural +
// format-semantic issues only (referential validation belongs to writes).
type ValidateResponse struct {
	Issues   []Issue `json:"issues"`
	Warnings []Issue `json:"warnings"`
}

// OutlineEntry is one row of the outline shape: every block's
// {indent, id, type} plus a text snippet capped at 80 runes — see
// buildOutlineEnvelope.
type OutlineEntry struct {
	Indent int    `json:"indent"`
	Id     string `json:"id"`
	Type   string `json:"type"`
	Text   string `json:"text,omitempty"`
}

//
// ---- create surface ----
//

// CreateResult is the response of every v2 create/update endpoint. C8:
// created ids are always returned. On a dry run (C9) nothing is committed:
// Id/Etag stay empty, DryRun is true, and Issues/Created report the would-be
// outcome.
//
// Removed is Created's twin: what the write took AWAY. A type update sending
// `property_definitions` REPLACES the list, so omitting a field detaches it —
// and with only a `created` channel that detachment was unreportable, which is
// how a caller adding one property silently lost the other four. A removal is
// never inferable from the request alone (the caller sent what they wanted,
// not what they dropped), so it has to be stated.
//
// Neither field carries a doc comment of its own, and that is deliberate:
// swag lifts a field's comment onto the schema the field REFERENCES, a blank
// line does not break the lift, and both fields reference SideEffects — so a
// paragraph about `removed` became the served description of a component
// `created` shares, and the served prose rules failed it for length, em
// dashes and shouting. What a caller needs to know about `removed` is said on
// the endpoints that set it, where it is specific rather than shared.
type CreateResult struct {
	Id     string `json:"id,omitempty"`
	Type   string `json:"type,omitempty"` // type key of the created object
	Key    string `json:"key,omitempty"`  // identity key (types, properties)
	Etag   string `json:"etag,omitempty"` // etag of the created object
	DryRun bool   `json:"dry_run,omitempty"`
	// The anytype:// link that opens the created object in the Anytype app, with full ids, to give to a person. Set by object, collection, query and template creates, not on a dry run.
	Link string `json:"link,omitempty"`
	// True when a delete removes the object for good instead of moving it to the Bin, or would on a dry run.
	Permanent bool         `json:"permanent,omitempty"`
	Created   *SideEffects `json:"created,omitempty"`
	Removed   *SideEffects `json:"removed,omitempty"`
	// A view id is always server-minted (the payload has no id slot), so
	// without this a caller cannot address the view they just made. The
	// attached line below is served: swag lifts a field's doc comment onto
	// the schema, and the prose rules apply to it.

	// The view id each insert_view op minted, keyed by the op's position, such as /ops/0.
	CreatedViews map[string]string `json:"created_views,omitempty"`
	// Count of the member objects a created collection holds, on every collection create
	Items *int `json:"items,omitempty"`
	// The template the new object started from, absent when it started from nothing.
	Template *AppliedTemplate `json:"template,omitempty"`
	Issues   []Issue          `json:"issues,omitempty"`
	Warnings []Issue          `json:"warnings,omitempty"`
}

// AppliedTemplate names the template an object create started from, and says
// who chose it. Reported on dry runs too, and absent from the result when the
// object started from nothing — which is what a caller sending
// `template: "none"`, or creating an object of a type with no default
// template, gets.
//
// It exists because the choice is otherwise invisible: a type's default
// template is applied by the server, so without this field a caller cannot
// tell a template apart from content they did not send.
type AppliedTemplate struct {
	// Store id of the template.
	Id string `json:"id"`
	// Display name of the template, empty when it has none.
	Name string `json:"name"`
	// Who chose it: request when the create named it, type_default when the type's default_template did.
	Source string `json:"source"`
	// How many blocks the template carried, counted before the object's layout runs and without its header: the title, description and featured properties every object carries. Absent on a dry run, which does not build the template, and zero is a real answer.
	BlocksAdded *int `json:"blocks_added,omitempty"`
	// True when this request sent blocks of its own, which follow the template's in the object.
	Combined bool `json:"combined,omitempty"`
}

// GetId reads the applied template's id through a nil receiver: an object
// that started from no template reads as the empty id, which is what the
// create path passes on.
func (t *AppliedTemplate) GetId() string {
	if t == nil {
		return ""
	}
	return t.Id
}

// GetSource is GetId's twin for who chose the template.
func (t *AppliedTemplate) GetSource() string {
	if t == nil {
		return ""
	}
	return t.Source
}

// TemplateRow is one row of the template list: what a create names in
// `template`, and which type it starts an object of.
type TemplateRow struct {
	Id   string `json:"id"`
	Name string `json:"name"`
	// Key of the type this template starts an object of.
	TemplateFor string `json:"template_for,omitempty"`
	// True when this is the type's default_template, the one a create without a body or template starts from.
	Default bool `json:"default,omitempty"`
}

// SideEffects lists the schema entities one write brought into existence on
// the way, or would bring into existence on a dry run. Under `removed` it
// lists the ones that write detached instead.
type SideEffects struct {
	Properties []PropertyRow   `json:"properties,omitempty"`
	Options    []CreatedOption `json:"options,omitempty"`
}

// CreatedOption names one select/multiSelect option created by
// create-missing resolution (SPEC §3: option names, never ids).
type CreatedOption struct {
	Property string `json:"property"` // property key
	Name     string `json:"name"`
}

// CreatePropertyRequest is the POST properties body:
// {key?, name, format, options?:[{name,color?}]}.
type CreatePropertyRequest struct {
	Key     string                `json:"key,omitempty"`
	Name    string                `json:"name"`
	Format  string                `json:"format"`
	Options []CreateOptionRequest `json:"options,omitempty"`
}

// CreateOptionRequest is one select option in a property create.
type CreateOptionRequest struct {
	Name  string `json:"name"`
	Color string `json:"color,omitempty"`
}

// UpdatePropertyRequest is the PATCH properties/{key} body.
type UpdatePropertyRequest struct {
	Name *string `json:"name,omitempty"`
}

// CreateQueryRequest is the POST queries body. filter (compact string) is
// reserved for the search parser; filters/sorts follow the AnyBlock §6.2
// shapes and are passed into the query's initial dataview verbatim. views,
// when given, replaces the default single view and is mutually exclusive with
// top-level filters/sorts (ambiguous_input otherwise).
type CreateQueryRequest struct {
	Name string `json:"name"`
	Type string `json:"type"`
	// The RawMessage fields carry pre-serialized §6.2 arrays. No OpenAPI
	// annotation references this type today; if one ever does, follow the
	// SearchRequestDoc pattern — swag cannot resolve json.RawMessage, and
	// its v3 parser panics on swaggertype:"array,…".
	Filter  string          `json:"filter,omitempty"`
	Filters json.RawMessage `json:"filters,omitempty"`
	Sorts   json.RawMessage `json:"sorts,omitempty"`
	Views   json.RawMessage `json:"views,omitempty"`
}

// CreateCollectionRequest is the POST collections body.
type CreateCollectionRequest struct {
	Name  string   `json:"name"`
	Items []string `json:"items,omitempty"`
}

// UploadFileRequest is the JSON form of POST files (URL upload); the
// multipart form is the byte-upload alternative.
type UploadFileRequest struct {
	Url  string `json:"url" binding:"required"`
	Name string `json:"name,omitempty"`
}

// FileUploadResult is the POST files response: the file object id that
// file/image blocks and iconImage values need (R11).
//
// storage is the space's quota with this file counted (syncstatus.go). It
// carries no field comment: swag moves a comment on a $ref field onto the
// shared Storage schema. over_limit is a pointer so that false is served:
// present whenever the verdict could be made, absent when it could not.
//
// mime_type is v2's OWN response field and follows C2's snake_case. The
// query surface's `mimeType` field alias (object.go v2FieldAliases) is a
// different thing wearing the same word — the FORMAT's file-block field
// name — and is renamed on the anyblock branch, not here.
type FileUploadResult struct {
	Id        string   `json:"id,omitempty"` // Dry runs store nothing and omit id.
	Name      string   `json:"name,omitempty"`
	MimeType  string   `json:"mime_type,omitempty"`
	Size      int64    `json:"size,omitempty"`
	DryRun    bool     `json:"dry_run,omitempty"`
	Storage   *Storage `json:"storage,omitempty"`
	OverLimit *bool    `json:"over_limit,omitempty"` // True if the file won't fit. It then stays local until backup has room. Present whenever fit can be estimated. Dry runs count bytes as new.
	Note      string   `json:"note,omitempty"`       // How to fix over_limit=true.
}

//
// ---- query surface ----
//

// SearchRequest is the POST search body (space-scoped and global). filter
// (the compact string, SPEC §6.2.1) and filters (the structured §6.2 array)
// are mutually exclusive — both → 400 ambiguous_input; both land on one
// internal tree. Pagination is the C10 query params (offset/limit) — a body
// limit is rejected by the strict request schema. Search is a read: exempt
// from Idempotency-Key, and a supplied dry_run is ignored.
type SearchRequest struct {
	Query   string          `json:"query,omitempty"` // Full-text query over object names and indexed content.
	Type    string          `json:"type,omitempty"`
	Filter  string          `json:"filter,omitempty"`
	Filters json.RawMessage `json:"filters,omitempty"`
	Sorts   json.RawMessage `json:"sorts,omitempty"`
	Fields  []string        `json:"fields,omitempty"`
}

//
// ---- edit surface ----
//

// DiffStats summarizes what a mutation changed: the
// accidental-full-rewrite signal on PUT, the receipt on PATCH.
type DiffStats struct {
	// Whether the page or template width override, or the type's default width, changed.
	LayoutWidthChanged bool `json:"layout_width_changed,omitempty"`
	BlocksAdded        int  `json:"blocks_added"`
	BlocksRemoved      int  `json:"blocks_removed"`
	BlocksChanged      int  `json:"blocks_changed"`
	BlocksMoved        int  `json:"blocks_moved"`
	PropertiesChanged  int  `json:"properties_changed"`
	// Collection members the batch added, as a set difference; absent means none
	ItemsAdded int `json:"items_added,omitempty"`
	// Collection members the batch removed, as a set difference; absent means none
	ItemsRemoved int `json:"items_removed,omitempty"`
}

// EditResult is the PATCH response: the new etag, the created-block id map
// keyed by payload position, the schema side effects (created select
// options, like create), and the diff stats. On a dry run nothing
// is committed: Etag stays empty and DryRun is true; CreatedBlocks/Created/
// DiffStats report the would-be outcome.
//
// The nested slots CreatedBlocks reports are exactly the ones the id
// refusals tell a caller to leave empty, so leaving them unreported made the
// API withhold the answer it had promised. A payload position carrying an id
// is absent because since §8.29 that id resolves to an existing block whose
// identity the op keeps, and reporting a preserved block as created would be
// the same lie diff_stats used to tell. (This paragraph is deliberately on
// the type: swag publishes a FIELD comment as the schema description, and a
// reader outside this repository cannot follow either reference.)
type EditResult struct {
	Etag   string `json:"etag,omitempty"`
	DryRun bool   `json:"dry_run,omitempty"`
	// Maps payload positions to new block IDs, including nested table rows,
	// columns, and cell descendants (e.g. "ops[3].blocks[0].rows[1]").
	// Existing IDs are omitted. Values match the resulting document:
	// compact by default, full with ?ids=full. IDs absent from that document
	// retain their minted spelling.
	CreatedBlocks map[string]string `json:"created_blocks,omitempty"`
	// Maps payload positions to new view IDs: "ops[i]" for insert_view or
	// "ops[i].set.views[j]" for update_block. Values match the resulting
	// document and view listing: compact by default, full with ?ids=full.
	// IDs absent from the document retain their minted spelling.
	CreatedViews map[string]string `json:"created_views,omitempty"`
	Created      *SideEffects      `json:"created,omitempty"`
	DiffStats    DiffStats         `json:"diff_stats"`
	// The object's type before and after the batch, present only when a
	// set_type op changed it. Not part of diff_stats, which counts blocks,
	// values and members. A type change can move none of them.
	TypeChanged *TypeChange `json:"type_changed,omitempty"`
	Warnings    []Issue     `json:"warnings,omitempty"`
}

// TypeChange names the types a set_type op moved the object between, in
// the spelling the document envelope serves.
type TypeChange struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// SchemaEntry is one GET /v2/schemas/{kind} payload: the strict-mode
// generation schema (C13) plus one worked example (C12). The filters kind
// additionally carries the compact filter-string grammar (EBNF + examples) —
// one concept, one discovery slot (§5), the artifact the GBNF
// conversion consumes.
type SchemaEntry struct {
	Kind string `json:"kind"`
	// The route the schema's document is sent to; absent on a guide
	Endpoint string `json:"endpoint,omitempty"`
	// The strict generation schema; absent on a guide
	Schema json.RawMessage `json:"schema,omitempty" swaggertype:"object"`
	// One worked example the endpoint accepts; absent on a guide
	Example json.RawMessage `json:"example,omitempty" swaggertype:"object"`
	// An op schema's example wrapped as the request body it is sent in
	ExampleBody     json.RawMessage `json:"example_body,omitempty" swaggertype:"object"`
	Grammar         string          `json:"grammar,omitempty"`
	GrammarExamples []string        `json:"grammar_examples,omitempty"`
	// A guide kind's markdown text, served without endpoint, schema or example
	Guide string `json:"guide,omitempty"`
}

// SchemaIndex is the GET /v2/schemas payload. Ops lists the PATCH
// ops (per-op schemas at /v2/schemas/ops/{op}); Guides lists the markdown
// guides served under the same route, which have no schema.
type SchemaIndex struct {
	Kinds  []SchemaIndexEntry `json:"kinds"`
	Ops    []SchemaIndexEntry `json:"ops,omitempty"`
	Guides []SchemaGuideEntry `json:"guides,omitempty"`
}

// SchemaIndexEntry is one row of the schema index.
type SchemaIndexEntry struct {
	Kind     string `json:"kind"`
	Endpoint string `json:"endpoint"`
	Url      string `json:"url"`
}

// SchemaGuideEntry is one guide of the schema index: read it with the
// schema lookup under its kind.
type SchemaGuideEntry struct {
	Kind        string `json:"kind"`
	Description string `json:"description"`
	Url         string `json:"url"`
}

//
// ---- the output-only property contract (SPEC §4a) ----
//

// outputOnlyPropertyKeys are the SPEC §4a output-only property keys: an
// export writes them, a write must not. They live here, in the leaf model
// package, because two layers need the SAME answer — the service refuses a
// set_properties naming one (stateops.go), and the wrapper's describe must
// not advertise one as settable. A hand-copied second list is the drift
// class §8.31 was about.
//
// isFavorite is deliberately absent — SPEC §3 marks it authorable.
var outputOnlyPropertyKeys = map[string]bool{
	"coverId": true, "coverType": true, "createdDate": true,
	"lastModifiedDate": true, "creator": true, "isArchived": true,
	"resolvedLayout": true,
	// which app authored the latest change: derived from that change, so a
	// set or an unset would make the object contradict its own history.
	// (lastModifiedBy needs no entry: the codec drops it from a document
	// before any op sees it. The codec does not know this key yet.)
	"lastModifiedVia": true,
}

// IsUnwritableProperty reports whether set_properties can never change a
// property — the question describe must answer and the write path must
// enforce. It is the union of TWO sources that mean different things:
//
//   - SPEC §4a output-only (the hand list above): an export writes them, a
//     write must not. coverId/coverType/isArchived live only here — the
//     bundle does not mark them readonly.
//   - the bundle's own ReadOnly flag: 106 relations, including the DERIVED
//     ones (links, backlinks, mentions, snippet…). These are computed, so a
//     write to them is accepted and then does nothing.
//
// The second source is why this predicate exists. describe listed `Links`
// among a type's settable properties, gemma-4-e4b duly set it to point at
// another object, and the API answered "no changes" — a silent no-op, the
// worst outcome a write can have. Deriving the answer from the bundle
// instead of a second hand list is the same rule the §4a comment already
// states; that list simply never covered the derived relations.
func IsUnwritableProperty(key string) bool {
	if IsOutputOnlyProperty(key) {
		return true
	}
	stored, ok := bundle.RelationKeyByApiSlug(key)
	if !ok {
		// not a slug: the caller may already hold the stored spelling
		stored = domain.RelationKey(key)
	}
	rel, err := bundle.GetRelation(stored)
	return err == nil && rel != nil && rel.ReadOnly
}

// IsOutputOnlyProperty reports whether a property key is output-only. The
// keys above are STORED spellings; the wire spells slugs,
// so a served `created_date` has to answer here exactly as `createdDate`
// does — one predicate, both vocabularies.
func IsOutputOnlyProperty(key string) bool {
	if outputOnlyPropertyKeys[key] {
		return true
	}
	stored, ok := bundle.RelationKeyByApiSlug(key)
	return ok && outputOnlyPropertyKeys[string(stored)]
}
