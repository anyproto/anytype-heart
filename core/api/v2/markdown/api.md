Anytype API v2 exposes an object as one editable **AnyBlock JSON document**.
A single `GET` reads its properties and content; a single `PATCH` applies a
batch of edits. It is designed for agents, scripts, and integrations that
need to work with whole documents.

> **Pre-release:** API v2 can change without a new API version. Use
> [API v1](https://developers.anytype.io/docs/reference) for production
> integrations that need a stable contract.

## Connect and authenticate

The API runs locally with Anytype, at `http://127.0.0.1:31009` by default.
Both API majors share the same process, port, and API keys. v2 routes start
with `/v2/` and do not require the `Anytype-Version` request header.

To obtain a key through Desktop pairing:

1. Send `POST /v2/auth/challenges` with an `app_name`.
2. The user approves spaces and permissions in Anytype Desktop, then receives
   a four-digit code.
3. Send `POST /v2/auth/api_keys` with the `challenge_id` and `code`. The
   response contains an `api_key` and the approved grant.

These two pairing endpoints require no existing key. For authenticated
requests, send the key in the `Authorization` header:

```bash
curl http://127.0.0.1:31009/v2/auth/whoami \
  -H "Authorization: Bearer $api_key"
```

Set `api_key` to your key before running the example. The `whoami` response
describes which spaces and permissions it grants.

The bearer credential is an opaque Anytype API key. It is not a JWT, and it
is never read from a query or body parameter. An unknown, revoked, or expired
key returns `401`.

## Objects, properties, and blocks

- **Spaces** contain objects. Most routes are scoped to one space.
- **Objects** combine typed `properties` with document content in `blocks`.
- **Types** describe an object's shape and are addressed by a type key, such
  as `page` or `task`.
- **Queries** show a live selection of objects. **Collections** hold a
  hand-curated list.
- **Chats** store messages separately from document blocks. An object's
  discussion, its comment thread, is a chat reached by the id an object read
  serves as `discussion`.
- **Widgets** are the sidebar: the objects a space pins for every member,
  and the ones this account keeps for itself.

Blocks form a flat array in document order, with `indent` describing the
hierarchy. Inline text formatting uses Markdown. The title and description
live in the `name` and `description` properties.

| Task | Request |
| --- | --- |
| Find available spaces | `GET /v2/spaces` |
| Watch for new and removed spaces | `GET /v2/spaces/stream` |
| Search within a space | `POST /v2/spaces/{space_id}/search` |
| Search across spaces | `POST /v2/search` |
| Read a document | `GET /v2/spaces/{space_id}/objects/{object_id}` |
| Create an object | `POST /v2/spaces/{space_id}/objects` |
| Edit a document | `PATCH /v2/spaces/{space_id}/objects/{object_id}` |
| Pin an object to the sidebar | `POST /v2/spaces/{space_id}/widgets` |

## Names and identifiers

Names owned by v2 use `snake_case`: path and query parameters, request and
response fields, and `PATCH` operation names. Content inside an AnyBlock
document retains the format's own field vocabulary.

### Property and type keys

Reads use stable keys such as `due_date` by default. A key is minted when
the property or type is created and stays the same after a rename. Use keys
in scripts, configuration, and integrations.

Use `?keys=name` to read display names such as `Due date` instead. This is
useful when showing users their own vocabulary.

Inputs accept keys, display names, and forgiving spelling variants. For
example, `due_date`, `dueDate`, `due-date`, and `Due date` can address the same
property. An ambiguous spelling returns `400` with the candidates. An
unknown spelling never creates a property implicitly.

Anytype ships built-in types and properties, such as `task` or `due_date`,
and a space has only some of them. The API never adds a built-in type or
property to a space. A write that needs an existing type or property and
names a built-in the space does not have returns `400` with code
`validation_failed`, and nothing is created or changed. This covers an
object's type and property values, a `set_type` target, a template's target,
a query source, and view columns, filters, and sorts. List the space's types
or properties and use one of those, or create your own and use the key the
create returns.

A type's property definitions are declarations, not references. A
definition that names a built-in property the space never had, with a
`format`, creates a property of the space's own under that key. Without a
`format` it is refused with `400`, because nothing says what to create.

A built-in property the space had and then removed is different. It is
refused with `400` on every write that would give it new data, a type's
property definition included, and the refusal says it was removed. Values
that objects already hold under it stay readable and can be edited or unset
in place. Restore the property in the Anytype app to use it again.

Creating a type reserves only a built-in type's key, not its name: a type of
your own can be named `Task` under another key. The types and properties
every space has, such as `page` or `name`, always keep their keys.

Select options are addressed by their names. Object references remain full
object ids and are included inline.

### A key shared with a built-in property

A property of the space's own can hold the key of a built-in property the
space does not have, for example its own `due_date`. An object can still
hold a value under the built-in property, written before the space's
property existed or synced from another device. When the object's type lists
the space's property, object reads and edits treat the key as that property:

| The object holds | A read shows | An edit |
| --- | --- | --- |
| Only the space's property | That value | Updates it |
| Only the built-in value, in the same format | The built-in value, as the space's property. Nothing is rewritten | The first edit that changes the value moves it to the space's property |
| Both values | The space's property, with a warning | Updates the space's property, with a warning. The built-in value stays as stored |
| A built-in value in another format, or with select options | The space's property, with a warning | Updates the space's property, with a warning. The built-in value stays as stored |

A value that stays as stored is preserved: the API does not show it and does
not edit it. Select and multi-select values never move, because options
belong to one property. While a value is preserved, clearing the space's
property is refused with `400`. Set it to another value instead. While the
type lists the space's property, the built-in property's own stored key is
refused in an edit of that object.

When the object's type lists neither property and the object holds the
built-in value, a spelling that names both returns `400` with code
`ambiguous_input` and an address for each.

Some built-in properties are stored under the same key they are served
under, for example `genre`. The space's own `genre` then shares both
spellings with the built-in, and the two cases above read as follows:

- On a type that lists the space's `genre`, an edit under `genre` writes the
  space's property. A built-in value on the object stays as stored.
- On a type that lists neither, while the object holds the built-in value,
  `genre` is refused as ambiguous. The space's property is addressed by its
  stored key, which the refusal names. The built-in value has no address of
  its own on that object.

Only object reads and edits apply this rule. List rows, search results,
streams, and saved queries read the stored values, so they can still show the
built-in value where the object read shows the space's property.

### Block and view ids

Default object reads shorten machine-minted block ids to document-local
suffixes. Use ids exactly as the read returns them when editing. Routes and
operations that address a block or view accept a full id or a unique suffix;
an ambiguous suffix is refused with a list of candidates.

Use `?ids=full` for the export shape, with full ids throughout. This is the
shape to store for a backup or use when cloning a document. It leaves out a
preserved built-in value, described above, and the read says so in a
warning. For a complete copy of such an object, export it from the Anytype
app.

PATCH receipts follow the same choice: `created_blocks` and `created_views`
use the labels from the resulting document by default, and full ids with
`?ids=full`. This also applies to dry runs. Collision handling can leave an
id full. An id removed by a later operation or omitted from the resulting
document retains its minted spelling in the receipt.

### Space references

Reading one space returns its `id`, `name`, optional `description` and
`icon_image`, your `role` and the active `member_count` from the members list.

A space is normally served with a short reference: the last six characters
of the first half of its full `<cid>.<replicationKey>` id. Space-scoped routes
accept either spelling. Resolution tries an exact id first, then a unique
suffix among the spaces the key can access.

An ambiguous reference returns `400` with the candidates. Spaces whose
suffixes collide are served with full ids.

A short reference is only unique among the spaces currently visible to the
key. Joining another space can make it ambiguous. Use `?ids=full` whenever a
space reference will be stored outside the API. The spaces stream serves full
ids only, for the same reason.

Object, collection, query and template creates return `link`, the
`anytype://` deep link that opens the new object in the Anytype app, and so
does every object read. A dry run creates nothing and returns no `link`. It
always carries full ids, so it is the form to store or give to a person.

In new content, that is an object create or inserted blocks, a link of
exactly the form `anytype://object?objectId=<id>&spaceId=<this space>`, with
no other parameter such as `cid`, `key` or `messageId`, is stored as an
object link, which counts toward the object's links and the target's
backlinks. This includes a document copied from a read: its same-space links
become object links, so the copy can link objects its source did not, and
those objects gain backlinks. Edits of existing blocks keep links as they
are.

## Read and search efficiently

Object reads return the editable document by default. For a smaller read:

- `?outline=true` returns the block structure with shortened text.
- `?include=properties` or `?include=blocks` selects part of the object.
- `?block={block_id}` returns one subtree, marked as a partial document.
- `?format=md` returns a read-only Markdown rendering.

Partial documents and Markdown renderings cannot be sent back as whole
document writes. Use `PATCH` operations to edit the object.

List and search rows are compact: `id`, `name`, `type`, and the properties
you request. They do not embed a type object. Request the fields you need
instead of reading every object separately. A search row also carries
`discussion`, the chat id of the object's comment thread, when it has one.

A search with a `query` and neither `type` nor filters also returns the types
whose name or plural name matches, first, as rows with `kind: "type"`, the
type `key` and its `plural_name` (empty when the type has none). Search the
space with that key as `type` to list the type's objects, or create an object
with it. These rows count toward `total`, `offset` and `limit` like any other
row. Matching is full-text search over type names, not a listing: list a
space's types to see them all.

Lists use `offset` and `limit`, with 25 rows by default. Responses include
`total` and `has_more`, plus a narrowing hint when truncated. Chat messages
use an order-id cursor instead.

Search accepts full text in the JSON body's `query` field, for example
`{"query":"meeting notes"}`. Cross-space search uses the currently loaded
spaces. Its `total` is a lower bound when results are clipped; use `has_more`
to continue paging. Warnings indicate when stores are still loading or
unavailable, so retry later for a complete view.

## Page width

Set a type's default width beside its layout in `type_settings`. For example,
this type uses the basic layout and gives its pages a width of 175%.

```json
{"type_settings": {"layout": "basic", "layout_width_percent": 175}}
```

On an existing type, send `{"type_settings":{"layout_width_percent":175}}`
to `PATCH /v2/spaces/{space_id}/types/{type}`. Send `null` in the same field
to clear the default. A type with no width setting uses 100%.

On a page or template, set `"layout_width_percent": 175` at the top level.
Object creation accepts it in the document and shortcut forms. Omission uses
the applied template's override, if present, then the type default. Set
`100` explicitly to keep a page at standard width on a wider type.
To change an existing page, send
`{"ops":[{"op":"set_layout_width","layout_width_percent":175}]}` to its PATCH
endpoint. Use `null` in the op to restore inheritance.

The native Model Context Protocol tools take `layout_width_percent` on
`create_type`, `create`, and `set_properties`. Both defaults and overrides
use 100–200 inclusive, including decimals. Values outside the range clamp
to the nearest endpoint with a warning. A value strictly between 0 and 1
also produces a percentage hint. For example, write `175` to express the
width that older AnyBlock documents stored as `0.75`.

## Edit with a batch of operations

Send an `ops` array to the object's `PATCH` endpoint. For example, this body
changes the title and appends a paragraph:

```json
{
  "ops": [
    {
      "op": "set_properties",
      "set": { "name": "Meeting notes" }
    },
    {
      "op": "insert_blocks",
      "markdown": "Next step: review the proposal."
    }
  ]
}
```

The batch is atomic: an invalid operation rejects the whole request.
Discover the accepted fields for each operation at
`GET /v2/schemas/ops/{op}`.

An object's type is part of the document envelope, not a property: change
it with the `set_type` operation. Only layouts of one family convert, and
a refused change names the types the object can take instead. Operations
after a `set_type` in the same batch resolve property keys and select
options against the new type, in property and block operations. A dry run
resolves them the same way. View operations do not follow the object's
type: a view with a query source resolves keys against that source.

### Concurrency, retries, and dry runs

| Control | Behavior |
| --- | --- |
| `ETag` / `If-Match` | Object reads return an `etag` in the body and an `ETag` header. Send it back in `If-Match` to check for concurrent changes. A stale value returns `409` with the current etag. Without the header, the last write wins. |
| `Idempotency-Key` | Resource mutations replay the stored response when retried with the same key and request. `POST /v2/validate` also accepts a key. Search requests do not. |
| `?dry_run=true` | Resource mutations validate the request and report the outcome without committing. A dry run returns `200` where the committed create would return `201`. Each operation documents any limits to its dry-run result. |

Chats use order ids and `last_state_id` for concurrency, and have no etag.

Resource bodies reject unknown fields with `400` and name the offending
field. Document bodies are capped at 10 MiB; structured bodies at 1 MiB.

Deleting an object, type, or property archives it in Bin. The
[restore operation](https://developers.anytype.io/docs/reference/v2/restore-object)
brings an archived object back; types and properties are restored in the
Anytype app. An archived object cannot be edited until it is restored. With
`permanent=true`, the
[delete operation](https://developers.anytype.io/docs/reference/v2/delete-object)
removes an object for good, but only one the calling key created. From then
on, a request that addresses the object answers `410` with code
`object_deleted`, and nothing restores it; a `404` means no object has that
id. A retry under the same `Idempotency-Key` still returns the first answer. Deleting a chat message, including any attachment cleanup that follows,
is not an archive.

## Errors and warnings

Errors from v2 handlers have this structure:

```json
{
  "status": 400,
  "code": "...",
  "message": "...",
  "issues": [
    { "path": "...", "message": "...", "hint": "..." }
  ]
}
```

All four top-level fields are always present. `issues` is an empty array
when there is no path to name. Issues identify the failing input and can
describe the allowed values or how to repair the request.

Some refusals occur before v2 handlers run:

- Pairing, authentication, key-scope checks, request-origin checks, and the
  shared write rate limit use the older shared error envelope.
- An unmatched route or an unhandled panic returns no error envelope.

A read does not fail because it encounters content its representation
cannot express. Such content is reported in `warnings` beside the result.

A space can still be loading on this device, for example right after a first
sign-in. A write into it, or a read of one object, chat, query, collection,
widget list, or file, waits up to ten seconds for the load and then returns
`503` with code `space_loading` and a `Retry-After` header. Nothing was read
or written. Send the same request again after that delay. A template list
narrowed to a type every space has, such as `page`, can wait the same way
while that type is still loading.

A request refused for its own content, such as a missing field, is refused at
once and never waits. A dry run of a type delete or of a property create,
update or delete does not wait either: it answers from what is indexed so
far. While the space is loading, that answer carries a warning that results
can be incomplete, including when it is a refusal such as a `404`. Treat such
a refusal as provisional. The real write waits for the load first, so it
returns `503` in that case.

## Write chat messages

Message `text` is Markdown in both directions. Emphasis, code, links, and
`<mention object_id="…">` tags become formatting. Escape a literal special
character with a backslash.

A space chat stores each message as one formatted text, so it keeps only
the block syntax that text can show:

- A `#` heading line becomes a bold line.
- A fenced code block becomes code, and its language is dropped. Code over
  several lines shows as a code block and reads back as a fence. A single
  line shows as inline code.
- Lists, quotes, and other block syntax stay literal.

A discussion stores a message as blocks, so headings, list items,
checkboxes, quotes, and fenced code keep their style, with the code's
language. Other lines become one paragraph each, and a `---` line is a
divider. Nesting is flattened, and a table becomes one line per row with a
warning. A read returns the markdown that posts the same blocks.

In both kinds of chat, a read escapes text that would otherwise post as
block syntax, such as a literal `# ` at the start of a line. Posting a
read's `text` unchanged keeps the message as it is.

## Publish chat status

`POST /v2/spaces/{space_id}/chats/{chat_id}/status` sends ephemeral activity
for a chat or discussion. For a typing indicator, send an empty body or `{}`.
For detailed agent activity, send:

```json
{"text":"Searching documentation","data":{"tool_call":"web_search"}}
```

`text` is optional display text. Empty or omitted text stays omitted on the
wire, allowing clients to show their localized typing label. `data` is optional
and accepts any JSON value, including arrays, scalars, and null. The encoded
JSON payload, including field names and escaping, must fit in 65,508 bytes.

`reply_to` is the optional id of the message the activity answers, up to 256
bytes. In a discussion, clients show the activity in that message's thread; any
message of the thread works, as for a reply. Without it, or when the client
does not have that message, the activity shows at the discussion level. Send
the same `reply_to` you will give the reply. It is published as given, not
checked against the chat.

Success is `200 {}` and means the update was accepted for publication. The
Space's pubsub topic is `status/<chat_id>`; subscribers receive
`Event.Pubsub.Message` with the verified sender identity. Status is neither
stored as a chat message nor replayed by the chat-message stream.

This route requires write access. `?dry_run=true` validates without publishing;
`Idempotency-Key` retries replay the response without publishing again. Use
a fresh key for each refresh, or omit it.

Recommended client convention: refresh every two seconds while active and
expire the status ten seconds after its last receipt. Stop refreshing when
finished. Expiry is the receiving client's responsibility; empty text still
means activity and does not clear it.

## Stream chat messages

`GET /v2/spaces/{space_id}/chats/{chat_id}/messages/stream` opens a
Server-Sent Events connection. It starts with the last `limit` messages as
`message_added` events, then delivers live changes:

- `message_added`, `message_updated`, and `message_deleted`
- `reactions_updated`, `state_updated`, and `pinned_updated`

Idle connections stay open with comment lines that clients ignore.

Each addition carries the chat state id as its event id. An id-only frame
after the opening window carries the highest such id. Send the last id back
as `Last-Event-ID` to resume a dropped connection against the same node.

**Only additions replay.** Edits, deletions, pins, and reactions do not
change that state id. Re-read messages to refresh changes made while the
connection was down.

A `resync_required` event means the retained messages could not establish
coverage of the gap since your last event id. Content outside the following
window is unverified. The absence of this event does not guarantee a
complete history: out-of-order additions or reindexing can create gaps the
stream cannot detect. Re-read messages when you need certainty.

## Watch every chat of a space

`GET /v2/spaces/{space_id}/chats/stream` watches every chat and object
discussion of a space over one Server-Sent Events connection. Pass
`include=none` to leave discussions out.

It opens with one `chat_added` event per chat, carrying the chat list row plus
`last_state_id`, then `snapshot_complete`. Live events follow:

- `chat_added`, `chat_updated`, and `chat_removed` as chats appear, change
  name or parent, and leave
- `state_updated` when unread counters change
- `message_added`, `message_updated`, `message_deleted`, `reactions_updated`,
  and `pinned_updated` for every chat

Every event carries `space_id`, and every message event carries `chat_id`. A
chat that appears after the opening is followed by its newest messages.

Events carry no id and nothing replays. Keep the `state_id` of the newest
message you processed in each chat. After a reconnect, for each chat whose
`last_state_id` is ahead of that checkpoint, open the chat's message stream
once with `Last-Event-ID` set to it. A message event can arrive twice, and
rarely for a change that was rolled back: dedupe on the message id and confirm
an unknown message with a read.

## Watch a search

`POST /v2/spaces/{space_id}/search/stream` holds a space search open over
Server-Sent Events. The body is the search request without `query`, because
full text is not followed live. Nothing pages: the opening set is complete.

It opens with one `object_added` event per matching object, carrying its
search row with the requested fields, then `snapshot_complete`, also for an
empty set. The search's warnings ride `snapshot_complete`. Live events follow:

- `object_added` when an object enters the set
- `object_updated` with the whole row when a requested field, the name, the
  type, or the object's discussion changes
- `object_removed` with `object_id` when an object leaves the set, which does
  not mean it was deleted

Every event carries `space_id`. Events carry no id and nothing replays. After
a reconnect the stream opens with a fresh snapshot, and an object you hold
that is absent from it has left the set.

`unread_mention_count` and `unread_message_count` can be filtered, sorted, and
requested as fields, although the property list does not show them. They are
this account's unread counters: a chat keeps its own, and an object's
discussion writes them onto the object, so an object that is neither a chat
nor has a discussion has neither. For example,
`{"filter":"unread_mention_count > 0","fields":["name","discussion"]}` watches
every chat that mentions you and every object whose discussion does, and a hit
leaves the set once you mark those mentions read.

## Watch your spaces

`GET /v2/spaces/stream` holds the spaces list open over Server-Sent Events,
so a client learns about a new space without polling. It serves the same rows
as `GET /v2/spaces`, always with full ids: `ids=compact` returns `400`.

It opens with one `space_added` event per space, in id order, then
`snapshot_complete`, also for an empty set. Live events follow:

- `space_added` with the space row when a space becomes visible: created,
  joined, loaded after a failed load, or newly granted to the key
- `space_updated` with the whole row when its name, description, or icon
  changes
- `space_removed` with `space_id` and a `reason` when a space leaves the set
- `not_granted_updated` when `has_not_granted_spaces` changes
- `stream_closed` with a `reason`, as the last event before the server ends
  the stream

`snapshot_complete` and `not_granted_updated` carry `has_not_granted_spaces`,
with the meaning it has on the list.

A `space_removed` reason is one of:

- `access_removed`: the key's grant no longer covers the space
- `gone`: the account no longer holds the space. It was deleted or left
- `unavailable`: the account still holds the space, but it did not load on
  this device or the account is still joining it. It can return as
  `space_added`. If it is deleted or the key loses it first, a second
  `space_removed` carries that final reason

Editing the key's grant changes the stream in place: spaces leave with
`access_removed` and arrive with `space_added`, with no reconnect. Revoking
the key ends the stream with `stream_closed` and reason `key_revoked`. An
expiring key ends it with `key_expired`. After either, a new request with the
same key returns `401`, so do not reconnect. A stream that ends with no
`stream_closed` can be reopened.

Events carry no id and nothing replays. After a reconnect the stream opens
with a fresh snapshot, and a space you hold that is absent from it has left
the set.

## Check sync and storage

`GET /v2/spaces/{space_id}/sync` returns how the space's objects sync, as the
app shows it, and what is out of sync: pending objects, files still
uploading, and files not backed up because they did not fit in the storage
limit. `connecting` means this device has not reached the backup node yet.
It returns counts; add `?objects=true` for the list of what is out of sync.

`storage` is the quota the space's files count against: the owner's, or in a
one-to-one space your own. Its numbers are estimates. `notes` say what is wrong
and who can fix it.

A file upload reports the same `storage` with the new file counted. Its
`over_limit` says whether that file will fit, and `note` says what fixes it
when it will not. A multipart dry run gives the verdict before uploading.

## Download files and icons

Use `GET /v2/spaces/{space_id}/files/{file_id}/content` with a file id or the
`icon_image` value from a space or member. The response contains bytes with
the matching `Content-Type`.

Downloads support byte ranges and conditional requests with `ETag` or
`Last-Modified`. File preconditions use standard status codes, including
`304` and `412`. Access is checked on every request.

## Discover schemas at runtime

| Request | Result |
| --- | --- |
| `GET /v2/schemas` | Available schema kinds |
| `GET /v2/schemas/{kind}` | The schema for one kind |
| `GET /v2/schemas/ops/{op}` | The schema for one edit operation |

The schemas support strict constrained decoding. Read them before writing
requests, and use `POST /v2/validate` to check an AnyBlock document.
