# API v2 and built-in types and properties: handoff for the GO-7635 redo

- **Date:** 2026-12-06
- **Ticket:** GO-7635
- **Branch:** `go-7635-apiv2-builtins` in worktree `~/anytype/anytype-heart_builtins`, started from develop `30709b77b`. Nothing is pushed.
- **Implementer:** a fresh Fable session. Codex lenses review each phase (section 5).

This file is the complete brief. The owner made every decision in section 2. Those decisions override anything else you read, including the first attempt and its plan (section 8). Before opening the PR, ask the owner whether this file stays in it.

## 1. The problem

Built-in ("bundled") types and properties ship in `pkg/lib/bundle` and are installed into a space lazily.

#3320 (commit `3299eae6e`) lets 30 non-system built-in properties give up their stored key and api slug while the built-in isn't installed. A property of the space's own then takes them. So a custom "Author" created on Desktop or through the API gets stored key `author` and api key `author`.

**The key flip.** Suppose the built-in Author is later installed into that space. Two live properties now answer to `author`. The API's served spelling for the custom one changes to its hex key, and anything that saved `author` now addresses a different property. This was reproduced on a live heart, including with Desktop-made properties.

API v2 is what makes that install likely. At `30709b77b`:
- When a space has no live match, the resolver falls back to synthetic built-in candidates. These are `bundledPropertyCandidate` and `bundledTypeCandidate` in `core/api/v2/service/keys.go`, called at about lines 375, 427, 504, 529, 661 and 683.
- Creating an object installs every built-in the document references (`core/api/objectcreateadapter.go:70`, `bundledIdsToInstall`).
- `set_type` installs an uninstalled target type. The path is `InstallBundledType` (`objectcreateadapter.go:351`), called from `installSetTypeTargets` in `core/api/v2/service/settype.go` (about line 452).
- Type creation fills in default recommended properties and installs them (`core/block/object/objectcreator/object_type.go:45-50`).
- The curated MCP tells agents that creating with a built-in type "installs it on first use" (`core/api/wrapper/tools_type.go:780`).

API and MCP work prioritises the space's own types and properties. Agents tend to pick keys from the built-in list, so the API must not install built-ins behind their back.

Facts that hold:
- 18 of the 30 yield-eligible built-ins are not in a fresh space: assignee, author, collection_of, company, due_date, email, genre, ingredients, linked_projects, mood, phone, priority, progress, starred, status, tasks, time and url.
- In the client UIs, only the iOS type search (not shown to users) and the Android property picker can install a built-in.
- There is no single install choke point. Both `InstallBundledObjects` and the bundled branch of `createRelation` (`ObjectCreateRelation` with a bundled key) install.

## 2. Decisions (authoritative)

1. **API v2 never chooses or installs a built-in type or property that the space hasn't installed.** This applies on every route: property and type resolution (no synthetic built-in candidates), create from document, `set_type`, type creation defaults, templates and query sources.
2. **The space's own system types and properties are not "uninstalled built-ins".** They keep their shipped api slugs for reading and writing, even when their index rows are hidden. This covers:
   - internal types (`bundle.InternalTypes`: `object_type`, `relation`, `relation_option`, `date`, `dashboard`, `file`, `image`, `participant`, `template` and the rest);
   - properties for which `bundle.RelationKeepsApiSlug` holds (system, read-only or hidden), for example `relation_key`.
3. **A missing built-in type** (for example `task` or `book`) is refused with `400 validation_failed` and a local steer: list this space's types, or create a custom type. Nothing is installed or copied. No other space is read in this PR.
4. **A missing property** steers to creating a custom property and then using the returned key.
5. **The curated MCP wrapper gets a `list_types` tool.** The full MCP already has one. Remove the "installs it on first use" steer.
6. **The object's type decides between same-name properties, for object GET and PATCH.** Take a type that lists a custom Author while the object may hold a value under the built-in `author` key:

   | Stored values | GET `author` shows | GET and unrelated edits | First write that changes the value |
   |---|---|---|---|
   | Custom only | Custom | No rewrite | Updates the custom property |
   | Built-in only, compatible format | The built-in value, as the custom property | No rewrite | Moves the value to the custom property |
   | Both | Custom | Built-in value preserved untouched, with a warning | Updates the custom property. The built-in value stays and isn't editable through the API for now |

   With no type preference, ambiguity stays explicit: `400 ambiguous_input` listing keys that resolve.
7. **In one PATCH, `set_type` changes the scope of every later op**: `set_properties`, block, view and option ops. Dry run, option prewarming and commit all use the same ordered plan.
8. **Desktop and v1 property creation keep yielding.** A custom Author still gets `author`, not `author_2`.
9. **A simple install guard in shared code.** `InstallBundledObjects` and `createRelation`'s bundled branch refuse to install a built-in property when a live property of the space's own already holds its key. The error names the holder.
   - A built-in that is already live is an idempotent success.
   - Check the whole batch first: the explicit properties and the requested types' dependencies. A refusal writes nothing.
   - Native import and restore, and system provisioning, keep today's behaviour through an explicit caller policy until the imports PR.
   - No restore or resurrection rewrite, no per-space key locks, no tombstone handling.
   - Accepted residual: an older device that syncs a built-in in.
10. **No `stored:<key>` address and no `property_state` receipt.**
11. **A restored custom type named Book overwriting the built-in Book is expected.** Do nothing about it.
12. **One PR into develop under GO-7635**, delivered in the phases of section 4.
13. **Reviews and gates** follow sections 5 and 6.

## 3. Out of scope (deferred)

List of deferred work, with no tickets yet:
- **Cross-space steer for a missing type.** Search the spaces the key can access, name the ones that have the type, and give copy steps. This is the next stage.
- **The decision-6 rule on other surfaces:** typed search, streams and subscriptions, saved queries and curated MCP search. It needs changes in `pkg/lib/database` and `core/subscription`, which every client uses.
- **An imports PR.**
  - An incoming built-in key maps onto the space's own property when the formats match. Otherwise the install is skipped with a warning.
  - Merging two Authors during import comes later still.
- **Tag as a system, always-provisioned property.**
- **Type-change property mapping.**
- **A refused library install** reaches Desktop as `UNKNOWN_ERROR` with a technical message (cosmetic).

If something outside section 2 looks necessary, stop and ask the owner. Don't add it.

## 4. Phases

Start every phase by merging current develop (`git fetch origin && git merge origin/develop`). End it with the review loop in section 5. Commit each phase as `GO-7635 <summary>`.

**Phase 1: install guard (decision 9).**
- **Code:**
  - `core/block/object/objectcreator`: the `installer.go` install loop, the bundled branch in `relation.go`, and the holder lookup the api-key code already does in `apikey.go`.
  - The explicit policy at the native import callers (`core/block/import/common/objectcreator`, `core/block/importv2/adapter`) and at space provisioning (`space/clientspace/space.go`).
- **Tests:**
  - A refused install names the holder and makes zero writes, including a type whose dependency is held when other properties come in the same batch.
  - An already-live built-in succeeds.
  - Import and restore still install the exact identity.
  - Desktop creation still yields.
- **Size:** keep it small. If a finding pushes toward locks, tombstones or resurrection, ask the owner first.

**Phase 2: API v2 stops picking and installing built-ins (decisions 1 to 5).**
- Remove the synthetic candidates and the install points listed in section 1. Type creation from the API recommends live properties only.
- Build decision 2 in from the start. Hidden internal types must match and emit their shipped slug, and hidden properties that keep their slug must emit it.
- An install refusal that reaches the API is a 4xx with an actionable message, never a 500.
- Add the curated `list_types`, and rewrite the steers.
- Then run the suite gate (section 6).

**Phase 3: the type decides, for GET and PATCH (decisions 6 and 7).**
- Write one test per row of the table.
- GET writes nothing.
- `set_type` followed by `set_properties` in one PATCH uses the new type's scope, and the dry run agrees with the commit.

**Phase 4: docs, graders, final review and PR.**
- **Docs:** update `core/api/v2/SKILL.md`, `core/api/v2/markdown/api.md` and `core/api/APIV2*.md`.
- **OpenAPI:** regenerate it with `make openapi` and `scripts/fix_openapi_v2.py`.
- **Graders:** update the `cmd/apiv2eval` graders and the live set_type smoke test that expects an auto-install.
- **Prose tests:** keep the prose-contract tests green (`core/api/openapiprose_test.go`, `TestV2DocumentProse`, `TestV2OpenAPIResponsePolicies`).
- **Gates:** run the final whole-branch review, the suite gate and the live check.
- **PR:** ask the owner before pushing or opening the PR.

## 5. Review loop

**Per phase.** Once the phase builds and its unit tests pass, run three Codex lenses in parallel, read-only.

- **Command:**

  ```
  codex exec --skip-git-repo-check -m gpt-6.2-astra --config model_reasoning_effort="xhigh" \
    --sandbox read-only -C <worktree> "$(cat prompt_<lens>.md)" </dev/null > rev_<phase>_<lens>.md 2> err_<phase>_<lens>.log &
  ```

- **Prompt:** the common header below, then one lens, then the phase scope from section 4.
  - **Common header:** "Review of an in-progress change, read-only. You can't build or run tests, so read the code and the tests. The diff is `git diff <phase-base>..HEAD` plus uncommitted changes. The decisions in docs/ApiV2BuiltinsHandoff.md section 2 are authoritative, and section 3 is out of scope. Report only critical, high and medium defects. Mark each one CONFIRMED (you read the code that shows it) or PLAUSIBLE. Give file:line, a concrete scenario and a minimal fix. Name pre-existing bugs in one line each at the end. Finish with a verdict: ready, ready after fixes, or not ready. Under 1200 words."
  - **Lens A, correctness against the decisions:** does the diff do what the phase requires, and nothing the decisions forbid? Trace the real call paths, partial failures, read-only spaces and concurrency on the paths actually touched.
  - **Lens B, tests and regressions:** do the tests fail on the old behaviour? Were tests that pinned the old behaviour weakened or deleted? Do the mocks mask call order? Grep every other caller, mock, golden file, doc and grader affected (`core/api/wrapper`, `cmd/apiv2eval`, import paths, `space/`).
  - **Lens C, the agent-facing contract and neighbouring systems:** status codes, error codes, messages and steers. Are they truthful, and do they name only tools the caller has? Check OpenAPI and docs consistency, and the effect on Desktop, mobile, sync, import and export, and idempotent replay. Phrase it around correctness and data access. Security-flavoured wording can trip the reviewer's filter.
- **Until clean (owner's choice).** Fix, then review again, until the lenses report no confirmed critical, high or medium finding within scope.
  - The first attempt's phase 1 needed 7 rounds only because the Tag work had been added; that work is out of scope now.
  - A finding about a deferred item or about machinery that's out of scope goes onto the deferred list. Don't fix it.
- **Final review of the whole branch.** Three lenses split by area:
  - shared code: installer, editor, import callers and space;
  - the API v2 service;
  - wrappers, docs, OpenAPI and graders.

  Report only high and critical findings, plus anything on the deferred list that must not wait.

**Triage rules:**
- **Fix now:** a regression against develop on a reachable path, a broken decision, data loss, the wrong property chosen, or a 500 for an expected refusal.
- **Defer:** edge cases in states no user action reaches, cosmetic issues, and pre-existing bugs (these get their own ticket).
- **Ask the owner:** anything that changes a decision or adds scope.
- Before acting on a finding, read the code yourself and name the user action that reaches it. Prefer the smallest fix, or going back to develop's behaviour, over new machinery.

**Codex mechanics:**
- The reviewers can't build or test, so you run every build and test.
- New untracked files don't appear in `git diff`. Run `git add -N <files>` first, or commit the phase and review a commit range.
- Run the lenses in the background, and if an output file is empty, read its error log.
- If you hand code-writing to Codex: `codex exec resume` rejects `--sandbox`. Use `-c sandbox_mode="workspace-write"` with `-c 'sandbox_workspace_write.writable_roots=[...]'` covering GOCACHE, GOMODCACHE and the temp directory.

## 6. Gates

**Unit gate.** Before every review:
- `go build ./...`;
- `go vet` and `gofmt -l` on the touched packages and files;
- `go test -count=1` on the touched packages and on all of `./core/api/...`.

`core/api` tests print about 76 lines of GIN route tables, which hide FAIL lines under `head`. Filter instead:

```
go test -count=1 <pkgs> 2>&1 | grep -E '^(--- FAIL|FAIL|panic|ok )|_test.go:[0-9]+'
```

**anytype-suite gate.** Run it after phase 2 and before the PR. Compare a branch server against a baseline server built from the same develop commit the branch currently contains.

```
make build-server                                   # in the branch worktree -> dist/server
git worktree add ../anytype-heart_base <develop-commit-in-branch>
ln -s ~/anytype/anytype-heart/deps/libs ../anytype-heart_base/deps/libs   # fresh worktrees need this
make -C ../anytype-heart_base build-server
cd ~/anytype/anytype-suite && git fetch && git worktree add ../anytype-suite_gate origin/develop --detach
cd ../anytype-suite_gate && ln -s ../anytype-suite/node_modules node_modules && mkdir -p servers
ln -sfn <path to dist/server> servers/latest && npx vitest run src/api/scenarios > branch.log 2>&1   # ~10 min
# repeat with the baseline server into base.log, then:
grep -E '^ FAIL ' branch.log | sed -E 's/^ FAIL +//' | sort -u > branch.fails   # same for base
comm -23 branch.fails base.fails    # fails only on the branch
```

Notes on reading the result:
- `members/list-members` and `files/delete-file` were flaky once. Rerun a test before you blame it.
- A suite test can pin a steer text this PR changes on purpose; the first attempt hit this in `v2/idempotency/only-2xx-cached-and-concurrency`. Update it in an anytype-suite PR, not in heart.

**Live check before the PR.** Use `cmd/apiv2eval/heartboot` and its gRPC client.
- **Scenario:**
  1. A custom Author created the Desktop way keeps the key `author`.
  2. Creating objects and types through v2 never installs Book.
  3. A library install of Book, whose dependency is the built-in `author`, is refused and names the holder.
  4. GET, PATCH and rename on `author` keep working.
- **Traps:**
  - v2 uses a short space alias, but RPCs need the full space id (take it from `/v1/spaces`).
  - Use test property names that can't collide with existing ones. "Source" collides.

## 7. Pitfalls from the first attempt

1. **Scope creep.** Tag-as-system was added midway. It produced most of phase 1's seven review rounds: archive repair, import matching, featured-Tag restore and format checks. In the end it was cut. New scope means: stop and ask.
2. **The restore and resurrection machinery** fed edge-case findings without end. That covers key locks, batch preflight across tombstones, canonical resurrection, read-only rechecks and unarchive waits. The findings included index-only tombstones, header-only trees, an index write that fails after a commit, and archive lag. Decision 9 leaves all of it out.
3. **Fix instructions introduced bugs.** Three times, a fix brief from the orchestrator added a defect:
   - template reconciliation that queried the wrong index;
   - "return the live type on retry" judged by `sourceObject` alone, so a custom type could come back as Book;
   - passing dependency write failures up to the importer broke its file cleanup.

   Each was fixed by going back to the simpler original behaviour.
4. **Guards for states no user can reach.** An option-cleanup recheck in `core/block/editor/page.go` was added for a restore race and later reverted. Ask which user action reaches a state before guarding against it.
5. **Test fixtures that hide production behaviour:**
   - `smarttest.New` skips `Page.Init` hooks;
   - a mock returned a tree in every case;
   - a blanket `.Maybe()` installer success masked call order;
   - a concurrency fixture returned an index error where production logs it and returns nil.

   Use a recording installer and assert zero calls, and assert NotCalled where order matters.
6. **Unit tests missed regressions that the suite caught.** Live-only resolution dropped the shipped slugs of hidden system types and properties:
   - type documents read back `type: "objectType"`;
   - `POST /objects` with `type: "relation_option"` got a 400;
   - option objects read back `relationKey` instead of `relation_key`.

   That is why decision 2 exists and why the suite runs after phase 2.
7. **A long-lived branch on a busy area.** In about two weeks, develop added about 28k lines to `core/api/v2/service`, and several of those commits rewrote the same resolver (GO-7612, GO-7614, GO-7615, GO-7631). Merging back gave 119 conflict hunks in 32 files, which is why this redo exists. Merge develop at the start of every phase, keep phases short, and open the PR promptly.
8. **A stale suite baseline.** The baseline must come from the same develop commit as the branch. Against an old baseline, failures caused by routes added later looked like branch failures.
9. **Repo traps:**
   - `go mod tidy` drops the pinned `swaggo/swag/v2` that `make openapi` needs; restore `go.mod` and `go.sum` from the parent commit.
   - Always run `go test` with `-count=1`.
   - In zsh, quote `"${REV}:path"`, because `$REV:c` is a modifier.

## 8. Reference: the first attempt (local only, not pushed)

The first attempt is in worktree `~/anytype/anytype-heart_bundledinstall`, branch `go-7635-apiv2-no-bundled-fallback`, based on `cfed14bd9`. Read it for ideas and tests. Don't port its hunks, because develop has rewritten the same code since.

| Commit | What | Use |
|---|---|---|
| `b722ca53f` | Full install guard | Take only the holder check and the error type. Leave the locks, preflight-over-tombstones and resurrection |
| `94b8c3cb3` | Live-only v2 resolution | Ideas only, as develop's resolver has changed |
| `bb4dabbec` | Cross-space steer and curated `list_types` | Take `list_types`. The cross-space part is deferred |
| `506647124` | The type decides (`property_binding.go`) | Take the GET/PATCH parts. The search, stream and `pkg/lib/database` parts are out of scope |
| `bd426fa8f`, `22d9a3c9d` | Docs, graders, final review fixes | Read for the doc and grader touch points |
| `f9ad7cd48` | Reverts the option-cleanup recheck | Pitfall 4 |
| `19dc58611` | System types and properties keep their shipped slugs | Port the idea (decision 2) |

## 9. Ground rules

- **No customer or incident details anywhere:** code, comments, docs, commits, the PR or Linear. Describe the bug generically, as in section 1.
- **Commit prefix** `GO-7635`. The PR targets `develop`.
- **Ask the owner before** pushing, opening the PR, changing Linear, or changing scope.
- **Follow the repo CLAUDE.md:**
  - wrap every returned error as `fmt.Errorf("operation: %w", err)`;
  - write tests with the fixture pattern, `want` structs and testify.
