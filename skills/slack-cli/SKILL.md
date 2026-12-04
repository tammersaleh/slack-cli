---
name: slack-cli
description: "Read and manage Slack: messages, threads, channels, users, files, search, saved items, the Activity inbox, drafts, sidebar sections, Slack Lists, and handing the user a table they can paste into Slack. Load this BEFORE running any `slack` command - the CLI has its own grammar (`slack thread list`, `slack message get`, `slack channel list --query`), NOT Slack Web-API method names (no `conversations.replies`, `channel find`, `message read`)."
argument-hint: ""
allowed-tools:
  - Bash(slack *)
---

# Slack CLI

CLI for Slack. JSONL output (one JSON object per line). All commands end with
a `_meta` trailer: `{"_meta":{"has_more":false}}`. A trailer carrying an
`error` field means the output above it is incomplete - see Pagination.

Requires the `slack` binary on PATH. If `command not found`, install it:
`brew install tammersaleh/tap/tammersaleh-slack-cli` (macOS) or
`go install -tags http2legacy github.com/tammersaleh/slack-cli/cmd/slack@latest`.

Auth is pre-configured. If you get `not_authed`, tell the user to run
`slack auth login`.

## Grammar

This is a purpose-built CLI, **not** the Slack Web API. Don't reach for
Slack method names from memory - they hit a bare `Usage:`. The recurring
wrong guesses and their real forms:

| Instead of | Use |
|---|---|
| `slack conversations replies <channel> <ts>` | `slack thread list <channel> <ts>` |
| `slack channel find <name>` | `slack channel list --query <name>` |
| `slack message read <channel> <ts>` | `slack message get <channel> <ts>` |
| `slack message list <channel> --thread <ts>` | `slack thread list <channel> <ts>` |

When unsure of a command's shape, run `slack --help` or
`slack <group> --help` rather than guessing.

## Output

Every command writes JSONL to stdout. Filter fields with `--fields id,name`.
Suppress stdout with `--quiet`. Errors go to stderr as JSON.

## Errors

Every fatal error on stderr is one JSON object:

- `error` - stable code (e.g. `channel_not_found`)
- `detail` - human-readable context
- `hint` - runnable recovery command, when available. **Read this and do what it says.**
- `input` - the specific input that failed (channel, user, ts, draft id, ...)
- `endpoint` - Slack API endpoint, only on upstream API failures

Common errors and their recovery:

| `error` | What to run next |
|---|---|
| `not_authed` | `slack auth login --desktop` (or `slack auth login` for OAuth) |
| `channel_not_found` | `slack channel list --query <partial>` (searches every page you're in); add `--include-non-member` for channels you haven't joined, then check `filter_exhaustive` |
| `invalid_auth`, `rate_limited`, `timeout`, `enterprise_is_restricted`, ... while resolving a channel or user name | The lookup failed; the channel or user may well exist. Do not treat it as missing. Fix the cause the `hint` names (re-auth, wait, raise `--timeout`) and rerun, or pass the ID |
| `user_not_found` | `slack user list --all --query <partial>` (needs `--all`; check `filter_exhaustive`) or `slack user info <id-or-email>` |
| `ambiguous_user` | The name matches several people. Nothing was picked and nothing was written. Read `candidates` (each has `id`, `name`, `title`), choose one, and rerun with `@<name>` (the handle) or the `id`. If you cannot tell which person is meant, ask the user |
| `draft_not_found` | `slack draft list` (add `--include-sent` / `--include-deleted` for hidden ones) |
| `draft_already_sent` | `draft update` on a draft the user already sent. Nothing was written. Stop tracking the id; do not recreate the draft unless a new message is wanted |
| `draft_lookup_incomplete` | The id is not an unsent draft the CLI can see: it is absent from the newest 100 drafts and from Slack's active drafts. It may be a sent or deleted draft older than the newest 100, or not exist. Do not recreate it on this evidence; ask the user to check the Drafts panel |
| `section_not_found` | `slack section list` |
| `activity_not_found` | From `activity clear` or `activity unclear`. `slack activity list --include-read` for current keys (`--cleared` for cleared ones). Nothing was written for that key |
| `activity_lookup_incomplete` | The key was not in the newest 1000 items of its type. Nothing was written. Re-list for a current key, or ask the user to change it in Slack |
| `thread_not_found` | `slack message list <channel> --has-replies` to find threads |
| `invalid_timestamp` | RFC 3339, `YYYY-MM-DD`, or raw Slack ts (`1713300000.123456`). Match the `hint`. |
| `invalid_blocks` / `missing_blocks` | Pipe Markdown with `--markdown`, or Block Kit JSON whose top-level blocks are `rich_text`, `header`, or `divider`. See draft docs below. A draft with `--file` needs no body. |
| `rate_limited` | Exit 3. Pages are retried automatically; if it still fails, resume from `_meta.next_cursor` after a wait. `user info` lookups, internal reads (`section list`, `draft list`, `saved counts`, `channel managers`), the name lookups in `section channels`/`find`, `section move`/`rename`/`emoji`, and `activity clear`/`unclear` are retried too. Other single-shot commands (`message get`, `reaction list`, `channel info`, `file info`) and creates and draft and list writes are not: wait (`detail` names Slack's `Retry-After` when it sent one) and rerun. Slack's raw `ratelimited` string is always reported as `rate_limited` |
| `pagination_error` | Slack returned a repeated cursor or a thread page that cannot continue in reply order. Check the trailer. |
| `invalid_cursor` | The cursor is void. Rerun without `--cursor`; a cursor only works for the same command, flags, and workspace that produced it |
| `search_page_limit` / `file_page_limit` | The run asked for a page above 100, the last one Slack serves (10,000 results at `--limit 100`). Terminal, no cursor. Search: split the query with `before:`/`after:` and run each window with `--all --limit 100`. `file list`: narrow with `--channel`, `--user`, or `--types` |
| `timeout` | The `--timeout` budget expired. Raise it, drop it, or resume from `_meta.next_cursor` |
| `http_error` | Slack answered with a non-200. Read `detail` for the status; usually transient, so wait and resume |
| `parse_error` | The response was not JSON. Check for a proxy or captive portal intercepting `slack.com` |
| `unknown_error` | The CLI did not recognize the failure. Read `detail` on stderr |

Per-item errors in bulk commands (e.g. `slack channel info X Y Z`)
go to stdout inline as `{"input":..., "error":..., "detail":..., "hint":...}`
rows and set `_meta.error_count` in the trailer. Exit code is 1.

### Exit codes

- 0 - success
- 1 - general error (including partial failure in bulk commands)
- 2 - authentication required, not authed, or `missing_scope` (read the `hint`: re-login fixes an OAuth token, not a desktop session token)
- 3 - rate limited
- 4 - network error

## Commands

**Prefer URLs.** Default to passing a Slack URL whenever you have one - a
message permalink, channel link, user profile link, or file link. It's the most
reliable input and it's what the examples below use. `search` and `saved list`
rows carry a `permalink`, the human often pastes a link, and `slack message
permalink` mints one on demand, so the usual loop is *discover → take the
`permalink` → act on it*.

A message permalink fills both the channel and the timestamp at once for
`message get`, `reaction list`, and `thread list`, and several may target
different channels in a single call; a link to any reply resolves to its parent
thread. `file info`/`download` take file links, including Slack List links
(`/lists/<team>/<F…>` - a list is a file).

IDs (`C…`/`U…`/`F…`), `#channel`/`@user` names, and emails work anywhere a URL
does - reach for them when you don't have a link (see Channel and User
Resolution). A URL of the wrong kind (a user link where a channel is expected)
is rejected as `invalid_input`.

### Messages

```
slack message list <channel> [--limit N] [--all] [--cursor C] [--after TS] [--before TS] [--unread] [--has-replies] [--has-reactions]
slack message get <channel> <ts>...
slack message get <message-url>...
slack message permalink <channel> <ts>...
```

Time bounds accept RFC 3339, `YYYY-MM-DD`, or raw Slack ts.
`--unread` uses the channel's last_read marker (mutually exclusive
with `--after`).

Output is newest first in every mode, across pages and under `--all`,
including `--after` alone and `--unread`. So `--limit N` is the newest N
messages in the window. To read forward from a point (`--after X`, or
catching up with `--unread`), use `--all` and read the output bottom up,
or page with `--cursor` until `has_more` is false: the messages just
after the bound come last. A walk is a snapshot from its first page.
Messages posted later are not in it. Rerun to see them. A `--cursor`
resume must repeat the same `--after`/`--before`/`--unread`. `--has-replies` is a client-side filter - use it
to find threads worth exploring with `slack thread list`.

Examples:

```
slack message get https://acme.slack.com/archives/C01ABC/p1709251200000100
slack message get <perma-a> <perma-b>                      # several at once, may span channels
slack message list https://acme.slack.com/archives/C01ABC --limit 50
slack message list https://acme.slack.com/archives/C01ABC --after 2026-04-01 --has-replies
```

### Threads

```text
slack thread list <channel> <ts> [--limit N] [--all | --cursor TS]
slack thread list <message-url> [--limit N] [--all | --cursor TS]
```

Use `slack message list --has-replies` to find thread parents.  A reply permalink also resolves to its parent thread.

Replies are oldest first.  The first page includes the parent and up to `--limit` replies (default 50, max 200).  Use `--all` for the whole thread.  To continue one page at a time, pass `_meta.next_cursor` as `--cursor` for the same thread.  The cursor is the last reply's timestamp.  Resumed pages contain only replies.

```bash
slack thread list https://acme.slack.com/archives/C01ABC/p1709251200000100 --all
```

### Search (requires user token)

```
slack search messages <query> [--limit N] [--all] [--cursor N] [--sort timestamp|score] [--sort-dir asc|desc]
slack search files <query> [--limit N] [--all] [--cursor N] [--sort timestamp|score] [--sort-dir asc|desc]
```

`--limit` is the page size: default 20, max 100, and a larger value is
`invalid_input`.

For an exhaustive sweep use `--all --limit 100`. Do not split a query into date
windows by hand to get past the page size: `--all` already pages through it.

`next_cursor` is a page number for search (`"2"`, `"3"`), not an opaque token,
so `--cursor 5` is safe to write by hand. Pages run 1 to 100.

One query reaches at most 10,000 results (100 pages at `--limit 100`, only
2,000 at the default 20). Past that the run ends with
`{"_meta":{"has_more":false,"error":"search_page_limit"}}`, exit 1. The rows
above the trailer are real. That is the one case for date windows: split the
query with `before:`/`after:` and run each window with `--all --limit 100`.

The trailer carries `total`, Slack's own count of the result set. Zero rows
with `"total":0` means Slack said nothing matched. On a run started without
`--cursor`, a clean `--all` that printed fewer rows than `total`, or zero rows
beside a nonzero `total`, is missing rows: rerun before concluding anything.

Query supports Slack's search modifiers. Combine freely:

- `in:#channel` - only this channel (also works with names, `in:@user` for DMs)
- `from:@user` - messages posted by this user
- `to:@user` - DMs to this user
- `@user` above may be a handle, display name, real name, email, or ID; the
  CLI resolves it and sends Slack `<@Uxxx>`. Multi-word names work unquoted
  (`from:@Alice Adams`) or quoted (`from:"Alice Adams"`). An unknown name
  fails with `user_not_found` rather than an empty result, and a name several
  people share fails with `ambiguous_user` and lists them: rerun with
  `from:@handle` or `from:<@Uxxx>`. Any other error
  here (`rate_limited`, `invalid_auth`) means the user directory could not be
  read, not that the person is unknown.
- Repeated `from:` modifiers are ORed by Slack: `from:@alice from:@bob` returns
  both people's messages. Add `--trace` to see the query as sent (the
  `search_query` event on stderr), with each name resolved to its `<@Uxxx>`.
- `after:YYYY-MM-DD` / `before:YYYY-MM-DD` / `on:YYYY-MM-DD` / `during:month`
- `has:link` / `has:pin` / `has:reaction` / `has:file` / `has:image`
- `has::eyes:` - has a specific emoji reaction (emoji code with its colons);
  `has:my::eyes:` - you reacted with it
- `is:thread` - messages in threads; `is:saved` / `is:dm` / `is:mpdm`

Example: `"deploy blocker in:#general from:@alice after:2026-01-01"`

Results are sorted by timestamp, newest first, unless `--sort score`. Each hit
includes `channel` (object with `id`/`name`), `user`, `ts`,
`text`, and `permalink`.

### Channels

```
slack channel list [--limit N] [--type all|public|private|mpim|im] [--query STR] [--include-non-member]
slack channel info <channel>...
slack channel members <channel> [--limit N]
slack channel managers <channel>                       # "Managed by" users (session token)
slack channel create <name> [--private]                # create one channel
slack channel invite <recipient>...                    # add users to channels
slack channel kick <recipient>...                      # remove users from channels
```

Defaults to conversations you're in, all types (including group DMs and DMs).
Add `--include-non-member` to expand to channels you haven't joined; narrow
with `--type`.

`--include-non-member` reads the whole workspace and is much slower - hundreds
of rate-limited requests and minutes of wall clock on a large org, against a few
seconds for the default. Use it only when the channel you want is one you
haven't joined. Pass `--limit 200` with it: Slack drops archived channels after
picking the page, so a page comes back around a quarter the size you asked for,
and the default 100 doubles the number of requests.

Two fields behave differently on the default path: `is_member` is always `true`
(that's what makes a conversation yours) except on `im` rows, where Slack reports
no membership at all, and `num_members` is absent - use `channel info` for a
member count. Both are reported verbatim under `--include-non-member`.

`--has-unread` reads unread state from the internal `client.counts` endpoint, so
it needs a session token (and `SLACK_WORKSPACE_ORG` on Enterprise Grid); with a
bot token it fails `session_token_required`. Matching rows carry `has_unreads`,
`mention_count`, and `last_read`.

`--query` and `--has-unread` are client-side filters. On the default path they
search every page, so a match is never missed. Under `--include-non-member` or
`--cursor` they filter only one page. The trailer's `filter_exhaustive` says which
happened - **an empty result with `filter_exhaustive:false` does not mean nothing
matches**, it means the filtering was partial. `user list --query` never widens on
its own; pass `--all` there.

Examples:

```
slack channel list --query ext-                        # find customer channels
slack channel list --type private                      # private channels only
slack channel list --include-non-member --query ext-   # slow; channels you haven't joined
slack channel info https://acme.slack.com/archives/C01ABC --fields id,name,topic
slack channel create eng-leads --private                 # then: slack channel invite '#eng-leads' @alice @bob
slack channel invite @alice '#eng-a' '#eng-b' '#eng-c'   # one person, many channels
slack channel kick '#eng-a' @alice @bob                  # many people, one channel
```

`create` makes one channel and prints it in the `channel info` shape (`id`,
`name`, `is_private`, ...). You are the only member, and there is no topic or
invite flag: run `channel invite` next. Names are lowercase letters, digits,
hyphens, and underscores, 80 characters at most. Slack rejects anything else
(`invalid_name_specials` for uppercase or spaces) and the CLI does not rewrite
the name. `name_taken` means some channel holds the name, including a private
or archived one you cannot see. The request is sent once and never retried:
after `rate_limited`, `timeout`, `network_error`, `http_error`, `parse_error`,
or `unknown_error`, run `slack channel info '#name'` before trying again,
because the channel may exist. Any other error means nothing was created. Never read
`credentials.json` or call `conversations.create` by hand.

`invite` and `kick` take mixed recipients: `@name`, an email, a `U…` id, or a
profile URL is a person; everything else is a channel. Every recipient resolves
before the first write, so a typo changes nothing. One row per (channel, user)
pair with `status` (`invited`/`kicked`, or `already_in_channel`/`not_in_channel`
when nothing needed doing - exit 0, safe to re-run) or `error` (exit 1, the run
continues). A systemic error aborts with `has_more:true` in the trailer; rerun
the same command to finish. Both work with a desktop session token, private
channels included.

### Users

```
slack user list [--limit N] [--query STR] [--presence]
slack user info [--full] <user>...
slack user manager-chain [--manager-field LABEL] <user>...
```

User arguments accept IDs (`U...`), emails, or `@name` (handle, display
name, or real name). See Channel and User Resolution for how a shared
name is settled and when an email lookup can fail.

Use `--full` whenever you need to know anything about a person beyond
their name. Plain `slack user info` returns `profile.fields: []` - it does
NOT include title, manager, department, or any org data. `--full` fetches
the custom profile fields and adds a top-level `custom_fields` object
(keyed by snake_case label: `manager`, `title`, `division`, `department`,
`employee_id`, etc.). The Manager field is a user ID, resolved to a name in
`value_name`. For "who is X / what's their role / who do they report to",
reach for `--full` first.

A deactivated account's row has `deleted: true` and an empty `real_name`.
On `user info` and `user manager-chain`, `deleted: true` survives `--fields`,
so a blank name beside `deleted: true` means "old account", not a failed
lookup. The person may have a newer account: search by name with
`slack user list --all --query <name>`. A live account's `manager-chain` row
has no `deleted` key.

`manager-chain` walks the reporting line upward (one row per level, to the
top). Traversal is upward-only - Slack exposes no reliable direct-reports
data. `--full` and `manager-chain` need the `users.profile:read` scope;
desktop auth has it, older OAuth tokens must re-auth.

Check the trailer on a bulk `user info` or `manager-chain` run. Slack
rate-limits `--full` profile lookups after a few calls. The CLI retries, but a
long list can still stop early, and then stdout ends with
`{"_meta":{"has_more":true,"error":"rate_limited"}}` (exit 3). The rows
printed are good; inputs with no row were never looked up, not missing. Wait
(about 15 seconds has worked) and rerun only those inputs. An error row with a
code other than `user_not_found` means the lookup failed, not that the user
does not exist.

`user info`, `user manager-chain`, `status get`, `presence get`, `dnd info`,
and `channel info` resolve every name before printing. If that lookup fails,
stdout is only `{"_meta":{"has_more":true,"error":"<code>"}}` and the exit
code is the failure's (2 auth, 3 rate limit). No input was looked up: rerun
the whole command. `user_not_found` and `channel_not_found` rows mean the
lookup worked and nothing matched. An `ambiguous_user` row means the name
matched several people: pick one from its `candidates` and rerun that input
with the handle or ID.

Examples:

```
slack user info --full @alice                         # title, manager, dept, etc.
slack user info --full @alice | jq '.custom_fields.manager.value_name'
slack user manager-chain @alice                       # full reporting line up
slack user info https://acme.slack.com/team/U01ABC    # by profile link
slack user list --all --query alic                    # find by partial name (--all searches every page)
slack user info @alice U01XYZ alice@example.com   # or name / ID / email (incl. bulk)
```

### Files

```
slack file list [--limit N] [--all] [--cursor N] [--channel CH] [--user UID] [--types images,pdfs]
slack file info <file-id-or-url>...
slack file download <file-id-or-url> [-o path]
```

`file list` pages like search: `next_cursor` is a page number, `total` in the
trailer is Slack's count, and pages stop at 100 (`file_page_limit`).

### Lists (requires session token)

A Slack List is a file; pass its `F…` id or `/lists/<team>/<F…>` URL.

```
slack list find <title>                  # one row per matching list; titles collide, so pick an id yourself
slack list info <list>                   # title, description, icon, limits (archived_row_count = hidden rows)
slack list schema <list>                 # one row per column: column_id, key, name, type, choices
slack list records <list> [--limit N] [--all] [--view VIEW_ID] [--raw]
```

`list records` rows put record metadata at the top level and column values
under `fields`, keyed by column display name (duplicates get `_2`, `_3`).
Every column is present, `null` when unset. Select columns are arrays of
labels, user columns arrays of ids, text columns Slack's rendered mrkdwn. The
`_meta` trailer carries `row_count` and `archived_row_count`; archived records
are never returned. `list_schema_mismatch` means the list changed mid-read -
rerun. Row order is not promised.

```
slack list create <name> [--description D] [--icon rocket] [--column SPEC]...
slack list update <list> [--name N] [--description D] [--icon E]
slack list column add <list> SPEC...
slack list column rename <list> <column> <name>
slack list column set-choices <list> <column> CHOICE...   # whole set; matching labels keep their value and color
slack list column delete <list> <column>
slack list record add <list> COLUMN=VALUE...                # or pipe {"Column":value} JSON on stdin
slack list record update <list> <record-id> COLUMN=VALUE...  # empty value / null clears select and user cells
```

`SPEC` is `NAME:TYPE[:CHOICE,CHOICE...]` (types: text, rich_text, select,
multi_select, date, user, checkbox, number, link, email, channel; choices only
for select types). `<column>` is a key, column id, or display name;
`ambiguous_column` means use the id. Rows are the server's returned state.
`list create` validates everything first, then creates, adds columns in
order, sets the icon; a failure after creation emits a partial row with
`failed_step` and a `hint` holding the commands that finish the list. The
list is never deleted - check the row, finish with `list column add` /
`list update --icon`.

`record add` and `record update` take `COLUMN=VALUE` pairs (split on the
first `=`) or one JSON object on stdin, never both. Values: text as a string,
select by label or value (`invalid_choice` otherwise), checkbox `true`/`false`,
number, date `YYYY-MM-DD`, user `@name`/email/id, channel `#name`/id, email,
`http(s)` URL. Everything is validated before the call because Slack silently
drops unknown columns and stores unknown select values. `multi_select` only on
`update` (comma-separated, or a JSON array when a label holds a comma). The
row is the full server record, same shape as `list records`.

### Reactions

```
slack reaction list <channel> <ts>...
slack reaction list <message-url>...
```

### Pins and Bookmarks

```
slack pin list <channel>
slack bookmark list <channel>
```

### Saved Items (requires session token)

```
slack saved list [--limit N] [--all] [--enrich] [--include-completed]
slack saved counts
```

`--limit` is the page size, 1-50 (default 20). Above 50 is `invalid_input`. Use
`--all` for every saved item.

### Activity (requires session token)

The Activity inbox: mentions, thread replies, reactions, DMs, invites.

```
slack activity list [--limit N] [--all] [--include-read] [--cleared] [--type TYPE]...
slack activity clear <key>...
slack activity unclear <key>...
```

`activity list` shows unread items, newest first. `--include-read` adds read ones. `--cleared` lists cleared items instead. `--limit` is 1-50 (default 20). `--type` narrows by item type and repeats: `at_user`, `at_user_group`, `at_channel`, `at_everyone`, `thread_v2`, `dm`, `mpdm`, `bot_dm_bundle`, `message_reaction`, `keyword`, `internal_channel_invite`, `quietly_added_to_channel`, and others listed in `slack activity list --help`. An unknown type is `invalid_input`.

Rows are `key`, `type`, `ts`, `is_unread`, `is_cleared`, plus whichever of `channel_id`, `message_ts`, `thread_ts`, `user_id`, `reaction`, `unread_count` the item has. `user_id` is the author of a mention, the reactor of a `message_reaction`, or the inviter. For `thread_v2`, `message_ts` is the latest reply. Rows have no message text: follow up with `slack message get <channel_id> <message_ts>` or `slack thread list <channel_id> <thread_ts>`.

`activity clear` removes items from the inbox (the "Clear" button). Clearing an unread item also marks it read. Pass `key` values exactly as `activity list` printed them. Clear only what the user asked to clear. Rows are `{key, status}` with `cleared` or `already_cleared`. A key the feed does not hold is an `activity_not_found` error row, exit 1, and nothing is written for it. `activity_lookup_incomplete` means the key was not among the newest 1000 items of its type, so the CLI could not confirm it exists and wrote nothing: re-list to get a current key. Any Slack failure aborts with `{"_meta":{"has_more":true,"error":...}}`: rerun the same command.

`activity unclear` puts cleared items back in the inbox. Take the keys from `slack activity list --cleared`. Rows are `{key, status}` with `uncleared`, or `not_cleared` for an item that was already in the inbox. Error rows and aborts are the same as for `activity clear`. It does not restore unread: an item cleared while unread comes back as read, so look for it with `--include-read`.

### Sidebar Sections (requires session token)

```
slack section list
slack section channels <section-id>
slack section find <pattern>
slack section move --channels ID,ID --section ID
slack section move --channels ID,ID --new-section "Name" [--emoji NAME]
slack section create <name> [--emoji NAME]
slack section rename <section-id> <new-name>
slack section emoji <section-id> <emoji>
```

Emoji values are bare names as `section list` shows them (`heart`,
`wave::skin-tone-2`, a custom emoji name). `:heart:` is unwrapped for you;
anything else Slack rejects is `emoji_invalid`. `section emoji ID ""` clears.
`rename` and `emoji` each change one field - run both to change both.

`section list` rows are `id`, `name`, `emoji`, `type`, `channel_count`, and
`channel_ids` (the section's channel IDs in Slack's order, `[]` when empty).
One `section list` call enumerates every section's channels: do not loop
`section channels` over the sections unless you need names.

`section channels` and `section find` rows are `id`, `name`, `is_archived`
(`find` adds `section_name`, `section_id`). `name` is never the channel ID. A
channel Slack could not show (`channel_not_found`) keeps its row with
`enrich_error` and no `name`, the trailer has `error_count`, and the exit is 1.
`find` emits those rows whatever the pattern, since it cannot tell whether
they match: drop rows with `enrich_error` to get the real matches. Any other
lookup failure (rate limit after retries, auth) prints no rows, a
`{"_meta":{"has_more":true,"error":...}}` trailer, and fails: rerun. A DM in a
section has `"name":""`.

`section channels <id> --fields id` makes no per-channel lookup: one request,
never rate limited by section size. It also checks no channel, so a channel
Slack cannot show is a plain `id` row at exit 0. Use it when ids are all you
need. `--fields id,enrich_error` keeps the lookups and marks those channels.

### Drafts (requires session token)

Stage unsent messages. The CLI never sends - the human sends from the
Slack app. The body is piped on stdin: Markdown with `--markdown`
(preferred), or Block Kit JSON.

```
slack draft list [--include-sent] [--include-deleted] [--limit N]
slack draft create <recipient>... --markdown [--print-payload] [--thread TS [--broadcast]] [--at RFC3339] [--table FILE] [--file PATH]... < body.md
slack draft create <recipient>... [--thread TS [--broadcast]] [--at RFC3339] [--table FILE] [--file PATH]... < payload.json
slack draft create <recipient>... --file PATH [--file PATH]...        # file-only draft, no stdin
slack draft update <draft-id> [--markdown [--print-payload]] [--at RFC3339] [--clear-schedule] [--table FILE] [--file PATH]... [--no-files] [< body]
slack draft delete <draft-id>...
```

#### Files on drafts (`--file`)

`--file PATH` uploads a local file and attaches it to the draft. Repeat it
for several files (kept in flag order). The file stays private to the user
until they send the draft. A file is content by itself, so
`slack draft create @alice --file report.pdf` with no stdin is a valid
file-only draft.

```bash
cat body.md | slack draft create '#general' --markdown --file report.pdf
slack draft update Dr01234 --file v2.pdf     # REPLACES the draft's files with v2.pdf
slack draft update Dr01234 --no-files        # removes every file from the draft
```

On `update`, no file flag keeps the draft's files. `--file` replaces the
whole list, it does not append: pass every file the draft should end up
with. `--no-files` clears it and is refused (`invalid_blocks`) on a
file-only draft unless the same update pipes a body. Neither flag deletes
the displaced files from Slack, and `draft delete` leaves a draft's files in
place.

Every draft row carries `file_ids` (always an array, `[]` for none) and,
when the files still exist, `files`: `[{id, name, title, size, filetype,
mimetype}]` in the same order. An id in `file_ids` with no entry in `files`
is a file that was deleted. Confirm an attachment by reading `files` on the
row the command printed.

A path must be a readable, non-empty regular file, else `invalid_input`
before any request. `--file` cannot be combined with `--print-payload`. If
the upload or the draft write fails, read the error's `detail`: when Slack
refused the draft the CLI already deleted the files it uploaded, and when the
outcome is unknown (`timeout`, `rate_limited`, `http_error`) it left them in
place and names their ids. In that case run `slack draft list --limit 100`
to see whether the draft exists before retrying, or the retry uploads a
second copy. The CLI cannot delete a file. Tell the user about any id the
`detail` names.

The Drafts panel shows a file-only draft as "No message" with its file icons. It sends as a message carrying the files.

`draft list` prints the drafts that are neither sent nor deleted, most
recently updated first, including ones older than Slack's 100-draft page. The
trailer's `suppressed_sent` and `suppressed_deleted` count the sent and
deleted drafts in the newest page. Rows carry `is_sent`, `is_deleted`, and
`is_from_composer`. `has_more: true` on a plain `draft list` means more
unsent drafts than `--limit` exist: rerun with `--limit 100`. If it is still
`true` at 100, the oldest unsent drafts cannot be listed. `--limit` is the page
size of each Slack request, not a cap on rows, so a listing can hold a few
more rows than `--limit`.

`--include-sent` and `--include-deleted` list only the most recently updated
`--limit` drafts of every state (1-100, no cursor), so `has_more: true` there
means older sent or deleted drafts exist that no command can read. To check
that an unsent draft exists, read `slack draft list --limit 100` and match on
`id`. There is no `--active` flag: the default listing is the active drafts.

`draft update` on a draft Slack has tombstoned (`is_deleted`) creates a
replacement at the same destination and prints it with a new `id` and
`replaced_draft_id` (the id you passed), exit 0, with a `draft_tombstoned`
warning on stderr. Check for `replaced_draft_id` on every update and track
the new id (`--fields` cannot strip the key). On a draft
that was already sent it fails with `draft_already_sent` and writes nothing.

`draft delete` prints `{"id","status"}` per draft: `status` is `deleted`, or
`already_deleted` when Slack had already marked the draft deleted. Both are
success (exit 0), so rerunning a delete is safe.

Write the body as Markdown with `--markdown` unless you need a block shape
the subset below cannot express. Hand-rolled rich_text JSON is where the
bugs live (lost `*italic*`, unrecognized `1.` lists, reordered blocks).

`create` takes either one channel (`#name`, bare name, `Cxxx`/`Dxxx`) or
one-or-more users (`@name`, email, `Uxxx`) for a DM/MPDM that need not exist
yet - the conversation opens on send, so you can draft to people you've never
messaged. Bare names are channels; use `@name` for a person. Don't mix the two.
`--thread`/`--broadcast` are channel-only.

On Enterprise Grid, a `#name`/bare-name channel resolves on the workspace
credential while the draft write itself uses the org session credential: set
both `SLACK_WORKSPACE` and `SLACK_WORKSPACE_ORG`, and leave `SLACK_TOKEN`
unset (it collapses the two contexts). Channel IDs, channel/message URLs, and
every user-recipient form need only the session credential.

```
slack draft create @alice < payload.json            # new 1:1 DM
slack draft create @alice @bob U07XYZ < payload.json # new MPDM (<=8 people)
```

#### Markdown for drafts (`--markdown`)

```
cat <<'MD' | slack draft create '#general' --markdown
# Weekly recap

Shipped **three** fixes, see [the changelog](https://example.com/log).

1. ordered lists work
2. so does nesting
   - with bullets inside
- and bullets at the top

> quoted text

Ping <@U01XYZ> or @here. :tada:
MD
```

The CLI converts the Markdown to a `header` block per heading, a `divider`
block per horizontal rule, and one `rich_text` block per run of content
between them, then runs it through
the same shape validation as hand-written JSON. `--print-payload` prints the
converted `{"blocks":[...]}` (plus `attachments` with `--table`) without
calling Slack. Use `<@U01XYZ>` or `<@W01XYZ>` for user mentions in a preview. `--table` composes: Markdown body
plus a table attachment.

Supported:

- Paragraphs. A line break inside a paragraph (soft or hard) stays a line break. Every paragraph that has something after it ends with `\n`, so a Markdown paragraph break is at least a line break in Slack.
- Headings: `#`, `##`, `###` (and Setext) become `header` blocks at level 1, 2, 3 - the composer's big, medium, and small headings. `####` and deeper clamp to 3. Header text is plain text: bold, italic, strike, and code inside a heading flatten to their text, `:emoji:` stays as `:emoji:` text (the block carries `emoji: true`). A link, bare URL, email, user mention, channel mention, or broadcast inside a heading is rejected - a header cannot carry them, so put them in the paragraph below.
- Horizontal rules: `---`, `***`, `___` (any CommonMark thematic break) become `divider` blocks, the composer's own horizontal rule. Put a blank line between a paragraph and `---`; `Title` directly followed by `---` is a Setext heading.
- `- ` / `* ` bullets and `1.` ordered lists, nested to three levels by indentation. An ordered list may start at any number; numbering continues across a nested list.
- `**bold**`, `*italic*`, `~~strike~~` (two tildes, GFM), `` `code` ``. Single `*` is italic, Markdown semantics - not Slack mrkdwn, where it is bold.
- Fenced and indented code blocks. The fence language tag is dropped.
- `> ` quotes holding paragraphs, lists, and code blocks. A quoted list or code block becomes a sibling `rich_text_list` / `rich_text_preformatted` with `border: 1`, which Slack renders under the same left bar as the quote text. The compose box ignored `offset` on a bordered ordered list (rendered `1.` for `offset: 2`), so a quoted ordered list may lose its start number.
- `[text](https://url)`, bare URLs, `<https://url>`, emails. Links must be absolute http, https, or mailto. Link titles and formatting inside the link text are dropped (Slack `link` elements hold plain text).
- `:emoji:` and `:emoji::skin-tone-3:`.
- `<@handle>` (write it in lowercase) and `<@U01XYZ>` / `<@W01XYZ>` user mentions, `<#C01ABC>` / `<#C01ABC|name>` channel mentions (the label is dropped), `@here` / `@channel` / `@everyone`.
- Backslash escapes: `\*`, `\:`, `\@`, `\<` stay literal, as does anything inside a code span or code block.

The only things dropped are the ones named above: heading levels past 3,
formatting inside a heading, fence language, link title, link-text
formatting, and the `<#C|label>` label.
Everything else outside the subset is rejected with `invalid_markdown` and a
line number:
bare `@name` mentions (write `<@handle>` or `<@Uxxx>`), images, HTML, pipe tables (use `--table`), a
list nested more than three deep, a list item with more than one paragraph,
a quote inside a quote, a mention or emoji
inside link text, a link or mention inside a heading, a heading or
horizontal rule inside a quote or list item, a relative or
non-http(s)/mailto link, and an empty heading, list item, quote, or code
block (Slack rejects an empty text inline).

Write `<@first.last>` to mention a person by their Slack `name` field.  The draft uses the session user directory for an exact, case-insensitive handle match.  The handle can contain letters, digits, `.`, `_`, and `-`.  A missing or ambiguous handle stops the draft write with `user_not_found` or `ambiguous_user`.

Use `user info` to get a handle or ID from a display name or email:

```
slack user info '@Alice Adams' --fields id,name
slack user info alice@example.com --fields id,name
```

A name prefers the active account over a deactivated one. A name several
people share fails with `ambiguous_user` and lists them; pick one and rerun
with its handle or ID. If the row carries `deleted: true`, the account is
deactivated: do not mention it. `draft create` stages a `<@Uxxx>` mention as
written without checking the account.

Every construct above is stored by Slack exactly as converted and survives
in the Drafts panel. In the Desktop compose box, headings render at three
sizes and `:emoji:` in a heading renders as the emoji. Four renderings were
never inspected: dividers, italic and strike, the start number of an
unquoted ordered list, and whether the `\n` between two paragraphs shows as
a blank line or a single line break. Check the draft in the client the
first time you rely on one of those.

#### Block Kit for drafts

stdin is either a bare array of top-level blocks (prose), or an object
`{"blocks":[...],"attachments":[...]}`. Top-level blocks must be
`rich_text`, `header`, or `divider` - Slack's draft compose editor strips
every other top-level block type when the user opens the draft. A `header`
is the composer's own heading shape and a `divider` its horizontal rule:

```json
{"type":"header","level":1,"text":{"type":"plain_text","text":"Big heading","emoji":true}}
{"type":"divider"}
```

`level` 1, 2, 3 are the composer's big, medium, and small headings; the
API also stores an omitted level and a higher one, which Desktop renders as
the small heading.
`text` must be `plain_text` with non-empty text - `mrkdwn` and an empty
string are `invalid_message` server-side, so the CLI rejects them locally.
A `divider` needs only its `type`. A draft needs renderable content: at
least one `rich_text` block with non-empty `elements`, a `header`, a
`divider`, a table attachment, **or** a file (`--file`) - one with none
of those is tombstoned. **Tables go in attachments,
not top-level blocks** (see Tabular data). The CLI rejects bad shapes up
front with `invalid_blocks`.

##### Block types that look right but break

Slack's public docs describe several block types you might reach for.
For drafts specifically, only `rich_text`, `header`, and `divider` work. The CLI catches
the cases below at validation - you'll see `invalid_blocks` locally,
not the Slack-side failure - but knowing the underlying reason makes
the rejection less surprising and discourages bypassing the CLI:

- **`markdown` block** (the new CommonMark block Slack
  recommends for LLM output): `drafts.create` returns
  `internal_error` - the drafts API doesn't support it,
  regardless of content.
- **`table` as a *top-level* block**: `drafts.create` returns ok and
  stores it, so it looks supported - but Slack's compose editor strips
  the table when the user opens the draft (and a table-only top-level
  draft, having no `rich_text` body, is tombstoned within seconds).
  Tables are not broken in drafts - they just belong in an
  **attachment**: put the `table` block in `attachments[].blocks[]`,
  where it survives and renders as a Table card. See Tabular data below.
- **`data_table` block** (the interactive variant - pagination,
  sorting, Work Object flexpanes): not draftable anywhere. It is
  stripped from the compose editor and a data_table-only draft is
  tombstoned, even inside an attachment (verified). It is an app-only
  block for posted messages; use a plain `table` for drafts.
- **`section` + `mrkdwn`**: `drafts.create` returns ok,
  but Slack Desktop's Drafts-panel reconciliation tombstones the
  draft (sets `is_deleted=true` on the server) within seconds.
  `drafts.delete` then fails with `draft_delete_invalid`
  because the record is already marked deleted - a leaked draft
  that the user can't see and you can't clean up.
- **Mixed top-level blocks** (`[rich_text, section, context]`):
  the Drafts compose editor silently strips every block that is not
  `rich_text`, `header`, or `divider` when the user opens the draft, so
  the user sees only the rich_text, header, and divider content.
  Section-only or context-only arrays - i.e. no rich_text, header, or
  divider at all - get tombstoned by the reconciliation pass within
  seconds, same mechanism as the previous bullet.
- **Multiple top-level `rich_text` blocks expecting paragraph
  breaks between them**: Desktop flattens adjacent rich_text blocks
  into one before rendering. Emit one `rich_text` block per run of
  content between `header` and `divider` blocks (a single one when
  there are neither); use multiple inner containers (`rich_text_section`,
  `rich_text_list`, `rich_text_preformatted`, `rich_text_quote`) for
  structure. A `header` between two rich_text blocks is a boundary: the
  section terminator rule below does not apply across one.
- **`rich_text_section` whose text doesn't end with `\n`
  directly followed by `rich_text_list`,
  `rich_text_preformatted`, or `rich_text_quote`**:
  the following container absorbs the section's content. Heading text
  glues onto the first bullet, merges into the code block, or glues
  into the quote. The CLI rejects this locally with
  `invalid_blocks`. Fix: terminate the section with a text
  inline whose `text` ends with `\n` (e.g. append
  `{"type":"text","text":"\n"}`, or grow the last
  text element). The check spans adjacent rich_text blocks, because
  Desktop flattens them first, but a `header` between them resets it.
  A `divider` between them does not: terminate the section with `\n`
  before a divider too.

##### rich_text (structured)

Shape:

```
{type:"rich_text", elements:[ <container>, ... ] }

<container> ∈ rich_text_section | rich_text_list | rich_text_quote | rich_text_preformatted
<inline>    ∈ text | link | user | usergroup | channel | emoji | date | broadcast
```

Minimal rich_text (plain text):

```json
[{"type":"rich_text","elements":[{"type":"rich_text_section","elements":[{"type":"text","text":"hello"}]}]}]
```

##### Container elements

**rich_text_section** - one paragraph. `elements` = array of inline.

```json
{"type":"rich_text_section","elements":[{"type":"text","text":"a sentence"}]}
```

**rich_text_list** - bullet or ordered list. `elements` = array of
rich_text_section (each one is a list item).

```json
{"type":"rich_text_list","style":"bullet","indent":0,"elements":[
  {"type":"rich_text_section","elements":[{"type":"text","text":"item one"}]},
  {"type":"rich_text_section","elements":[{"type":"text","text":"item two"}]}
]}
```

- `style` is `bullet` or `ordered`.
- `indent` is 0, 1, 2 for nesting depth.
- `border` is 0 (none) or 1 (thin left border). `border: 1` is how Slack represents a list inside a blockquote: the list is a sibling of the `rich_text_quote`, never nested in it (nesting is `invalid_message`), and it renders under the same left bar as the quote text.

Nesting: a rich_text_list cannot contain another rich_text_list in its
`elements`. To nest, emit SEPARATE rich_text_list blocks with
increasing `indent` values. Slack renders level 0 as solid `●`,
level 1 as hollow `○`, level 2 as filled square `■`.

```json
[
  {"type":"rich_text_list","style":"bullet","indent":0,"elements":[
    {"type":"rich_text_section","elements":[{"type":"text","text":"parent"}]}
  ]},
  {"type":"rich_text_list","style":"bullet","indent":1,"elements":[
    {"type":"rich_text_section","elements":[{"type":"text","text":"child"}]}
  ]},
  {"type":"rich_text_list","style":"bullet","indent":2,"elements":[
    {"type":"rich_text_section","elements":[{"type":"text","text":"grandchild"}]}
  ]}
]
```

**rich_text_quote** - blockquote, renders with a left border. Same
`elements` shape as rich_text_section. It cannot hold a list or code
block; emit those as sibling `rich_text_list` / `rich_text_preformatted`
containers with `border: 1`.

```json
{"type":"rich_text_quote","elements":[{"type":"text","text":"quoted passage"}]}
```

**rich_text_preformatted** - code block. `elements` is inline (usually a
single `text` element). `border` 0 or 1; 1 renders as a code block inside
a blockquote, under the quote bar (API-accepted and rendered; whether the
composer itself emits it was not checked).

```json
{"type":"rich_text_preformatted","elements":[{"type":"text","text":"go run main.go"}]}
```

##### Inline elements

**text** - with optional `style` for bold/italic/strike/code.

```json
{"type":"text","text":"plain"}
{"type":"text","text":"strong","style":{"bold":true}}
{"type":"text","text":"code","style":{"code":true}}
{"type":"text","text":"both","style":{"bold":true,"italic":true,"strike":true}}
```

**link** - URL with optional anchor text; `style` same as text.

```json
{"type":"link","url":"https://example.com","text":"Example"}
{"type":"link","url":"https://example.com"}
```

**user** - mention, no text content.

```json
{"type":"user","user_id":"U01ABC123"}
```

**usergroup** - group mention.

```json
{"type":"usergroup","usergroup_id":"S01ABC123"}
```

**channel** - channel link mention.

```json
{"type":"channel","channel_id":"C01ABC123"}
```

**emoji** - named emoji. Custom workspace emojis work if they exist.

```json
{"type":"emoji","name":"thumbsup"}
{"type":"emoji","name":"partyparrot"}
```

**date** - server-rendered timestamp. `timestamp` is Unix seconds.
`format` uses tokens like `{date_short}`, `{date_long}`, `{time}`.
`fallback` is what renders if format fails.

```json
{"type":"date","timestamp":1800000000,"format":"{date_short} at {time}","fallback":"soon"}
```

Note: draft previews in Slack Desktop show the fallback, not the formatted
date. The formatted version appears only after the draft is sent. Use a
fallback that reads naturally.

**broadcast** - `@here`, `@channel`, `@everyone`.

```json
{"type":"broadcast","range":"here"}
```

##### Default pattern: one rich_text with sibling containers

Use this for every draft. **One top-level `rich_text` block**, or one per
run of content between `header` and `divider` blocks. Inside it, use as many
`rich_text_section` / `rich_text_list` / `rich_text_preformatted` /
`rich_text_quote` containers as you need; they're siblings, not nested.
This is the shape Slack's own compose editor produces. For a titled
message, lead with a `header` block and follow with the `rich_text`:

```json
[{"type":"header","level":2,"text":{"type":"plain_text","text":"Deploy report","emoji":true}},
 {"type":"rich_text","elements":[
   {"type":"rich_text_section","elements":[{"type":"text","text":"All green."}]}
 ]}]
```

**The one rule that catches agents out: when a section is directly
followed by a list, preformatted, or quote, the section's last text
inline must end with `\n`** - otherwise the following
container absorbs the heading.

```json
[{"type":"rich_text","elements":[
  {"type":"rich_text_section","elements":[
    {"type":"user","user_id":"U01ABC123"},
    {"type":"text","text":" please review "},
    {"type":"link","url":"https://github.com/org/repo/pull/42","text":"PR #42"},
    {"type":"text","text":". Highlights:\n"}
  ]},
  {"type":"rich_text_list","style":"bullet","indent":0,"elements":[
    {"type":"rich_text_section","elements":[
      {"type":"text","text":"Added "},
      {"type":"text","text":"handleError()","style":{"code":true}},
      {"type":"text","text":" helper"}
    ]},
    {"type":"rich_text_section","elements":[{"type":"text","text":"Dropped legacy JSON path"}]}
  ]},
  {"type":"rich_text_section","elements":[{"type":"text","text":"To run locally:\n"}]},
  {"type":"rich_text_preformatted","elements":[
    {"type":"text","text":"git checkout feat/handler\nmise run test"}
  ]}
]}]
```

The trailing `\n` on `"Highlights:\n"` and
`"To run locally:\n"` is what prevents absorption. Inline
styling (`bold`, `italic`, `link`,
`user`, `channel`, `emoji`, inline
`code`) all work inside sections. List items are themselves
`rich_text_section`s and accept the same inline shapes.

If a heading section ends with a non-text inline (link, emoji, user
mention, channel, broadcast), append a final
`{"type":"text","text":"\n"}` to satisfy the rule;
non-text inlines don't carry the newline themselves.

##### When NOT to use a list

Skip `rich_text_list` if you're representing visual bullets
inside a paragraph rather than real list items. Just write a single
`rich_text_section` with inline `\n` separators and
literal `•` characters. Tradeoff: the `•` markers
are plain text, so the recipient can't indent or reorder them like a
native list - but you avoid the section terminator rule entirely.

##### Tabular data

Tables ARE draftable - the `table` block goes in an **attachment**, not
in top-level `blocks` (where the compose editor strips it). Use a plain
`table`, not `data_table` (the interactive variant is app-only and not
draftable - stripped and tombstoned). Three ways, easiest first:

**1. `--table FILE`** - build a table from a CSV/TSV file. The first
row becomes a bold header (`--no-header` to disable); the delimiter is
auto-detected. The CLI wraps it in an attachment for you:

```
slack draft create '#general' --table report.tsv
```

**2. Attachment passthrough** - for per-cell control (bold, links,
column alignment), pipe an object with the `table` block under
`attachments[].blocks[]`. Cells are `raw_text` (plain) or `rich_text`
(styled); optional `column_settings` set per-column `align` /
`is_wrapped`:

```json
{"blocks":[{"type":"rich_text","elements":[{"type":"rich_text_section","elements":[{"type":"text","text":"Cluster status:"}]}]}],
 "attachments":[{"blocks":[{"type":"table","column_settings":[{},{"align":"right"}],"rows":[
   [{"type":"rich_text","elements":[{"type":"rich_text_section","elements":[{"type":"text","text":"Region","style":{"bold":true}}]}]},
    {"type":"rich_text","elements":[{"type":"rich_text_section","elements":[{"type":"text","text":"Status","style":{"bold":true}}]}]}],
   [{"type":"raw_text","text":"us-east"},{"type":"raw_text","text":"green"}],
   [{"type":"raw_text","text":"us-west"},{"type":"raw_text","text":"degraded"}]
 ]}]}]}
```

A table-only draft is fine - the `blocks` array may be empty; the table
attachment alone survives reconciliation. The table renders in the draft
compose editor as a Table card the human edits and sends.

**3. Inline monospace fallback** - to keep columns inline in the prose
with no attachment, put a monospace ASCII table in a
`rich_text_preformatted` element. It is plain text (not an editable
table) but needs no attachment:

```json
[{"type":"rich_text","elements":[
  {"type":"rich_text_section","elements":[{"type":"text","text":"Cluster status:\n"}]},
  {"type":"rich_text_preformatted","elements":[{"type":"text","text":"Region    Status\n--------  --------\nus-east   green\nus-west   degraded"}]}
]}]
```

Pad the columns with spaces yourself. The heading section ends with
`\n` so the preformatted block doesn't absorb it (the section
terminator rule above).


##### Validation

The CLI checks: non-empty JSON array; every top-level block is a
`rich_text`, a `header`, or a `divider`; a `header` has `plain_text` text
that is non-empty and, when `level` is present, an integer of at least 1;
a `divider` needs only its `type`; the draft has renderable content (a
`rich_text` with a non-empty `elements` array, a `header`, a `divider`, a
table attachment, or a `--file`);
and a `rich_text_section`
directly preceding `rich_text_list`, `rich_text_preformatted`,
or `rich_text_quote` must terminate with a text inline whose
`text` ends with `\n` (trailing empty text inlines
are ignored). All failures emit `invalid_blocks` locally so
Slack never sees the bad shape. Semantic errors inside otherwise-valid
blocks (missing required subfields, unknown inline types, malformed
style objects, a `table` nested in a `rich_text` element) aren't
validated locally - Slack rejects them upstream (the error code
varies, e.g. `invalid_blocks` or `invalid_message`).

### User State

```
slack status get [user...]
slack presence get <user>...
slack dnd info <user>...
```

### Other

```
slack emoji list [--query STR]
slack usergroup list [--include-disabled] [--query STR]
slack usergroup members <group-id>
slack workspace-info info
```

## Workflows

Compose commands to solve typical agent tasks. Use `jq` to thread IDs between steps.

### Find a user, get their recent messages in a channel

```
USER_ID=$(slack user info @alice | jq -r 'select(._meta == null) | .id')
slack message list '#general' --limit 50 | jq -c --arg u "$USER_ID" 'select(.user == $u)'
```

### Find a thread by content and read the whole thread

`search` rows carry a `permalink` - feed it straight to `thread list`, which
resolves it to the parent thread (no channel/ts juggling).

```
PERMA=$(slack search messages "Q3 roadmap in:#general" --limit 1 | jq -r 'select(._meta == null) | .permalink')
slack thread list "$PERMA" --all
```

### Stage a draft reply to a message you found

```
read -r CH TS < <(slack search messages "deploy blocker in:#ext-acme" --limit 1 \
  | jq -r 'select(._meta == null) | "\(.channel.id) \(.ts)"')
echo 'Noted - following up by Friday.' | slack draft create "$CH" --thread "$TS" --markdown
```

### Find a 1:1 DM channel with a user

DMs come back with `user` set to the other party's user ID and an
empty `name`. Resolve the user, then match:

```
USER_ID=$(slack user info @alice --fields id | jq -r 'select(._meta == null) | .id')
CH=$(slack channel list --type im --all | jq -r --arg u "$USER_ID" 'select(.user == $u) | .id')
```

### Recover from a `channel_not_found`

`channel_not_found` (and `user_not_found`) means the lookup finished and nothing matched. A lookup
that could not finish reports its own code instead (`invalid_auth` exit 2,
`rate_limited` exit 3, `timeout`), and says nothing about whether the channel
exists.

When an error has a `hint` field, follow it. Example:

```
slack message list '#ext-acm' 2>&1 >/dev/null | jq -r '.hint'
# → "Run 'slack channel list --query ext-acm' to find ... or '--include-non-member' ..."
slack channel list --query ext-acm
```

### Hand the user a table to paste into Slack

Slack renders a native table only from tab-separated text pasted into the
message box. Markdown pipe tables paste as literal garbage, and `column -t`
or box drawing is a code block, not a table. Build TSV (header row, one row
per record, no padding in cells), pipe it to the clipboard, verify the tabs
survived, and tell the user to Cmd-V into the message box. Show the same table as
markdown in chat so they can read it. One TSV block is one table. Keep emoji and
wide glyphs in the last column. Never stage or post it yourself.

```
printf 'Person\tCount\nWilly\t3\n' | pbcopy && pbpaste | cat -vet   # tabs show as ^I
```

## Enrichment

Output automatically includes resolved names alongside IDs:

- `user` fields gain a `user_name` sibling
- `channel` / `channel_id` fields gain a `channel_name` sibling
- `ts` and `*_ts` fields gain a `*_iso` sibling (RFC3339)

`--fields` accepts the derived names. `--fields user_name,ts_iso,text` emits
exactly those three keys, without `user` or `ts`. Naming the source key also
works and brings the sibling: `--fields user` emits `user` and `user_name`.
The derived names are `user_name`, `from_user_name`, `created_by_name`,
`channel_name`, and `<key>_iso` for a top-level `ts` or `*_ts` key.

`--fields` matches top-level keys only. A misspelled name, a dotted path
(`channel.name`), or a key that lives inside a nested object selects nothing
and raises no error, so a row of `{}` means the field names are wrong, not
that the data is missing. Check the names against an unfiltered row.

## Pagination

Most list commands return one page by default. Use `--all` to fetch
everything, or use the `next_cursor` from `_meta` with `--cursor`. That covers
`search messages`, `search files`, and `file list` too, where the cursor is a
page number and Slack stops serving at page 100.

### Always check the trailer before trusting a list

A list is complete only when the last stdout line is a `_meta` object with no
`error` field. Rate-limited pages are retried automatically, but a run can
still end early, and the rows already printed stay on stdout:

```
{"id":"C01"}
{"_meta":{"has_more":true,"next_cursor":"dGVhbTpD","error":"rate_limited"}}
```

That is a partial result, not a short list. When `_meta.error` is set, resume
with `--cursor <next_cursor>`, or rerun the command if no cursor is given.
`_meta.error` is always a snake_case code you can switch on - see the table
above - and `has_more:false` there means the outcome is terminal, so there is
nothing to resume.
Treating a truncated `--all` run as the full set is the classic way to reach a
wrong conclusion - for example "I'm only in 285 channels" when the run stopped
a third of the way through.

## Channel and User Resolution

Prefer URLs (see the top of Commands). When you don't have a link,
every channel/user argument also accepts:

- Channels: `C…`/`G…`/`D…` IDs, `#name` or bare `name`, a channel link, or a
  message permalink (resolves to its channel).
- Users: `U…` IDs, emails, `@name` (handle, display name, or real name), or a profile link.

Channel types (`--type` flag on `slack channel list`):

- `all` - all of the below (default)
- `public` - regular #channels everyone in the workspace can see
- `private` - invitation-only channels
- `mpim` - multi-party DM (group DM with 3+ people)
- `im` - 1:1 DM (`D...` prefix)

User resolution gotchas:

- `@name` matches a handle, display name, or real name, exactly and ignoring case, via the local user cache.
- Email lookup (passing `alice@example.com`) reads the same local user cache. Only an email the cache does not hold falls back to Slack's `users.lookupByEmail` API, which fails with session tokens on Enterprise Grid.
- An email or `@name` lookup with a missing or stale user cache (24h TTL, see `slack cache info`) first walks the whole user directory. It prints nothing until the walk ends and can take minutes on a large org, so an empty stdout under a short timeout means "still loading", not "no such user". Run it without a tight timeout, add `--trace` to watch the `users.list` pages on stderr, or pass a user ID, which never walks.
- When several users match a name: a handle match beats a display or real name match, then an active account beats a deactivated one. The answer is the same every run. If two or more are still tied, the command fails with `ambiguous_user` and lists each candidate's `id`, `name` (handle), and `title`. It never picks one. Rerun with the handle or ID.
- A deactivated account still resolves by its own handle (`@old-handle`) and by a name no active account holds. Channel names are different: a duplicated channel name resolves to the first match.
