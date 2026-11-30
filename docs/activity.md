# Activity

Measurements and reasoning behind the rules in `CLAUDE.md`. `CLAUDE.md` holds the current rule for each topic. This file holds how it was found.

## How it was measured

Measured 2026-11-29 on an Enterprise Grid org with a desktop session token, through the probe module described in `docs/draft-internals.md`. The method names and parameter names come from Slack Desktop's cached client bundle (`~/Library/Application Support/Slack/Service Worker/CacheStorage`), then each was confirmed live.

## activity.feed

Form-encoded POST on the session client. The org (E) token works. The workspace (T) token answers `team_is_restricted`. `activity.list` exists and answers `not_allowed_token_type`, so it is not the endpoint.

Parameters:

- `mode` is required. `chrono_v1` is what the client sends for the inbox sorted newest first. An unknown value is `invalid_arguments` with `must be a valid enum value [json-pointer:/mode]`.
- `types` is required in practice: without it the answer is `invalid_arguments` with no message. It is a comma-separated list. An unknown name is `invalid_arguments` naming `/types/0`. Two names in the client's enum, `thread_reply` and `bot_dm`, pass the enum check and still fail `invalid_arguments` with no message on this account. `thread_v2` and `bot_dm_bundle` are their replacements.
- `is_activity_inbox=true` is what the client sends with `chrono_v1`.
- `limit` is 1-50. Above 50 is `invalid_arguments` (`must be less than 50`). Omitted is 20.
- `cursor` is `response_metadata.next_cursor` from the previous page. Two consecutive pages of 50 shared no key. The key is absent or empty on the last page.
- `unread_only=true` returns only unread items.
- `archive_only=true` returns only cleared items. The default answer excludes cleared items.

The 29 types accepted one at a time: `at_user`, `at_user_group`, `at_channel`, `at_everyone`, `channel`, `dm`, `mpdm`, `keyword`, `message_reaction`, `internal_channel_invite`, `external_channel_invite`, `external_dm_invite`, `shared_workspace_invite`, `team_joiner_invite`, `unjoined_channel_mention`, `list_record_assigned`, `list_record_edited`, `list_user_mentioned`, `list_todo_notification`, `list_approval_request`, `list_approval_reviewed`, `bot_dm_bundle`, `thread_v2`, `saved_reminder`, `calendar_upcoming_event`, `generic_system_alert`, `file_deleted`, `quietly_added_to_channel`, `code_review_requested`.

The answer is `{ok, items, response_metadata, activity_views_date_updated}`. Each item is `{key, feed_ts, is_unread, is_archived, is_bot, version, item}`. `is_bot` can be `null`. `item.type` names the type and the rest of `item` depends on it:

| Type | Fields under `item` |
|---|---|
| `at_user`, `at_user_group`, `internal_channel_invite` | `message.channel`, `message.ts`, `message.author_user_id` |
| `message_reaction` | `message.channel`, `message.ts`, `reaction.name`, `reaction.user` |
| `thread_v2` | `bundle_info.payload.thread_entry.channel_id`, `.thread_ts`, `.latest_ts`, `.unread_msg_count` |
| `dm` | `bundle_info.payload.dm_entry.latest_message.channel`, `.ts` |
| `bot_dm_bundle` | `bundle_info.payload.message.channel`, `.ts`, `bundle_info.unread_count` |
| `quietly_added_to_channel` | `quietly_added_to_channel_payload.channel_id`, `.inviter_user_id`, `.inviter_team_id`, `linked_item_id` |

Other types were not seen with data. The feed carries no message text.

Key formats seen: `<type>-<channel id>-<ts>` (mentions, invites, reactions, threads), `<type>-<channel id>` (`dm`, `bot_dm_bundle`), and `<type>.<number>` (`quietly_added_to_channel`). The type is always the key's prefix.

The feed is long: 12 pages of 50 covered 9 days and had more.

## activity.archive and activity.unarchive

Form-encoded POST with `type`, `key`, `ts` (the item's `feed_ts`). `activity.archive` is the client's "Clear". It answers `{ok:true, undo_key:<number>}`. `activity.unarchive` takes the same three fields and answers `{ok:true}`.

- After archive the item leaves the default feed and appears under `archive_only=true` with `is_archived:true`. After unarchive it returns.
- Archive is idempotent: a second call answers ok.
- **A key that names no item also answers ok.** So does a malformed key. Slack does not validate `key` or `ts`.
- A missing `type`, `key`, or `ts` is `invalid_args`. An unknown `type` is `invalid_arguments`.

Not measured with the probe: a bot token and a non-Grid workspace. Clearing an unread item is under "Live verification".

Other methods in the bundle, not wrapped: `activity.markRead`, `activity.markUnread`, `activity.mark`, `activity.markAllRead`, `activity.clearAll`, `activity.clearBefore`, `activity.getEntries`, `activity.views` and its writes.

## Why clear looks before it writes

`activity.archive` answers `{ok:true}` for a key that names nothing, so its answer says nothing about whether an item was cleared. `activity clear` therefore treats the feed as the only evidence that an item exists. It reads each key's type from the key's prefix, walks the feed for that type until it finds the key, and sends `activity.archive` only for a key it found live, with the `feed_ts` the feed reported.

The type prefix is matched longest first, because `at_user` is a prefix of `at_user_group`.

For `activity clear` the lookup walks the live items first and the cleared items second, each in pages of 50 with a cap of 20 pages (`activityLookupMaxPages`). The cap exists because the feed is long and a key that does not exist would otherwise read all of it. A key not found after a capped walk is `activity_lookup_incomplete`, never `activity_not_found`, for the same reason `draft_lookup_incomplete` exists: "not found" would be a claim the lookup cannot back.

A key found among the cleared items is `already_cleared` with no write. Sending the archive anyway, to cover another client un-clearing the item mid-command, was considered and rejected: no write is needed for the state the lookup saw.

Every failed request aborts the run with a trailer. No `activity.archive` error has been measured as local to one item, so none marks a row.

`activity.archive` goes through `RetryInternalForm`. It sets state and a second call answers ok, so a retry after a rate limit is safe.

## Row field names

The row uses `ts` for `feed_ts` and one `user_id` for the author, the reactor, or the inviter. Those are the keys output enrichment derives `ts_iso` and `user_name` from, and `type` says which role the user has. For a `message_reaction` item the reactor wins over the message author, since the author is the reader of the feed.

`message_ts` is the message the item points at. For `thread_v2` that is `latest_ts`, with the parent in `thread_ts`. This mapping is a design choice and was not checked against the Slack client.

## The mock

`activityMock` in `cmd/activity_test.go` models the measured behavior: `activity.feed` needs `mode` and `types`, serves 1-50 rows, filters by type, `unread_only`, and `archive_only`, and pages by offset cursor. `activity.archive` answers ok for any key and moves a live item to the cleared set only when the key names one. A command that archives a key it did not find therefore passes against the mock exactly as it does against Slack, and only the recorded archive calls show it. `TestActivityClear_NotFoundMakesNoArchiveCall` asserts on those. It was mutation-checked 2026-11-29: skipping the not-found branch failed it and three other tests.

## Not verified

- The encoding of `feed_ts`. The code accepts a string or a bare number (`activityTS`).
- `activity.archive` on any type other than `at_user_group`.
- A bot token, and a non-Grid workspace.
- Item fields for the types not seen with data. Those rows print the base fields only.

## Live verification

Verified 2026-11-29 with the installed 6.1.0 on an Enterprise Grid org, desktop session token.

- `activity list` with no unread items printed only the trailer. `--include-read --limit 50` returned 50 rows of eight types with a cursor. `--cleared` returned only rows with `is_cleared:true`. `--type at_user` returned only that type.
- `feed_ts` arrives as a string, and the same string sent back as `ts` is accepted by `activity.archive`.
- `channel_name`, `user_name`, and the `_iso` timestamps appear on the org token. `bot_dm_bundle` rows and some `dm` rows get no `channel_name`.
- `activity clear` on one read `at_user_group` item printed `cleared`, and the item then appeared under `--cleared`. A second run printed `already_cleared`. The duplicate key in one command printed two `cleared` rows. The item was un-cleared afterwards through `activity.unarchive`.
- A well-formed `at_user` key that names nothing printed `activity_lookup_incomplete`, because this account has more than 1,000 `at_user` items. `activity_not_found` was not seen live.

Clearing unread items, verified 2026-11-30 with 6.1.0: four unread items from one bot (two `at_user_group`, two `internal_channel_invite`) each printed `cleared`, left the unread listing, and appeared under `--cleared` with `is_unread:false`. So `activity.archive` also marks the item read.

Still unverified: clearing types other than `at_user_group` and `internal_channel_invite`, a bot token, and a non-Grid workspace.

## activity unclear

Added 2026-11-30. `activity.unarchive` was measured with the probe on 2026-11-29: form-encoded, the same `type`, `key`, and `ts` as `activity.archive`, answer `{ok:true}`, and the item is back in the default feed with `is_archived:false`. It answers ok for a key that names nothing, so `activity unclear` follows the same lookup-before-write rule.

The two commands are one function, `runActivityOp`, driven by an `activityOp` that names the endpoint, the state the write applies to, and the status words. An item found in the other state gets no write and reports `already_cleared` or `not_cleared`.

The lookup reads the state the write applies to first: live for clear, cleared for unclear. That is where a key is expected, so the usual run makes one walk per type. A key present in both states is reported in the first one read, so it gets the write. That case was not seen live.

Verified 2026-11-30 with the installed 6.2.0: the four items cleared while unread the same day (two `at_user_group`, two `internal_channel_invite`) each printed `uncleared`, left `--cleared`, and returned to the feed with `is_cleared:false` and `is_unread:false`. So `activity.unarchive` does not restore unread. A second `unclear` on one of them printed `not_cleared`.

The not-found and incomplete-lookup paths of `activity unclear` were not run against Slack. They rest on the mock, whose `activity.unarchive` answers ok for any key and moves a cleared item back to the live set only when the key names one. `TestActivityUnclear_NotFoundMakesNoWrite` asserts on the recorded calls and was mutation-checked 2026-11-30.
