# Activity feed plan

Status: implemented 2026-11-29 (`cmd/activity.go`, mock tests only). Live verification after release is still to do.

## Goal

Two commands over Slack's Activity inbox.

- `slack activity list` lists activity items, unread only by default.
- `slack activity clear <key>...` clears individual items (the "Clear" action in Slack's Activity view).

## What was measured

Moved to `docs/activity.md`.

## Design

### slack activity list

```
slack activity list [flags]
  --limit          Page size, 1-50 (default: 20)
  --cursor         Continue from previous page
  --all            Fetch all pages
  --include-read   Include read items
  --cleared        List cleared items instead
  --type           Only these types (repeatable)
```

`--all` already means "fetch all pages" on every list command, so read items are `--include-read`, matching `saved list --include-completed`.

- Session client only (`cli.NewSessionClient`), no two-client split: the feed and the name enrichment both work on the org token, as with a bare `saved list`.
- Request: `mode=chrono_v1`, `is_activity_inbox=true`, `limit`, `types`, `cursor`, plus `unread_only=true` unless `--include-read` or `--cleared`, plus `archive_only=true` under `--cleared`.
- Default `types` is the 29 measured names in one package-level slice. `--type` replaces it and is checked against the same slice before any request (`invalid_input` naming the valid types).
- `--limit` outside 1-50 is `invalid_input` (0 and negatives included, as on `draft list`). `--all` with `--cursor` is `invalid_input`.
- `--cleared` with `--include-read` is accepted: cleared items are listed read and unread either way. Repeated `--type` values are deduplicated in first-seen order.
- Streams through `streamPages`. `activity.feed` is a read, so it rides `api.FetchPage`'s retry.
- Row: `key`, `type`, `ts` (`feed_ts`), `is_unread`, `is_cleared` (`is_archived`), `is_bot` when Slack sent a boolean, then per type whichever of these the item carries: `channel_id`, `message_ts`, `thread_ts`, `user_id` (author, reactor, or inviter), `reaction`, `unread_count`. `channel_name` and `user_name` come from standard output enrichment.
- An item of a type the CLI has no extractor for still prints `key`, `type`, `ts`, and the flags. Extraction decodes into a struct with optional pointers, never fails a page.

### slack activity clear

```
slack activity clear <key>...
```

Slack answers ok for a key that names nothing, so the CLI must find the item before it writes.

1. Parse each key's type from its prefix (longest known type followed by `-` or `.`). No match is `invalid_input` before any request.
2. Look up each key in the feed with `types=<that type>`, read and unread, pages of 50, at most `activityLookupMaxPages` (20) pages. Group keys by type so one walk serves every key of a type, and stop a walk when its keys are all found.
3. A key not found there is looked up once more under `archive_only=true` with the same bound.
4. Found live: `activity.archive` with the item's `type`, `key`, `feed_ts`, through `RetryInternalForm` (it sets state and is idempotent). Row `{key, status:"cleared"}`.
5. Found cleared: no write. Row `{key, status:"already_cleared"}`.
6. Found nowhere with both walks exhausted: row `{key, error:"activity_not_found"}`, exit 1 as `*output.ExitError`.
7. Found nowhere and a walk stopped at the page cap: row `{key, error:"activity_lookup_incomplete"}` with a hint, exit 1. A capped walk never reports `activity_not_found`.

All lookups finish before the first write, as in `channel invite`. Every lookup failure and every `activity.archive` failure aborts through `abortWithTrailer`: no archive error has been measured as local to one item, so none marks a row. Rows print in input order. A duplicate key gets one lookup and one archive call, and each of its rows carries the same status.

No `unclear` command in this change. `activity.unarchive` is measured and can be added on request.

### Errors

- Bot token: `session_token_required` from `NewSessionClient`, as on the other internal commands.
- `invalid_arguments` from the feed (a type this account does not serve) surfaces through `cli.ClassifyError` with Slack's message in `detail`.

## Files

- `cmd/activity.go` - `ActivityCmd`, `ActivityListCmd`, `ActivityClearCmd`, the feed fetch, the row builder, the key parser.
- `cmd/activity_test.go` - mock tests with a feed mux that models the measured behavior, including ok for an unknown key on archive.
- `cmd/root.go` - register `Activity`.
- `SPEC.md` - `### activity` section, and add `activity.feed`/`activity.archive` to the internal API lists under Rate Limiting.
- `skills/slack-cli/SKILL.md` - document both commands. `cmd/skill_test.go` if it pins command coverage.
- `docs/activity.md` - the measurements, moved out of this plan.
- `CLAUDE.md` - endpoints under "Internal Slack APIs", `activity.go` under project structure, an "Activity" subsection under "Architecture decisions".

## Tests to write first

- Default list sends `unread_only=true`, `mode=chrono_v1`, `is_activity_inbox=true`, and the full type list. `--include-read` drops `unread_only`. `--cleared` sends `archive_only=true`.
- `--type` narrows `types`. An unknown type is `invalid_input` with zero requests.
- `--limit` 0, -1, and 51 are `invalid_input` with zero requests. 1 and 50 pass.
- Repeated `--type` values are sent once.
- Row shape for each measured item type, and for an unknown type.
- Cursor continuation and `--all` across two pages, with the trailer.
- A mid-stream failure keeps the trailer contract (`assertFatalPage`).
- Clear: found live sends `type`, `key`, `ts` and prints `cleared`. Found cleared makes no archive call. Not found makes no archive call, prints the error row, exits 1. A malformed key makes zero requests. Two keys of one type share one walk. A walk that stops at the page cap reports `activity_lookup_incomplete`, not `activity_not_found`.
- Clear with keys of two types prints rows in input order. A failed lookup makes zero archive calls. An archive failure after one success keeps the first row and ends with the abort trailer and `error_count`. A duplicate key makes one archive call and prints two rows.
- Mutation-check the "no archive call for an unknown key" guard.

## Live verification after release

With the installed binary: `slack activity list`, `--include-read`, `--cleared`, `--type at_user`, and `slack activity clear` on one already-read item, confirmed under `--cleared`. Un-clear it afterwards with the probe module.

## Commit

One `feat:` commit for both commands, or two if the agent lands list first.

## Codex review, 2026-11-29

Accepted: a capped lookup is `activity_lookup_incomplete`, every archive error aborts, `--limit` rejects both bounds, duplicate keys share one write, `--type` is deduplicated, and the extra clear tests.

Rejected: archiving an item already found cleared, to cover another client un-clearing it mid-command (no write is needed for the state the lookup saw). Renaming `ts` to `feed_ts` and `user_id` to role-specific names (`ts` and `user_id` are the keys output enrichment derives `ts_iso` and `user_name` from, and `type` says which role the user has).

## Implementation notes, 2026-11-29

- For `thread_v2`, `latest_ts` prints as `message_ts` and `thread_ts` stays `thread_ts`.
- `feed_ts` decodes from a string or a bare number, because its encoding was not recorded.
- A key must have at least one character after the type and its separator. `at_user-` is `invalid_input`.
- Error rows carry `detail` and `hint` beside `key` and `error`.
- A lookup failure aborts with a trailer and zero rows, `error_count` absent.
