package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/tammersaleh/slack-cli/internal/api"
	"github.com/tammersaleh/slack-cli/internal/output"
)

// The Activity inbox: `activity list` reads the internal activity.feed,
// `activity clear` writes activity.archive, the client's "Clear", and
// `activity unclear` writes activity.unarchive. All are form-encoded and ride
// the session client. docs/activity.md has the measurements behind everything
// here.

type ActivityCmd struct {
	List    ActivityListCmd    `cmd:"" help:"List Activity items, unread only by default."`
	Clear   ActivityClearCmd   `cmd:"" help:"Clear Activity items by key."`
	Unclear ActivityUnclearCmd `cmd:"" help:"Return cleared Activity items to the inbox."`
}

type ActivityListCmd struct {
	Limit       int      `help:"Page size, 1-50." default:"20"`
	Cursor      string   `help:"Continue from previous page."`
	All         bool     `help:"Fetch all pages."`
	IncludeRead bool     `help:"Include read items."`
	Cleared     bool     `help:"List cleared items instead."`
	Type        []string `help:"Only these item types (repeatable)."`
}

func (ActivityListCmd) Help() string {
	return `Rows carry key, type, ts, is_unread, and is_cleared, plus whichever of
channel_id, message_ts, thread_ts, user_id, reaction, and unread_count the
item has. user_id is the message author, the reactor, or the inviter,
depending on type. The feed carries no message text: read it with
'slack message get <channel_id> <message_ts>'.

Pass a row's key to 'slack activity clear' or 'slack activity unclear'.

Types: ` + strings.Join(activityTypes, ", ")
}

type ActivityClearCmd struct {
	Keys []string `arg:"" required:"" name:"key" help:"Item keys, as 'activity list' prints them."`
}

func (ActivityClearCmd) Help() string {
	return `Clears each item from the Activity inbox, as the "Clear" action in Slack does.

Every key is looked up in the feed before the first write, because Slack
answers ok to clearing a key that names nothing. One row per key, in input
order:

  {"key":"at_user-C01ABC-1709251200.000100","status":"cleared"}

status is "cleared", or "already_cleared" for an item that was cleared
before this run. A key the feed does not hold is an "activity_not_found"
error row. A key not seen within the newest ` + strconv.Itoa(activityLookupMaxPages*activityFeedMaxLimit) + ` items of its type is
"activity_lookup_incomplete". Either exits 1 after the other keys are
cleared. Any Slack failure aborts the run, and the trailer reads
has_more:true with the code. Rerun the same command to finish.

'slack activity unclear' reverses a clear.`
}

type ActivityUnclearCmd struct {
	Keys []string `arg:"" required:"" name:"key" help:"Item keys, as 'activity list --cleared' prints them."`
}

func (ActivityUnclearCmd) Help() string {
	return `Returns each cleared item to the Activity inbox. The inverse of
'slack activity clear'.

Every key is looked up in the feed before the first write, because Slack
answers ok to un-clearing a key that names nothing. One row per key, in
input order:

  {"key":"at_user-C01ABC-1709251200.000100","status":"uncleared"}

status is "uncleared", or "not_cleared" for an item that was already in
the inbox. Error rows and aborts are the same as for 'slack activity
clear'. Clearing an unread item marks it read. Whether un-clearing makes
it unread again is not measured.`
}

const (
	// activityFeedMaxLimit is the largest page activity.feed serves. Above it
	// the endpoint answers invalid_arguments.
	activityFeedMaxLimit = 50
	// activityLookupMaxPages bounds each walk `activity clear` and `activity
	// unclear` make to find their keys. The feed is long (12 pages of 50
	// covered 9 days), so an unbounded walk for a key that does not exist
	// would read all of it.
	activityLookupMaxPages = 20
)

// activityOp is one of the two state writes, clear and unclear. They differ
// only in the endpoint, the state an item must be in to need the write, and
// the words they report, so both commands run through runActivityOp.
type activityOp struct {
	endpoint string
	// fromCleared is the state the write applies to: unclear writes a cleared
	// item, clear writes a live one. An item found in the other state already
	// is what was asked for and gets no write. It is also where the lookup
	// reads first, since that is where a key is expected.
	fromCleared bool
	// done is the status for a write this run made, already the status for
	// an item that needed none.
	done, already string
	// listCmd is the listing a missing key's hint points at.
	listCmd string
}

var (
	activityClearOp = activityOp{
		endpoint:    "activity.archive",
		fromCleared: false,
		done:        "cleared",
		already:     "already_cleared",
		listCmd:     "slack activity list --include-read",
	}
	activityUnclearOp = activityOp{
		endpoint:    "activity.unarchive",
		fromCleared: true,
		done:        "uncleared",
		already:     "not_cleared",
		listCmd:     "slack activity list --cleared",
	}
)

// activityTypes are the item types activity.feed accepts, in the order the
// default request sends them. Two more names pass Slack's enum check and then
// fail the request (thread_reply, bot_dm), so they are absent: thread_v2 and
// bot_dm_bundle replaced them. An activity key always starts with its type.
var activityTypes = []string{
	"at_user", "at_user_group", "at_channel", "at_everyone", "channel", "dm",
	"mpdm", "keyword", "message_reaction", "internal_channel_invite",
	"external_channel_invite", "external_dm_invite", "shared_workspace_invite",
	"team_joiner_invite", "unjoined_channel_mention", "list_record_assigned",
	"list_record_edited", "list_user_mentioned", "list_todo_notification",
	"list_approval_request", "list_approval_reviewed", "bot_dm_bundle",
	"thread_v2", "saved_reminder", "calendar_upcoming_event",
	"generic_system_alert", "file_deleted", "quietly_added_to_channel",
	"code_review_requested",
}

// activityFeedQuery is one activity.feed request.
type activityFeedQuery struct {
	types      []string
	limit      int
	cursor     string
	unreadOnly bool
	// cleared asks for the cleared items instead of the live ones. Slack's
	// default answer excludes cleared items.
	cleared bool
}

func (q activityFeedQuery) params() map[string]string {
	params := map[string]string{
		// What the Slack client sends for the inbox sorted newest first.
		"mode":              "chrono_v1",
		"is_activity_inbox": "true",
		// Required in practice: without it Slack answers invalid_arguments.
		"types": strings.Join(q.types, ","),
		"limit": strconv.Itoa(q.limit),
	}
	if q.cursor != "" {
		params["cursor"] = q.cursor
	}
	if q.unreadOnly {
		params["unread_only"] = "true"
	}
	if q.cleared {
		params["archive_only"] = "true"
	}
	return params
}

// activityTS is a feed timestamp. Slack sends a string. A bare number is
// accepted too so that a change of encoding cannot fail a page.
type activityTS string

func (t *activityTS) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		*t = activityTS(s)
		return nil
	}
	*t = activityTS(bytes.TrimSpace(b))
	if *t == "null" {
		*t = ""
	}
	return nil
}

// activityItem is one entry of the feed. Item is kept raw: its shape depends
// on its type, and activityRow reads it leniently. Each entry is decoded on
// its own (see fetchActivityFeed), so a field of an unexpected type costs that
// field and not the page.
type activityItem struct {
	Key        string          `json:"key"`
	FeedTS     activityTS      `json:"feed_ts"`
	IsUnread   bool            `json:"is_unread"`
	IsArchived bool            `json:"is_archived"`
	IsBot      json.RawMessage `json:"is_bot"` // true, false, or null
	Item       json.RawMessage `json:"item"`
}

type activityFeedResponse struct {
	Items            []json.RawMessage `json:"items"`
	ResponseMetadata struct {
		NextCursor string `json:"next_cursor"`
	} `json:"response_metadata"`
}

// activityPoster is PostInternalForm or RetryInternalForm. `activity list`
// passes the plain one because api.FetchPage already retries its pages.
type activityPoster func(ctx context.Context, method string, params map[string]string) (json.RawMessage, error)

// fetchActivityFeed reads one page. A Slack or transport error comes back raw
// for the caller to classify.
func fetchActivityFeed(ctx context.Context, post activityPoster, q activityFeedQuery) ([]activityItem, string, error) {
	data, err := post(ctx, "activity.feed", q.params())
	if err != nil {
		return nil, "", err
	}
	var resp activityFeedResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, "", &output.Error{Err: "parse_error", Detail: "Failed to parse activity.feed response", Code: output.ExitGeneral}
	}
	items := make([]activityItem, len(resp.Items))
	for i, raw := range resp.Items {
		// The error is dropped on purpose: encoding/json fills every field
		// it can and reports the first mismatch. An entry that lost its key
		// this way still lists, and can never match a key in a lookup.
		_ = json.Unmarshal(raw, &items[i])
	}
	return items, resp.ResponseMetadata.NextCursor, nil
}

// activityFatal classifies a failed activity request for an abort. An error
// fetchActivityFeed raised itself is already an *output.Error and passes
// through, since ClassifyError would flatten it to unknown_error.
func (cli *CLI) activityFatal(err error) *output.Error {
	var oErr *output.Error
	if errors.As(err, &oErr) {
		return oErr
	}
	return cli.ClassifyError(err)
}

// activityMessage is the {channel, ts} pair several item types nest.
type activityMessage struct {
	Channel      string `json:"channel"`
	TS           string `json:"ts"`
	AuthorUserID string `json:"author_user_id"`
}

// activityDetail is every field `activity list` knows how to read out of an
// item, across all types. Everything is optional.
type activityDetail struct {
	Type     string           `json:"type"`
	Message  *activityMessage `json:"message"`
	Reaction *struct {
		Name string `json:"name"`
		User string `json:"user"`
	} `json:"reaction"`
	BundleInfo *struct {
		UnreadCount *int `json:"unread_count"`
		Payload     *struct {
			ThreadEntry *struct {
				ChannelID      string `json:"channel_id"`
				ThreadTS       string `json:"thread_ts"`
				LatestTS       string `json:"latest_ts"`
				UnreadMsgCount *int   `json:"unread_msg_count"`
			} `json:"thread_entry"`
			DMEntry *struct {
				LatestMessage *activityMessage `json:"latest_message"`
			} `json:"dm_entry"`
			Message *activityMessage `json:"message"`
		} `json:"payload"`
	} `json:"bundle_info"`
	QuietlyAdded *struct {
		ChannelID     string `json:"channel_id"`
		InviterUserID string `json:"inviter_user_id"`
	} `json:"quietly_added_to_channel_payload"`
}

// activityRow builds the output row for one feed item. It cannot fail: a type
// with no extractor, or a known field of an unexpected shape, yields the base
// fields alone.
func activityRow(it activityItem) map[string]any {
	// The type is read on its own first, so a detail field of the wrong shape
	// cannot cost the row its type. The second decode's error is dropped on
	// purpose: encoding/json fills every field it can and reports the first
	// mismatch, and a partial read is the best this row can do.
	var head struct {
		Type string `json:"type"`
	}
	_ = json.Unmarshal(it.Item, &head)
	var d activityDetail
	_ = json.Unmarshal(it.Item, &d)

	row := map[string]any{
		"key":        it.Key,
		"type":       head.Type,
		"ts":         string(it.FeedTS),
		"is_unread":  it.IsUnread,
		"is_cleared": it.IsArchived,
	}
	switch string(it.IsBot) {
	case "true":
		row["is_bot"] = true
	case "false":
		row["is_bot"] = false
	}
	set := func(key, value string) {
		if value != "" {
			row[key] = value
		}
	}
	message := func(m *activityMessage) {
		if m == nil {
			return
		}
		set("channel_id", m.Channel)
		set("message_ts", m.TS)
		set("user_id", m.AuthorUserID)
	}

	message(d.Message)
	if r := d.Reaction; r != nil {
		set("reaction", r.Name)
		// The reactor is the news in a reaction item. The author is the
		// reader of this feed.
		set("user_id", r.User)
	}
	if b := d.BundleInfo; b != nil {
		if b.UnreadCount != nil {
			row["unread_count"] = *b.UnreadCount
		}
		if p := b.Payload; p != nil {
			message(p.Message)
			if p.DMEntry != nil {
				message(p.DMEntry.LatestMessage)
			}
			if t := p.ThreadEntry; t != nil {
				set("channel_id", t.ChannelID)
				set("thread_ts", t.ThreadTS)
				set("message_ts", t.LatestTS)
				if t.UnreadMsgCount != nil {
					row["unread_count"] = *t.UnreadMsgCount
				}
			}
		}
	}
	if q := d.QuietlyAdded; q != nil {
		set("channel_id", q.ChannelID)
		set("user_id", q.InviterUserID)
	}
	return row
}

// activityListTypes validates --type against activityTypes and removes
// repeats, keeping first-seen order. No --type means every type.
func activityListTypes(requested []string) ([]string, error) {
	if len(requested) == 0 {
		return activityTypes, nil
	}
	types := make([]string, 0, len(requested))
	for _, t := range requested {
		if !slices.Contains(activityTypes, t) {
			return nil, &output.Error{
				Err:    "invalid_input",
				Detail: fmt.Sprintf("unknown --type %q; valid types: %s", t, strings.Join(activityTypes, ", ")),
				Code:   output.ExitGeneral,
			}
		}
		if !slices.Contains(types, t) {
			types = append(types, t)
		}
	}
	return types, nil
}

func (c *ActivityListCmd) Run(cli *CLI) error {
	if c.All && c.Cursor != "" {
		return &output.Error{Err: "invalid_input", Detail: "--all and --cursor are mutually exclusive", Code: output.ExitGeneral}
	}
	if c.Limit < 1 || c.Limit > activityFeedMaxLimit {
		return &output.Error{Err: "invalid_input", Detail: fmt.Sprintf("--limit must be between 1 and %d", activityFeedMaxLimit), Code: output.ExitGeneral}
	}
	types, err := activityListTypes(c.Type)
	if err != nil {
		return err
	}

	// One client: the feed and the name lookups both work on the session
	// (org) token, as with a bare `saved list`.
	client, err := cli.NewSessionClient()
	if err != nil {
		return err
	}
	cli.NewResolver(client)
	p := cli.NewPrinter()
	ctx, cancel := cli.Context()
	defer cancel()

	query := activityFeedQuery{
		types: types,
		limit: c.Limit,
		// Cleared items are listed read and unread alike.
		unreadOnly: !c.IncludeRead && !c.Cleared,
		cleared:    c.Cleared,
	}
	fetch := func(cursor string) ([]map[string]any, string, error) {
		q := query
		q.cursor = cursor
		items, next, err := fetchActivityFeed(ctx, client.PostInternalForm, q)
		if err != nil {
			return nil, "", err
		}
		rows := make([]map[string]any, 0, len(items))
		for _, it := range items {
			rows = append(rows, activityRow(it))
		}
		return rows, next, nil
	}

	return streamPages(ctx, cli, p, "activity.feed", c.Cursor, c.All, fetch, func(rows []map[string]any) error {
		for _, row := range rows {
			if err := p.PrintItem(row); err != nil {
				return err
			}
		}
		return nil
	})
}

// activityKeyType returns the type an activity key starts with: the longest
// known type followed by "-" or "." and at least one more character. Longest,
// because at_user is a prefix of at_user_group.
func activityKeyType(key string) (string, bool) {
	best := ""
	for _, t := range activityTypes {
		if len(t) <= len(best) || len(key) <= len(t)+1 || !strings.HasPrefix(key, t) {
			continue
		}
		if sep := key[len(t)]; sep == '-' || sep == '.' {
			best = t
		}
	}
	return best, best != ""
}

// activityFound is where the lookup found a key.
type activityFound struct {
	feedTS  string
	cleared bool
}

// activityLookup is the result of looking keys up before any write.
type activityLookup struct {
	found map[string]activityFound
	// capped holds the types with a walk that stopped at the page cap while
	// keys were still missing. A missing key of such a type may exist further
	// back, so it is never reported as not found.
	capped map[string]bool
}

// lookupActivity finds every key in the feed. Per type it makes one walk over
// the items in the state named by clearedFirst (cleared or live), then a
// second over the other state for whatever the first missed. A key present in
// both is reported in the first state. keysByType maps a type to its keys, and
// types gives the order to walk in. Any failed request is returned raw, and
// the caller must not write.
func lookupActivity(ctx context.Context, client *api.Client, types []string, keysByType map[string][]string, clearedFirst bool) (*activityLookup, error) {
	l := &activityLookup{found: map[string]activityFound{}, capped: map[string]bool{}}
	for _, typ := range types {
		for _, cleared := range []bool{clearedFirst, !clearedFirst} {
			missing := map[string]bool{}
			for _, k := range keysByType[typ] {
				if _, ok := l.found[k]; !ok {
					missing[k] = true
				}
			}
			if len(missing) == 0 {
				break
			}
			capped, err := l.walk(ctx, client, typ, cleared, missing)
			if err != nil {
				return nil, err
			}
			if capped {
				l.capped[typ] = true
			}
		}
	}
	return l, nil
}

// walk reads one type's feed until every missing key is found, the feed ends,
// or the page cap is reached. It reports true only for the last of those.
func (l *activityLookup) walk(ctx context.Context, client *api.Client, typ string, cleared bool, missing map[string]bool) (capped bool, err error) {
	q := activityFeedQuery{types: []string{typ}, limit: activityFeedMaxLimit, cleared: cleared}
	for range activityLookupMaxPages {
		// A read, so it takes the rate-limit retry.
		items, next, err := fetchActivityFeed(ctx, client.RetryInternalForm, q)
		if err != nil {
			return false, err
		}
		for _, it := range items {
			if missing[it.Key] {
				l.found[it.Key] = activityFound{feedTS: string(it.FeedTS), cleared: cleared}
				delete(missing, it.Key)
			}
		}
		if len(missing) == 0 || next == "" {
			return false, nil
		}
		q.cursor = next
	}
	return true, nil
}

func (c *ActivityClearCmd) Run(cli *CLI) error {
	return runActivityOp(cli, c.Keys, activityClearOp)
}

func (c *ActivityUnclearCmd) Run(cli *CLI) error {
	return runActivityOp(cli, c.Keys, activityUnclearOp)
}

func runActivityOp(cli *CLI, keys []string, op activityOp) error {
	// Parse every key before any request. The type is both the feed filter
	// for the lookup and a required parameter of the write.
	keyType := make(map[string]string, len(keys))
	keysByType := map[string][]string{}
	var types []string
	for _, key := range keys {
		if _, seen := keyType[key]; seen {
			continue
		}
		typ, ok := activityKeyType(key)
		if !ok {
			return &output.Error{
				Err:    "invalid_input",
				Input:  key,
				Detail: fmt.Sprintf("%q is not an activity key: a key starts with its item type, as in at_user-C01ABC-1709251200.000100", key),
				Hint:   "Copy the key from '" + op.listCmd + "'.",
				Code:   output.ExitGeneral,
			}
		}
		keyType[key] = typ
		if _, ok := keysByType[typ]; !ok {
			types = append(types, typ)
		}
		keysByType[typ] = append(keysByType[typ], key)
	}

	client, err := cli.NewSessionClient()
	if err != nil {
		return err
	}
	p := cli.NewPrinter()
	ctx, cancel := cli.Context()
	defer cancel()

	// Slack answers ok to an archive or unarchive of a key that names
	// nothing, so the feed is the only evidence an item exists. Every lookup
	// finishes before the first write.
	lookup, err := lookupActivity(ctx, client, types, keysByType, op.fromCleared)
	if err != nil {
		return abortWithTrailer(p, cli.activityFatal(err), 0)
	}

	errorCount := 0
	// A repeated key gets one write. Its later rows repeat the first status.
	status := map[string]string{}
	for _, key := range keys {
		typ := keyType[key]
		found, ok := lookup.found[key]
		if !ok {
			errorCount++
			if err := p.PrintItem(activityMissRow(key, typ, lookup.capped[typ], op)); err != nil {
				return err
			}
			continue
		}
		if _, done := status[key]; !done {
			if found.cleared != op.fromCleared {
				// Already the state asked for, so no write.
				status[key] = op.already
			} else {
				// Sets state and is idempotent, so it takes the retry. No
				// error from either write is known to be about one item, so
				// every one aborts the run.
				_, err := client.RetryInternalForm(ctx, op.endpoint, map[string]string{
					"type": typ,
					"key":  key,
					"ts":   found.feedTS,
				})
				if err != nil {
					return abortWithTrailer(p, cli.activityFatal(err), errorCount)
				}
				status[key] = op.done
			}
		}
		if err := p.PrintItem(map[string]any{"key": key, "status": status[key]}); err != nil {
			return err
		}
	}

	if err := p.PrintMeta(output.Meta{ErrorCount: errorCount}); err != nil {
		return err
	}
	if errorCount > 0 {
		return &output.ExitError{Code: output.ExitGeneral}
	}
	return nil
}

// activityMissRow is the error row for a key the lookup did not find. capped
// says a walk for the key's type stopped at the page cap, which makes "not
// found" a claim the lookup cannot back.
func activityMissRow(key, typ string, capped bool, op activityOp) map[string]any {
	row := map[string]any{"key": key}
	if capped {
		row["error"] = "activity_lookup_incomplete"
		row["detail"] = fmt.Sprintf("not among the newest %d %s items, live or cleared; older items were not read", activityLookupMaxPages*activityFeedMaxLimit, typ)
		row["hint"] = "The item may be older than the lookup reaches, or not exist. Nothing was written for this key. Check the key against '" + op.listCmd + " --type " + typ + "', or ask the user to change it in Slack."
		return row
	}
	row["error"] = "activity_not_found"
	row["detail"] = "no " + typ + " item with this key, live or cleared"
	row["hint"] = "Run '" + op.listCmd + "' for current keys."
	return row
}
