package cmd_test

import (
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/tammersaleh/slack-cli/internal/output"
)

// activityMock models activity.feed and activity.archive as measured live.
//
// activity.feed needs `mode` and `types`, serves 1-50 rows per page (20 when
// `limit` is absent), filters by type, and answers from one of two sets: the
// live items, or the cleared ones under archive_only=true. unread_only=true
// drops read items. The cursor is the offset of the next row.
//
// activity.archive answers ok for any key, including one that names no item,
// which is the behavior the clear command has to defend against. A key that
// does name a live item moves it to the cleared set.
type activityMock struct {
	mu         sync.Mutex
	live       []map[string]any
	cleared    []map[string]any
	feeds      []url.Values
	archives   []url.Values
	unarchives []url.Values

	// feedErr, when set, is called for each feed request with its 1-based
	// ordinal and may return a Slack error code to answer with.
	feedErr func(n int, form url.Values) string
	// archiveErr is the same for activity.archive.
	archiveErr func(n int, form url.Values) string
	// unarchiveErr is the same for activity.unarchive.
	unarchiveErr func(n int, form url.Values) string
}

func (m *activityMock) mux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/activity.feed", m.feed)
	mux.HandleFunc("/api/activity.archive", m.archive)
	mux.HandleFunc("/api/activity.unarchive", m.unarchive)
	return mux
}

func (m *activityMock) feed(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	form := cloneForm(r.PostForm)

	m.mu.Lock()
	defer m.mu.Unlock()
	m.feeds = append(m.feeds, form)

	if m.feedErr != nil {
		if code := m.feedErr(len(m.feeds), form); code != "" {
			slackErr(w, code)
			return
		}
	}
	if form.Get("mode") == "" || form.Get("types") == "" {
		slackErr(w, "invalid_arguments")
		return
	}
	limit := 20
	if v := form.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 50 {
			slackErr(w, "invalid_arguments")
			return
		}
		limit = n
	}

	types := map[string]bool{}
	for t := range strings.SplitSeq(form.Get("types"), ",") {
		// Slack checks each name against its enum.
		if !slices.Contains(allActivityTypes, t) {
			slackErr(w, "invalid_arguments")
			return
		}
		types[t] = true
	}
	source := m.live
	if form.Get("archive_only") == "true" {
		source = m.cleared
	}
	var matched []map[string]any
	for _, it := range source {
		typ, _ := it["item"].(map[string]any)["type"].(string)
		if !types[typ] {
			continue
		}
		if form.Get("unread_only") == "true" && it["is_unread"] != true {
			continue
		}
		matched = append(matched, it)
	}

	offset := 0
	if c := form.Get("cursor"); c != "" {
		n, err := strconv.Atoi(c)
		if err != nil || n < 0 || n > len(matched) {
			slackErr(w, "invalid_cursor")
			return
		}
		offset = n
	}
	end := min(offset+limit, len(matched))
	next := ""
	if end < len(matched) {
		next = strconv.Itoa(end)
	}
	page := matched[offset:end]
	if page == nil {
		page = []map[string]any{}
	}
	writeJSON(w, map[string]any{
		"ok":                true,
		"items":             page,
		"response_metadata": map[string]string{"next_cursor": next},
	})
}

func (m *activityMock) archive(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	form := cloneForm(r.PostForm)

	m.mu.Lock()
	defer m.mu.Unlock()
	m.archives = append(m.archives, form)

	if m.archiveErr != nil {
		if code := m.archiveErr(len(m.archives), form); code != "" {
			slackErr(w, code)
			return
		}
	}
	if form.Get("type") == "" || form.Get("key") == "" || form.Get("ts") == "" {
		slackErr(w, "invalid_args")
		return
	}
	for i, it := range m.live {
		if it["key"] == form.Get("key") {
			it["is_archived"] = true
			m.cleared = append(m.cleared, it)
			m.live = append(m.live[:i:i], m.live[i+1:]...)
			break
		}
	}
	// Slack answers ok whether or not the key named anything.
	writeJSON(w, map[string]any{"ok": true, "undo_key": 1})
}

// unarchive mirrors archive: ok for any key, and a key that names a cleared
// item moves it back to the live set.
func (m *activityMock) unarchive(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	form := cloneForm(r.PostForm)

	m.mu.Lock()
	defer m.mu.Unlock()
	m.unarchives = append(m.unarchives, form)

	if m.unarchiveErr != nil {
		if code := m.unarchiveErr(len(m.unarchives), form); code != "" {
			slackErr(w, code)
			return
		}
	}
	if form.Get("type") == "" || form.Get("key") == "" || form.Get("ts") == "" {
		slackErr(w, "invalid_args")
		return
	}
	for i, it := range m.cleared {
		if it["key"] == form.Get("key") {
			it["is_archived"] = false
			m.live = append(m.live, it)
			m.cleared = append(m.cleared[:i:i], m.cleared[i+1:]...)
			break
		}
	}
	writeJSON(w, map[string]any{"ok": true})
}

func (m *activityMock) unarchiveLog() []url.Values {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]url.Values(nil), m.unarchives...)
}

func cloneForm(v url.Values) url.Values {
	out := url.Values{}
	for k, vs := range v {
		if k == "token" {
			continue
		}
		out[k] = append([]string(nil), vs...)
	}
	return out
}

func (m *activityMock) feedLog() []url.Values {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]url.Values(nil), m.feeds...)
}

func (m *activityMock) archiveLog() []url.Values {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]url.Values(nil), m.archives...)
}

// activityItem builds a feed item whose `item` body is the given fields plus
// the type.
func activityItem(key, typ, feedTS string, unread bool, body map[string]any) map[string]any {
	item := map[string]any{"type": typ}
	maps.Copy(item, body)
	return map[string]any{
		"key":         key,
		"feed_ts":     feedTS,
		"is_unread":   unread,
		"is_archived": false,
		"is_bot":      nil,
		"version":     1,
		"item":        item,
	}
}

func mentionItem(key, feedTS string, unread bool) map[string]any {
	return activityItem(key, "at_user", feedTS, unread, map[string]any{
		"message": map[string]any{"channel": "C01ABC", "ts": feedTS, "author_user_id": "U01XYZ"},
	})
}

// mentionFixture is n at_user items, all unread, keyed at_user-C01ABC-<ts>.
func mentionFixture(n int) []map[string]any {
	items := make([]map[string]any, 0, n)
	for i := range n {
		ts := fmt.Sprintf("1709251200.%06d", i)
		items = append(items, mentionItem("at_user-C01ABC-"+ts, ts, true))
	}
	return items
}

func assertInvalidInput(t *testing.T, err error, wantInDetail string) {
	t.Helper()
	var oErr *output.Error
	if !errors.As(err, &oErr) {
		t.Fatalf("expected *output.Error, got %T: %v", err, err)
	}
	if oErr.Err != "invalid_input" {
		t.Errorf("error = %q, want invalid_input", oErr.Err)
	}
	if !strings.Contains(oErr.Detail, wantInDetail) {
		t.Errorf("detail = %q, want it to contain %q", oErr.Detail, wantInDetail)
	}
}

// allActivityTypes is the measured list of types activity.feed accepts, kept
// apart from the command's own list so a typo there fails against the mock.
var allActivityTypes = []string{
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

func TestActivityList_DefaultRequest(t *testing.T) {
	m := &activityMock{live: mentionFixture(2)}
	out, err := runWithMockSession(t, m.mux(), "activity", "list")
	if err != nil {
		t.Fatal(err)
	}
	rows, meta := savedRows(t, out)
	if len(rows) != 2 {
		t.Errorf("rows = %d, want 2", len(rows))
	}
	if meta["has_more"] != false {
		t.Errorf("trailer = %v, want has_more false", meta)
	}

	feeds := m.feedLog()
	if len(feeds) != 1 {
		t.Fatalf("activity.feed requests = %d, want 1", len(feeds))
	}
	want := url.Values{
		"mode":              {"chrono_v1"},
		"is_activity_inbox": {"true"},
		"limit":             {"20"},
		"unread_only":       {"true"},
		"types":             {strings.Join(allActivityTypes, ",")},
	}
	if !reflect.DeepEqual(feeds[0], want) {
		t.Errorf("request = %v\nwant      %v", feeds[0], want)
	}
}

func TestActivityList_ReadAndClearedFlags(t *testing.T) {
	tests := []struct {
		name            string
		args            []string
		wantUnreadOnly  string
		wantArchiveOnly string
		wantKeys        []string
	}{
		{"default lists unread only", nil, "true", "", []string{"at_user-C01ABC-1.000001"}},
		{"include-read drops unread_only", []string{"--include-read"}, "", "", []string{"at_user-C01ABC-1.000001", "at_user-C01ABC-1.000002"}},
		{"cleared sends archive_only", []string{"--cleared"}, "", "true", []string{"at_user-C01ABC-1.000003", "at_user-C01ABC-1.000004"}},
		{"cleared with include-read", []string{"--cleared", "--include-read"}, "", "true", []string{"at_user-C01ABC-1.000003", "at_user-C01ABC-1.000004"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &activityMock{
				live: []map[string]any{
					mentionItem("at_user-C01ABC-1.000001", "1.000001", true),
					mentionItem("at_user-C01ABC-1.000002", "1.000002", false),
				},
				cleared: []map[string]any{
					mentionItem("at_user-C01ABC-1.000003", "1.000003", true),
					mentionItem("at_user-C01ABC-1.000004", "1.000004", false),
				},
			}
			out, err := runWithMockSession(t, m.mux(), append([]string{"activity", "list"}, tt.args...)...)
			if err != nil {
				t.Fatal(err)
			}
			feeds := m.feedLog()
			if len(feeds) != 1 {
				t.Fatalf("requests = %d, want 1", len(feeds))
			}
			if got := feeds[0].Get("unread_only"); got != tt.wantUnreadOnly {
				t.Errorf("unread_only = %q, want %q", got, tt.wantUnreadOnly)
			}
			if got := feeds[0].Get("archive_only"); got != tt.wantArchiveOnly {
				t.Errorf("archive_only = %q, want %q", got, tt.wantArchiveOnly)
			}
			rows, _ := savedRows(t, out)
			var keys []string
			for _, r := range rows {
				keys = append(keys, r["key"].(string))
			}
			if !reflect.DeepEqual(keys, tt.wantKeys) {
				t.Errorf("keys = %v, want %v", keys, tt.wantKeys)
			}
		})
	}
}

func TestActivityList_TypeNarrowsAndDedupes(t *testing.T) {
	m := &activityMock{live: []map[string]any{
		mentionItem("at_user-C01ABC-1.000001", "1.000001", true),
		activityItem("dm-D01ABC", "dm", "1.000002", true, nil),
		activityItem("keyword-C01ABC-1.000003", "keyword", "1.000003", true, nil),
	}}
	out, err := runWithMockSession(t, m.mux(), "activity", "list",
		"--type", "dm", "--type", "at_user", "--type", "dm")
	if err != nil {
		t.Fatal(err)
	}
	feeds := m.feedLog()
	if len(feeds) != 1 {
		t.Fatalf("requests = %d, want 1", len(feeds))
	}
	if got := feeds[0].Get("types"); got != "dm,at_user" {
		t.Errorf("types = %q, want dm,at_user", got)
	}
	rows, _ := savedRows(t, out)
	if len(rows) != 2 {
		t.Errorf("rows = %d, want 2 (the keyword item is filtered by Slack)", len(rows))
	}
}

func TestActivityList_InvalidInputMakesNoRequest(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		wantDetail string
	}{
		{"unknown type", []string{"--type", "thread_reply"}, "thread_v2"},
		{"limit 0", []string{"--limit", "0"}, "between 1 and 50"},
		{"limit negative", []string{"--limit=-1"}, "between 1 and 50"},
		{"limit 51", []string{"--limit", "51"}, "between 1 and 50"},
		{"all with cursor", []string{"--all", "--cursor", "5"}, "mutually exclusive"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &activityMock{live: mentionFixture(1)}
			out, err := runWithMockSession(t, m.mux(), append([]string{"activity", "list"}, tt.args...)...)
			assertInvalidInput(t, err, tt.wantDetail)
			if out != "" {
				t.Errorf("stdout = %q, want empty", out)
			}
			if n := len(m.feedLog()); n != 0 {
				t.Errorf("activity.feed requests = %d, want 0", n)
			}
		})
	}
}

func TestActivityList_LimitBounds(t *testing.T) {
	for _, limit := range []int{1, 50} {
		t.Run(strconv.Itoa(limit), func(t *testing.T) {
			m := &activityMock{live: mentionFixture(60)}
			out, err := runWithMockSession(t, m.mux(), "activity", "list", "--limit", strconv.Itoa(limit))
			if err != nil {
				t.Fatal(err)
			}
			rows, meta := savedRows(t, out)
			if len(rows) != limit {
				t.Errorf("rows = %d, want %d", len(rows), limit)
			}
			if meta["has_more"] != true || meta["next_cursor"] != strconv.Itoa(limit) {
				t.Errorf("trailer = %v, want has_more with next_cursor %d", meta, limit)
			}
			if got := m.feedLog()[0].Get("limit"); got != strconv.Itoa(limit) {
				t.Errorf("limit sent = %q, want %d", got, limit)
			}
		})
	}
}

func TestActivityList_CursorAndAll(t *testing.T) {
	t.Run("cursor continues", func(t *testing.T) {
		m := &activityMock{live: mentionFixture(5)}
		out, err := runWithMockSession(t, m.mux(), "activity", "list", "--limit", "2", "--cursor", "2")
		if err != nil {
			t.Fatal(err)
		}
		rows, meta := savedRows(t, out)
		if len(rows) != 2 || rows[0]["key"] != "at_user-C01ABC-1709251200.000002" {
			t.Errorf("rows = %v, want the third and fourth items", rows)
		}
		if meta["has_more"] != true || meta["next_cursor"] != "4" {
			t.Errorf("trailer = %v, want next_cursor 4", meta)
		}
		if got := m.feedLog()[0].Get("cursor"); got != "2" {
			t.Errorf("cursor sent = %q, want 2", got)
		}
	})

	t.Run("all walks every page", func(t *testing.T) {
		m := &activityMock{live: mentionFixture(5)}
		out, err := runWithMockSession(t, m.mux(), "activity", "list", "--limit", "2", "--all")
		if err != nil {
			t.Fatal(err)
		}
		rows, meta := savedRows(t, out)
		if len(rows) != 5 {
			t.Errorf("rows = %d, want 5", len(rows))
		}
		if meta["has_more"] != false {
			t.Errorf("trailer = %v, want has_more false", meta)
		}
		feeds := m.feedLog()
		if len(feeds) != 3 {
			t.Fatalf("requests = %d, want 3", len(feeds))
		}
		for i, f := range feeds {
			// The filters are paging state: every page carries them.
			if f.Get("limit") != "2" || f.Get("unread_only") != "true" || f.Get("mode") != "chrono_v1" {
				t.Errorf("request %d = %v, want limit, unread_only, and mode on every page", i, f)
			}
		}
	})
}

func TestActivityList_MidStreamFailureKeepsTrailer(t *testing.T) {
	m := &activityMock{live: mentionFixture(4)}
	m.feedErr = func(n int, _ url.Values) string {
		if n == 2 {
			return "fatal_error"
		}
		return ""
	}
	out, err := runWithMockSession(t, m.mux(), "activity", "list", "--limit", "2", "--all")
	var oErr *output.Error
	if !errors.As(err, &oErr) || oErr.Err != "fatal_error" {
		t.Fatalf("err = %v, want fatal_error", err)
	}
	meta := assertFatalPage(t, out, "fatal_error", 2)
	if meta["has_more"] != true || meta["next_cursor"] != "2" {
		t.Errorf("trailer = %v, want has_more with the failed page's cursor 2", meta)
	}
}

func TestActivityList_SessionTokenRequired(t *testing.T) {
	m := &activityMock{}
	_, err := runWithMock(t, m.mux(), "activity", "list")
	var oErr *output.Error
	if !errors.As(err, &oErr) || oErr.Err != "session_token_required" {
		t.Fatalf("err = %v, want session_token_required", err)
	}
	if n := len(m.feedLog()); n != 0 {
		t.Errorf("requests = %d, want 0", n)
	}
}

func TestActivityList_RowShapes(t *testing.T) {
	tests := []struct {
		name string
		item map[string]any
		want map[string]any
	}{
		{
			name: "at_user",
			item: activityItem("at_user-C01ABC-1709251200.000100", "at_user", "1709251200.000100", true, map[string]any{
				"message": map[string]any{"channel": "C01ABC", "ts": "1709251200.000100", "author_user_id": "U01XYZ"},
			}),
			want: map[string]any{
				"key": "at_user-C01ABC-1709251200.000100", "type": "at_user",
				"ts": "1709251200.000100", "ts_iso": "2024-03-01T00:00:00Z",
				"is_unread": true, "is_cleared": false,
				"channel_id": "C01ABC", "message_ts": "1709251200.000100",
				"message_ts_iso": "2024-03-01T00:00:00Z", "user_id": "U01XYZ",
			},
		},
		{
			name: "message_reaction names the reactor",
			item: activityItem("message_reaction-C01ABC-1709251200.000100", "message_reaction", "1709251300.000000", false, map[string]any{
				"message":  map[string]any{"channel": "C01ABC", "ts": "1709251200.000100", "author_user_id": "U01XYZ"},
				"reaction": map[string]any{"name": "tada", "user": "U02MGR"},
			}),
			want: map[string]any{
				"key": "message_reaction-C01ABC-1709251200.000100", "type": "message_reaction",
				"ts": "1709251300.000000", "ts_iso": "2024-03-01T00:01:40Z",
				"is_unread": false, "is_cleared": false,
				"channel_id": "C01ABC", "message_ts": "1709251200.000100",
				"message_ts_iso": "2024-03-01T00:00:00Z",
				"user_id":        "U02MGR", "reaction": "tada",
			},
		},
		{
			name: "thread_v2",
			item: activityItem("thread_v2-C01ABC-1709251200.000100", "thread_v2", "1709251300.000000", true, map[string]any{
				"bundle_info": map[string]any{"payload": map[string]any{"thread_entry": map[string]any{
					"channel_id": "C01ABC", "thread_ts": "1709251200.000100",
					"latest_ts": "1709251300.000000", "unread_msg_count": 3,
				}}},
			}),
			want: map[string]any{
				"key": "thread_v2-C01ABC-1709251200.000100", "type": "thread_v2",
				"ts": "1709251300.000000", "ts_iso": "2024-03-01T00:01:40Z",
				"is_unread": true, "is_cleared": false,
				"channel_id": "C01ABC", "thread_ts": "1709251200.000100",
				"thread_ts_iso": "2024-03-01T00:00:00Z",
				"message_ts":    "1709251300.000000", "message_ts_iso": "2024-03-01T00:01:40Z",
				"unread_count": float64(3),
			},
		},
		{
			name: "dm",
			item: activityItem("dm-D01ABC", "dm", "1709251200.000100", true, map[string]any{
				"bundle_info": map[string]any{"payload": map[string]any{"dm_entry": map[string]any{
					"latest_message": map[string]any{"channel": "D01ABC", "ts": "1709251200.000100"},
				}}},
			}),
			want: map[string]any{
				"key": "dm-D01ABC", "type": "dm",
				"ts": "1709251200.000100", "ts_iso": "2024-03-01T00:00:00Z",
				"is_unread": true, "is_cleared": false,
				"channel_id": "D01ABC", "message_ts": "1709251200.000100",
				"message_ts_iso": "2024-03-01T00:00:00Z",
			},
		},
		{
			name: "bot_dm_bundle with a boolean is_bot",
			item: func() map[string]any {
				it := activityItem("bot_dm_bundle-D01ABC", "bot_dm_bundle", "1709251200.000100", true, map[string]any{
					"bundle_info": map[string]any{
						"unread_count": 2,
						"payload": map[string]any{
							"message": map[string]any{"channel": "D01ABC", "ts": "1709251200.000100"},
						},
					},
				})
				it["is_bot"] = true
				return it
			}(),
			want: map[string]any{
				"key": "bot_dm_bundle-D01ABC", "type": "bot_dm_bundle",
				"ts": "1709251200.000100", "ts_iso": "2024-03-01T00:00:00Z",
				"is_unread": true, "is_cleared": false, "is_bot": true,
				"channel_id": "D01ABC", "message_ts": "1709251200.000100",
				"message_ts_iso": "2024-03-01T00:00:00Z",
				"unread_count":   float64(2),
			},
		},
		{
			name: "quietly_added_to_channel",
			item: activityItem("quietly_added_to_channel.12345", "quietly_added_to_channel", "1709251200.000100", true, map[string]any{
				"quietly_added_to_channel_payload": map[string]any{
					"channel_id": "C01ABC", "inviter_user_id": "U02MGR", "inviter_team_id": "T01ABC",
				},
				"linked_item_id": "x",
			}),
			want: map[string]any{
				"key": "quietly_added_to_channel.12345", "type": "quietly_added_to_channel",
				"ts": "1709251200.000100", "ts_iso": "2024-03-01T00:00:00Z",
				"is_unread": true, "is_cleared": false,
				"channel_id": "C01ABC", "user_id": "U02MGR",
			},
		},
		{
			name: "a type with no extractor keeps the base fields",
			item: activityItem("saved_reminder-xyz", "saved_reminder", "1709251200.000100", true, map[string]any{
				"something_new": map[string]any{"a": 1},
			}),
			want: map[string]any{
				"key": "saved_reminder-xyz", "type": "saved_reminder",
				"ts": "1709251200.000100", "ts_iso": "2024-03-01T00:00:00Z",
				"is_unread": true, "is_cleared": false,
			},
		},
		{
			name: "a known field of the wrong shape does not fail the page",
			item: activityItem("at_user-C01ABC-1709251200.000100", "at_user", "1709251200.000100", true, map[string]any{
				"message": "not an object",
			}),
			want: map[string]any{
				"key": "at_user-C01ABC-1709251200.000100", "type": "at_user",
				"ts": "1709251200.000100", "ts_iso": "2024-03-01T00:00:00Z",
				"is_unread": true, "is_cleared": false,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &activityMock{live: []map[string]any{tt.item}}
			out, err := runWithMockSession(t, m.mux(), "activity", "list", "--include-read")
			if err != nil {
				t.Fatal(err)
			}
			rows, _ := savedRows(t, out)
			if len(rows) != 1 {
				t.Fatalf("rows = %d, want 1:\n%s", len(rows), out)
			}
			if !reflect.DeepEqual(rows[0], tt.want) {
				t.Errorf("row = %v\nwant  %v", rows[0], tt.want)
			}
		})
	}
}

func TestActivityList_ClearedRowIsMarked(t *testing.T) {
	it := mentionItem("at_user-C01ABC-1.000001", "1.000001", false)
	it["is_archived"] = true
	m := &activityMock{cleared: []map[string]any{it}}
	out, err := runWithMockSession(t, m.mux(), "activity", "list", "--cleared")
	if err != nil {
		t.Fatal(err)
	}
	rows, _ := savedRows(t, out)
	if len(rows) != 1 || rows[0]["is_cleared"] != true {
		t.Errorf("rows = %v, want one row with is_cleared true", rows)
	}
}

func TestActivityList_EnrichesNames(t *testing.T) {
	m := &activityMock{live: mentionFixture(1)}
	mux := m.mux()
	mux.HandleFunc("/api/conversations.info", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"ok": true, "channel": map[string]any{"id": "C01ABC", "name": "general"}})
	})
	mux.HandleFunc("/api/users.info", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"ok": true, "user": map[string]any{"id": "U01XYZ", "name": "alice"}})
	})
	out, err := runWithMockSession(t, mux, "activity", "list")
	if err != nil {
		t.Fatal(err)
	}
	rows, _ := savedRows(t, out)
	if rows[0]["channel_name"] != "general" || rows[0]["user_name"] != "alice" {
		t.Errorf("row = %v, want channel_name general and user_name alice", rows[0])
	}
}

// --- activity clear ---

func assertArchive(t *testing.T, got url.Values, typ, key, ts string) {
	t.Helper()
	want := url.Values{"type": {typ}, "key": {key}, "ts": {ts}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("activity.archive form = %v, want %v", got, want)
	}
}

func TestActivityClear_FoundLive(t *testing.T) {
	// The item is read: the lookup must not send unread_only.
	m := &activityMock{live: []map[string]any{
		mentionItem("at_user-C01ABC-1.000001", "1.000009", false),
	}}
	out, err := runWithMockSession(t, m.mux(), "activity", "clear", "at_user-C01ABC-1.000001")
	if err != nil {
		t.Fatal(err)
	}
	rows, meta := rowsAndMeta(t, out)
	want := []map[string]any{{"key": "at_user-C01ABC-1.000001", "status": "cleared"}}
	if !reflect.DeepEqual(rows, want) {
		t.Errorf("rows = %v, want %v", rows, want)
	}
	if meta["has_more"] != false || meta["error_count"] != nil {
		t.Errorf("trailer = %v, want a clean one", meta)
	}

	archives := m.archiveLog()
	if len(archives) != 1 {
		t.Fatalf("activity.archive calls = %d, want 1", len(archives))
	}
	// ts is the item's feed_ts, not the timestamp inside the key.
	assertArchive(t, archives[0], "at_user", "at_user-C01ABC-1.000001", "1.000009")

	feeds := m.feedLog()
	if len(feeds) != 1 {
		t.Fatalf("activity.feed calls = %d, want 1", len(feeds))
	}
	wantFeed := url.Values{
		"mode":              {"chrono_v1"},
		"is_activity_inbox": {"true"},
		"limit":             {"50"},
		"types":             {"at_user"},
	}
	if !reflect.DeepEqual(feeds[0], wantFeed) {
		t.Errorf("lookup request = %v\nwant             %v", feeds[0], wantFeed)
	}
}

func TestActivityClear_AlreadyCleared(t *testing.T) {
	m := &activityMock{cleared: []map[string]any{
		mentionItem("at_user-C01ABC-1.000001", "1.000001", false),
	}}
	out, err := runWithMockSession(t, m.mux(), "activity", "clear", "at_user-C01ABC-1.000001")
	if err != nil {
		t.Fatal(err)
	}
	rows, _ := rowsAndMeta(t, out)
	want := []map[string]any{{"key": "at_user-C01ABC-1.000001", "status": "already_cleared"}}
	if !reflect.DeepEqual(rows, want) {
		t.Errorf("rows = %v, want %v", rows, want)
	}
	if n := len(m.archiveLog()); n != 0 {
		t.Errorf("activity.archive calls = %d, want 0", n)
	}
	feeds := m.feedLog()
	if len(feeds) != 2 || feeds[0].Get("archive_only") != "" || feeds[1].Get("archive_only") != "true" {
		t.Errorf("lookups = %v, want the live feed then the cleared feed", feeds)
	}
}

// TestActivityClear_NotFoundMakesNoArchiveCall is the guard the command exists
// for: Slack answers ok to an archive of a key that names nothing, so a key the
// lookup did not find must never reach activity.archive.
func TestActivityClear_NotFoundMakesNoArchiveCall(t *testing.T) {
	m := &activityMock{live: mentionFixture(3)}
	out, err := runWithMockSession(t, m.mux(), "activity", "clear", "at_user-C01ABC-9.000009")
	assertExitError(t, err)

	rows, meta := rowsAndMeta(t, out)
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1:\n%s", len(rows), out)
	}
	if rows[0]["key"] != "at_user-C01ABC-9.000009" || rows[0]["error"] != "activity_not_found" {
		t.Errorf("row = %v, want an activity_not_found row for the key", rows[0])
	}
	if _, has := rows[0]["status"]; has {
		t.Errorf("row = %v, an error row must carry no status", rows[0])
	}
	if hint, _ := rows[0]["hint"].(string); !strings.Contains(hint, "slack activity list --include-read") {
		t.Errorf("hint = %q, want it to point at 'activity list --include-read'", hint)
	}
	if meta["error_count"] != float64(1) || meta["has_more"] != false {
		t.Errorf("trailer = %v, want error_count 1", meta)
	}
	if calls := m.archiveLog(); len(calls) != 0 {
		t.Errorf("activity.archive calls = %v, want none for a key the lookup did not find", calls)
	}
	if calls := m.unarchiveLog(); len(calls) != 0 {
		t.Errorf("activity.unarchive calls = %v, want none from clear", calls)
	}
}

func TestActivityClear_MalformedKeyMakesNoRequest(t *testing.T) {
	for _, key := range []string{"nonsense", "at_userC01ABC", "thread_reply-C01ABC-1.1", "at_user", "at_user-", "at_user.", "C01ABC-at_user-1.1"} {
		t.Run(key, func(t *testing.T) {
			m := &activityMock{live: mentionFixture(1)}
			// A good key first: one bad key must stop the whole command.
			out, err := runWithMockSession(t, m.mux(), "activity", "clear", "at_user-C01ABC-1709251200.000000", key)
			assertInvalidInput(t, err, key)
			if out != "" {
				t.Errorf("stdout = %q, want empty", out)
			}
			if len(m.feedLog()) != 0 || len(m.archiveLog()) != 0 {
				t.Errorf("requests: %d feed, %d archive, want none", len(m.feedLog()), len(m.archiveLog()))
			}
		})
	}
}

// The type is the longest known prefix: at_user_group must not parse as at_user.
func TestActivityClear_LongestTypePrefix(t *testing.T) {
	m := &activityMock{live: []map[string]any{
		activityItem("at_user_group-C01ABC-1.000001", "at_user_group", "1.000001", false, nil),
		activityItem("quietly_added_to_channel.42", "quietly_added_to_channel", "1.000002", false, nil),
	}}
	out, err := runWithMockSession(t, m.mux(), "activity", "clear",
		"at_user_group-C01ABC-1.000001", "quietly_added_to_channel.42")
	if err != nil {
		t.Fatal(err)
	}
	rows, _ := rowsAndMeta(t, out)
	if len(rows) != 2 || rows[0]["status"] != "cleared" || rows[1]["status"] != "cleared" {
		t.Errorf("rows = %v, want two cleared rows", rows)
	}
	archives := m.archiveLog()
	if len(archives) != 2 {
		t.Fatalf("archive calls = %d, want 2", len(archives))
	}
	assertArchive(t, archives[0], "at_user_group", "at_user_group-C01ABC-1.000001", "1.000001")
	assertArchive(t, archives[1], "quietly_added_to_channel", "quietly_added_to_channel.42", "1.000002")
}

func TestActivityClear_KeysOfOneTypeShareOneWalk(t *testing.T) {
	// 120 items: the two keys sit on pages 1 and 2 of 50, so the walk stops
	// after page 2 and never asks for page 3.
	items := mentionFixture(120)
	first := items[3]["key"].(string)
	second := items[70]["key"].(string)
	m := &activityMock{live: items}

	out, err := runWithMockSession(t, m.mux(), "activity", "clear", second, first)
	if err != nil {
		t.Fatal(err)
	}
	rows, _ := rowsAndMeta(t, out)
	want := []map[string]any{{"key": second, "status": "cleared"}, {"key": first, "status": "cleared"}}
	if !reflect.DeepEqual(rows, want) {
		t.Errorf("rows = %v, want %v", rows, want)
	}
	feeds := m.feedLog()
	if len(feeds) != 2 {
		t.Fatalf("activity.feed calls = %d, want 2 (one walk, stopped once both keys were found)", len(feeds))
	}
	if feeds[0].Get("cursor") != "" || feeds[1].Get("cursor") != "50" {
		t.Errorf("cursors = %q, %q, want a single walk", feeds[0].Get("cursor"), feeds[1].Get("cursor"))
	}
	if n := len(m.archiveLog()); n != 2 {
		t.Errorf("archive calls = %d, want 2", n)
	}
}

func TestActivityClear_CappedWalkIsIncompleteNotNotFound(t *testing.T) {
	// 20 pages of 50 is the cap. 1001 items leaves one row past it.
	t.Run("live walk capped", func(t *testing.T) {
		m := &activityMock{live: mentionFixture(1001)}
		out, err := runWithMockSession(t, m.mux(), "activity", "clear", "at_user-C01ABC-9.000009")
		assertExitError(t, err)
		rows, meta := rowsAndMeta(t, out)
		if len(rows) != 1 || rows[0]["error"] != "activity_lookup_incomplete" {
			t.Fatalf("rows = %v, want one activity_lookup_incomplete row", rows)
		}
		if rows[0]["hint"] == nil || rows[0]["hint"] == "" {
			t.Errorf("row = %v, want a hint", rows[0])
		}
		if meta["error_count"] != float64(1) {
			t.Errorf("trailer = %v, want error_count 1", meta)
		}
		feeds := m.feedLog()
		live, cleared := 0, 0
		for _, f := range feeds {
			if f.Get("archive_only") == "true" {
				cleared++
			} else {
				live++
			}
		}
		if live != 20 {
			t.Errorf("live feed pages = %d, want the cap of 20", live)
		}
		if cleared != 1 {
			t.Errorf("cleared feed pages = %d, want 1", cleared)
		}
		if n := len(m.archiveLog()); n != 0 {
			t.Errorf("archive calls = %d, want 0", n)
		}
	})

	t.Run("cleared walk capped", func(t *testing.T) {
		m := &activityMock{cleared: mentionFixture(1001)}
		out, err := runWithMockSession(t, m.mux(), "activity", "clear", "at_user-C01ABC-9.000009")
		assertExitError(t, err)
		rows, _ := rowsAndMeta(t, out)
		if len(rows) != 1 || rows[0]["error"] != "activity_lookup_incomplete" {
			t.Fatalf("rows = %v, want one activity_lookup_incomplete row", rows)
		}
	})

	t.Run("exactly the cap is exhausted, so not found", func(t *testing.T) {
		m := &activityMock{live: mentionFixture(1000)}
		out, err := runWithMockSession(t, m.mux(), "activity", "clear", "at_user-C01ABC-9.000009")
		assertExitError(t, err)
		rows, _ := rowsAndMeta(t, out)
		if len(rows) != 1 || rows[0]["error"] != "activity_not_found" {
			t.Fatalf("rows = %v, want one activity_not_found row", rows)
		}
	})

	t.Run("a key found on the last page of a capped walk is cleared", func(t *testing.T) {
		items := mentionFixture(1001)
		key := items[999]["key"].(string)
		m := &activityMock{live: items}
		out, err := runWithMockSession(t, m.mux(), "activity", "clear", key)
		if err != nil {
			t.Fatal(err)
		}
		rows, _ := rowsAndMeta(t, out)
		if len(rows) != 1 || rows[0]["status"] != "cleared" {
			t.Fatalf("rows = %v, want one cleared row", rows)
		}
	})
}

func TestActivityClear_TwoTypesPrintInInputOrder(t *testing.T) {
	m := &activityMock{
		live: []map[string]any{
			mentionItem("at_user-C01ABC-1.000001", "1.000001", false),
			activityItem("dm-D01ABC", "dm", "1.000002", true, nil),
		},
		cleared: []map[string]any{
			activityItem("dm-D02DEF", "dm", "1.000003", false, nil),
		},
	}
	out, err := runWithMockSession(t, m.mux(), "activity", "clear",
		"dm-D01ABC", "at_user-C01ABC-9.000009", "dm-D02DEF", "at_user-C01ABC-1.000001")
	assertExitError(t, err)

	rows, meta := rowsAndMeta(t, out)
	want := []map[string]any{
		{"key": "dm-D01ABC", "status": "cleared"},
		{"key": "at_user-C01ABC-9.000009", "error": "activity_not_found"},
		{"key": "dm-D02DEF", "status": "already_cleared"},
		{"key": "at_user-C01ABC-1.000001", "status": "cleared"},
	}
	if len(rows) != len(want) {
		t.Fatalf("rows = %v, want %d rows", rows, len(want))
	}
	for i, w := range want {
		for k, v := range w {
			if rows[i][k] != v {
				t.Errorf("row %d = %v, want %s=%v", i, rows[i], k, v)
			}
		}
	}
	if meta["error_count"] != float64(1) {
		t.Errorf("trailer = %v, want error_count 1", meta)
	}
	archives := m.archiveLog()
	if len(archives) != 2 {
		t.Fatalf("archive calls = %d, want 2", len(archives))
	}
	assertArchive(t, archives[0], "dm", "dm-D01ABC", "1.000002")
	assertArchive(t, archives[1], "at_user", "at_user-C01ABC-1.000001", "1.000001")
}

func TestActivityClear_FailedLookupMakesNoArchiveCall(t *testing.T) {
	// The first type's lookup succeeds and finds its key. The second type's
	// lookup fails. No write may happen for either.
	m := &activityMock{live: []map[string]any{
		mentionItem("at_user-C01ABC-1.000001", "1.000001", false),
		activityItem("dm-D01ABC", "dm", "1.000002", true, nil),
	}}
	m.feedErr = func(_ int, form url.Values) string {
		if form.Get("types") == "dm" {
			return "fatal_error"
		}
		return ""
	}
	out, err := runWithMockSession(t, m.mux(), "activity", "clear", "at_user-C01ABC-1.000001", "dm-D01ABC")
	meta := assertFatalAbort(t, err, out, "fatal_error", output.ExitGeneral, 0)
	if meta["error_count"] != nil {
		t.Errorf("trailer = %v, want no error_count", meta)
	}
	if calls := m.archiveLog(); len(calls) != 0 {
		t.Errorf("activity.archive calls = %v, want none when a lookup failed", calls)
	}
}

func TestActivityClear_ArchiveFailureAbortsWithTrailer(t *testing.T) {
	m := &activityMock{live: []map[string]any{
		mentionItem("at_user-C01ABC-1.000001", "1.000001", false),
		mentionItem("at_user-C01ABC-1.000002", "1.000002", false),
		mentionItem("at_user-C01ABC-1.000003", "1.000003", false),
	}}
	m.archiveErr = func(n int, _ url.Values) string {
		if n == 2 {
			return "invalid_arguments"
		}
		return ""
	}
	out, err := runWithMockSession(t, m.mux(), "activity", "clear",
		"at_user-C01ABC-9.000009", "at_user-C01ABC-1.000001", "at_user-C01ABC-1.000002", "at_user-C01ABC-1.000003")
	meta := assertFatalAbort(t, err, out, "invalid_arguments", output.ExitGeneral, 2)
	if meta["error_count"] != float64(1) {
		t.Errorf("trailer = %v, want error_count 1 for the not-found row", meta)
	}
	rows, _ := rowsAndMeta(t, out)
	if rows[0]["error"] != "activity_not_found" || rows[1]["status"] != "cleared" {
		t.Errorf("rows = %v, want the not-found row then the first cleared row", rows)
	}
	if n := len(m.archiveLog()); n != 2 {
		t.Errorf("archive calls = %d, want 2 (nothing after the failure)", n)
	}
}

func TestActivityClear_DuplicateKeyMakesOneArchiveCall(t *testing.T) {
	m := &activityMock{live: []map[string]any{
		mentionItem("at_user-C01ABC-1.000001", "1.000001", false),
	}}
	out, err := runWithMockSession(t, m.mux(), "activity", "clear",
		"at_user-C01ABC-1.000001", "at_user-C01ABC-1.000001")
	if err != nil {
		t.Fatal(err)
	}
	rows, _ := rowsAndMeta(t, out)
	want := []map[string]any{
		{"key": "at_user-C01ABC-1.000001", "status": "cleared"},
		{"key": "at_user-C01ABC-1.000001", "status": "cleared"},
	}
	if !reflect.DeepEqual(rows, want) {
		t.Errorf("rows = %v, want %v", rows, want)
	}
	if n := len(m.archiveLog()); n != 1 {
		t.Errorf("archive calls = %d, want 1", n)
	}
	if n := len(m.feedLog()); n != 1 {
		t.Errorf("feed calls = %d, want 1", n)
	}
}

func TestActivityClear_DuplicateMissingKeyCountsEachRow(t *testing.T) {
	m := &activityMock{}
	out, err := runWithMockSession(t, m.mux(), "activity", "clear", "dm-D01ABC", "dm-D01ABC")
	assertExitError(t, err)
	rows, meta := rowsAndMeta(t, out)
	if len(rows) != 2 || rows[0]["error"] != "activity_not_found" || rows[1]["error"] != "activity_not_found" {
		t.Errorf("rows = %v, want two activity_not_found rows", rows)
	}
	if meta["error_count"] != float64(2) {
		t.Errorf("trailer = %v, want error_count 2", meta)
	}
}

func TestActivityClear_ArchiveRateLimitIsRetried(t *testing.T) {
	m := &activityMock{live: []map[string]any{
		mentionItem("at_user-C01ABC-1.000001", "1.000001", false),
	}}
	mux := rateLimitFirst("/api/activity.archive", m.mux())

	out, err := runWithMockSession(t, mux, "activity", "clear", "at_user-C01ABC-1.000001")
	if err != nil {
		t.Fatal(err)
	}
	rows, _ := rowsAndMeta(t, out)
	if len(rows) != 1 || rows[0]["status"] != "cleared" {
		t.Errorf("rows = %v, want one cleared row after the retry", rows)
	}
}

func TestActivityClear_SessionTokenRequired(t *testing.T) {
	m := &activityMock{}
	_, err := runWithMock(t, m.mux(), "activity", "clear", "dm-D01ABC")
	var oErr *output.Error
	if !errors.As(err, &oErr) || oErr.Err != "session_token_required" {
		t.Fatalf("err = %v, want session_token_required", err)
	}
}

func TestActivityList_TypeAcceptsCommas(t *testing.T) {
	m := &activityMock{live: mentionFixture(1)}
	if _, err := runWithMockSession(t, m.mux(), "activity", "list", "--type", "dm,at_user", "--type", "dm"); err != nil {
		t.Fatal(err)
	}
	if got := m.feedLog()[0].Get("types"); got != "dm,at_user" {
		t.Errorf("types = %q, want dm,at_user", got)
	}
}

// A field of an unexpected type costs that field, not the page.
func TestActivityList_OddTopLevelFieldDoesNotFailThePage(t *testing.T) {
	odd := mentionItem("at_user-C01ABC-1.000001", "1.000001", true)
	odd["is_bot"] = "yes"
	odd["is_unread"] = "x"
	m := &activityMock{live: []map[string]any{odd, mentionItem("at_user-C01ABC-1.000002", "1.000002", true)}}
	out, err := runWithMockSession(t, m.mux(), "activity", "list", "--include-read")
	if err != nil {
		t.Fatal(err)
	}
	rows, _ := savedRows(t, out)
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2:\n%s", len(rows), out)
	}
	if rows[0]["key"] != "at_user-C01ABC-1.000001" || rows[0]["channel_id"] != "C01ABC" {
		t.Errorf("row = %v, want the key and the item fields kept", rows[0])
	}
	if _, has := rows[0]["is_bot"]; has {
		t.Errorf("row = %v, want no is_bot for a non-boolean", rows[0])
	}
	if rows[1]["key"] != "at_user-C01ABC-1.000002" || rows[1]["is_unread"] != true || rows[1]["user_id"] != "U01XYZ" {
		t.Errorf("row = %v, want the well-formed entry intact", rows[1])
	}
}

func TestActivityList_NumericFeedTS(t *testing.T) {
	it := mentionItem("at_user-C01ABC-1.000001", "", true)
	it["feed_ts"] = 1709251200
	m := &activityMock{live: []map[string]any{it}}
	out, err := runWithMockSession(t, m.mux(), "activity", "list")
	if err != nil {
		t.Fatal(err)
	}
	rows, _ := savedRows(t, out)
	if len(rows) != 1 || rows[0]["ts"] != "1709251200" {
		t.Errorf("rows = %v, want ts 1709251200", rows)
	}
}

// rateLimitFirst answers the first request to path with a 429 and passes
// everything else to next.
func rateLimitFirst(path string, next http.Handler) http.Handler {
	var mu sync.Mutex
	limited := false
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == path {
			mu.Lock()
			first := !limited
			limited = true
			mu.Unlock()
			if first {
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func TestActivity_FeedRateLimitIsRetried(t *testing.T) {
	for _, args := range [][]string{
		{"activity", "list"},
		{"activity", "clear", "at_user-C01ABC-1709251200.000000"},
		{"activity", "unclear", "at_user-C01ABC-1709251200.000000"},
	} {
		t.Run(args[1], func(t *testing.T) {
			// The key is in both sets, so each command finds it on its first
			// walk: clear among the live items, unclear among the cleared.
			m := &activityMock{live: mentionFixture(1), cleared: mentionFixture(1)}
			out, err := runWithMockSession(t, rateLimitFirst("/api/activity.feed", m.mux()), args...)
			if err != nil {
				t.Fatal(err)
			}
			rows, _ := savedRows(t, out)
			if len(rows) != 1 {
				t.Errorf("rows = %v, want one row after the retry", rows)
			}
			if n := len(m.feedLog()); n != 1 {
				t.Errorf("feed requests that reached the mock = %d, want 1", n)
			}
		})
	}
}

// A malformed feed body keeps its parse_error code through the abort.
func TestActivityClear_FeedParseErrorKeepsItsCode(t *testing.T) {
	mux := http.NewServeMux()
	var archives atomic.Int32
	mux.HandleFunc("/api/activity.feed", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true,"items":"not a list"}`))
	})
	mux.HandleFunc("/api/activity.archive", func(w http.ResponseWriter, _ *http.Request) {
		archives.Add(1)
		writeJSON(w, map[string]any{"ok": true})
	})
	out, err := runWithMockSession(t, mux, "activity", "clear", "dm-D01ABC")
	assertFatalAbort(t, err, out, "parse_error", output.ExitGeneral, 0)
	if n := archives.Load(); n != 0 {
		t.Errorf("archive calls = %d, want 0", n)
	}
}

// The cap is tracked per type: a capped walk for one type must not turn a
// proven miss of another type into "incomplete".
func TestActivityClear_CapIsPerType(t *testing.T) {
	live := mentionFixture(1001)
	live = append(live, activityItem("dm-D01ABC", "dm", "1.000002", true, nil))
	m := &activityMock{live: live}
	out, err := runWithMockSession(t, m.mux(), "activity", "clear", "at_user-C01ABC-9.000009", "dm-D02DEF")
	assertExitError(t, err)
	rows, _ := rowsAndMeta(t, out)
	if len(rows) != 2 {
		t.Fatalf("rows = %v, want 2", rows)
	}
	if rows[0]["error"] != "activity_lookup_incomplete" {
		t.Errorf("at_user row = %v, want activity_lookup_incomplete", rows[0])
	}
	if rows[1]["error"] != "activity_not_found" {
		t.Errorf("dm row = %v, want activity_not_found", rows[1])
	}
}

func TestActivityClear_CappedLiveWalkStillFindsAClearedKey(t *testing.T) {
	m := &activityMock{
		live:    mentionFixture(1001),
		cleared: []map[string]any{mentionItem("at_user-C01ABC-9.000009", "9.000009", false)},
	}
	out, err := runWithMockSession(t, m.mux(), "activity", "clear", "at_user-C01ABC-9.000009")
	if err != nil {
		t.Fatal(err)
	}
	rows, _ := rowsAndMeta(t, out)
	want := []map[string]any{{"key": "at_user-C01ABC-9.000009", "status": "already_cleared"}}
	if !reflect.DeepEqual(rows, want) {
		t.Errorf("rows = %v, want %v", rows, want)
	}
	if n := len(m.archiveLog()); n != 0 {
		t.Errorf("archive calls = %d, want 0", n)
	}
}

// Keys of one type, one live and one cleared: the second walk looks only for
// what the first missed, and each key gets its own outcome. The live key also
// sits in the cleared set, so a cleared walk that searched for every key would
// overwrite it to already_cleared and skip its write.
func TestActivityClear_OneTypeLiveAndCleared(t *testing.T) {
	m := &activityMock{
		live: []map[string]any{mentionItem("at_user-C01ABC-1.000001", "1.000001", false)},
		cleared: []map[string]any{
			mentionItem("at_user-C01ABC-1.000001", "1.000009", false),
			mentionItem("at_user-C01ABC-1.000002", "1.000002", false),
		},
	}
	out, err := runWithMockSession(t, m.mux(), "activity", "clear",
		"at_user-C01ABC-1.000002", "at_user-C01ABC-1.000001", "at_user-C01ABC-1.000003")
	assertExitError(t, err)
	rows, _ := rowsAndMeta(t, out)
	if len(rows) != 3 {
		t.Fatalf("rows = %v, want 3", rows)
	}
	if rows[0]["status"] != "already_cleared" || rows[1]["status"] != "cleared" || rows[2]["error"] != "activity_not_found" {
		t.Errorf("rows = %v, want already_cleared, cleared, activity_not_found", rows)
	}
	archives := m.archiveLog()
	if len(archives) != 1 {
		t.Fatalf("archive calls = %d, want 1", len(archives))
	}
	assertArchive(t, archives[0], "at_user", "at_user-C01ABC-1.000001", "1.000001")
	if n := len(m.feedLog()); n != 2 {
		t.Errorf("feed calls = %d, want 2 (one live walk, one cleared walk)", n)
	}
}

// The first write failing leaves no rows at all: the trailer alone says the
// run was cut short, and it carries no error_count.
func TestActivityClear_FirstArchiveFailureAbortsWithNoRows(t *testing.T) {
	m := &activityMock{live: []map[string]any{
		mentionItem("at_user-C01ABC-1.000001", "1.000001", false),
		mentionItem("at_user-C01ABC-1.000002", "1.000002", false),
	}}
	m.archiveErr = func(int, url.Values) string { return "invalid_arguments" }

	out, err := runWithMockSession(t, m.mux(), "activity", "clear",
		"at_user-C01ABC-1.000001", "at_user-C01ABC-1.000002")
	meta := assertFatalAbort(t, err, out, "invalid_arguments", output.ExitGeneral, 0)
	if _, has := meta["error_count"]; has {
		t.Errorf("trailer = %v, want no error_count", meta)
	}
	if n := len(m.archiveLog()); n != 1 {
		t.Errorf("archive calls = %d, want 1 (nothing after the failure)", n)
	}
}

// --- activity unclear ---

// assertNoActivityWrites fails when the command sent any archive or unarchive call.
func assertNoActivityWrites(t *testing.T, m *activityMock) {
	t.Helper()
	if calls := m.archiveLog(); len(calls) != 0 {
		t.Errorf("activity.archive calls = %v, want none", calls)
	}
	if calls := m.unarchiveLog(); len(calls) != 0 {
		t.Errorf("activity.unarchive calls = %v, want none", calls)
	}
}

func TestActivityUnclear_FoundCleared(t *testing.T) {
	m := &activityMock{cleared: []map[string]any{
		mentionItem("at_user-C01ABC-1.000001", "1.000009", false),
	}}
	out, err := runWithMockSession(t, m.mux(), "activity", "unclear", "at_user-C01ABC-1.000001")
	if err != nil {
		t.Fatal(err)
	}
	rows, meta := rowsAndMeta(t, out)
	want := []map[string]any{{"key": "at_user-C01ABC-1.000001", "status": "uncleared"}}
	if !reflect.DeepEqual(rows, want) {
		t.Errorf("rows = %v, want %v", rows, want)
	}
	if meta["has_more"] != false || meta["error_count"] != nil {
		t.Errorf("trailer = %v, want a clean one", meta)
	}

	unarchives := m.unarchiveLog()
	if len(unarchives) != 1 {
		t.Fatalf("activity.unarchive calls = %d, want 1", len(unarchives))
	}
	// ts is the item's feed_ts, not the timestamp inside the key.
	assertArchive(t, unarchives[0], "at_user", "at_user-C01ABC-1.000001", "1.000009")
	if calls := m.archiveLog(); len(calls) != 0 {
		t.Errorf("activity.archive calls = %v, want none from unclear", calls)
	}

	// The cleared set is the expected place, so it is read first and the live
	// feed is never asked.
	feeds := m.feedLog()
	if len(feeds) != 1 {
		t.Fatalf("activity.feed calls = %d, want 1", len(feeds))
	}
	wantFeed := url.Values{
		"mode":              {"chrono_v1"},
		"is_activity_inbox": {"true"},
		"limit":             {"50"},
		"types":             {"at_user"},
		"archive_only":      {"true"},
	}
	if !reflect.DeepEqual(feeds[0], wantFeed) {
		t.Errorf("lookup request = %v\nwant             %v", feeds[0], wantFeed)
	}
}

func TestActivityUnclear_FoundLiveMakesNoWrite(t *testing.T) {
	m := &activityMock{live: []map[string]any{
		mentionItem("at_user-C01ABC-1.000001", "1.000001", true),
	}}
	out, err := runWithMockSession(t, m.mux(), "activity", "unclear", "at_user-C01ABC-1.000001")
	if err != nil {
		t.Fatal(err)
	}
	rows, _ := rowsAndMeta(t, out)
	want := []map[string]any{{"key": "at_user-C01ABC-1.000001", "status": "not_cleared"}}
	if !reflect.DeepEqual(rows, want) {
		t.Errorf("rows = %v, want %v", rows, want)
	}
	assertNoActivityWrites(t, m)
	feeds := m.feedLog()
	if len(feeds) != 2 || feeds[0].Get("archive_only") != "true" || feeds[1].Get("archive_only") != "" {
		t.Errorf("lookups = %v, want the cleared feed then the live feed", feeds)
	}
	// The live lookup must see read and unread items alike.
	if len(feeds) == 2 && feeds[1].Get("unread_only") != "" {
		t.Errorf("live lookup sent unread_only: %v", feeds[1])
	}
}

// Slack answers ok to an unarchive of a key that names nothing, so a key the
// lookup did not find must never reach activity.unarchive.
func TestActivityUnclear_NotFoundMakesNoWrite(t *testing.T) {
	m := &activityMock{cleared: mentionFixture(3), live: mentionFixture(3)}
	out, err := runWithMockSession(t, m.mux(), "activity", "unclear", "at_user-C01ABC-9.000009")
	assertExitError(t, err)

	rows, meta := rowsAndMeta(t, out)
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1:\n%s", len(rows), out)
	}
	if rows[0]["key"] != "at_user-C01ABC-9.000009" || rows[0]["error"] != "activity_not_found" {
		t.Errorf("row = %v, want an activity_not_found row for the key", rows[0])
	}
	if _, has := rows[0]["status"]; has {
		t.Errorf("row = %v, an error row must carry no status", rows[0])
	}
	if hint, _ := rows[0]["hint"].(string); !strings.Contains(hint, "--cleared") {
		t.Errorf("hint = %q, want it to point at 'activity list --cleared'", hint)
	}
	if meta["error_count"] != float64(1) || meta["has_more"] != false {
		t.Errorf("trailer = %v, want error_count 1", meta)
	}
	assertNoActivityWrites(t, m)
}

func TestActivityUnclear_MalformedKeyMakesNoRequest(t *testing.T) {
	m := &activityMock{cleared: mentionFixture(1)}
	out, err := runWithMockSession(t, m.mux(), "activity", "unclear", "at_user-C01ABC-1709251200.000000", "nonsense")
	assertInvalidInput(t, err, "nonsense")
	if out != "" {
		t.Errorf("stdout = %q, want empty", out)
	}
	if n := len(m.feedLog()); n != 0 {
		t.Errorf("feed requests = %d, want 0", n)
	}
	assertNoActivityWrites(t, m)
}

func TestActivityUnclear_CappedWalkIsIncompleteNotNotFound(t *testing.T) {
	t.Run("cleared walk capped", func(t *testing.T) {
		m := &activityMock{cleared: mentionFixture(1001)}
		out, err := runWithMockSession(t, m.mux(), "activity", "unclear", "at_user-C01ABC-9.000009")
		assertExitError(t, err)
		rows, meta := rowsAndMeta(t, out)
		if len(rows) != 1 || rows[0]["error"] != "activity_lookup_incomplete" {
			t.Fatalf("rows = %v, want one activity_lookup_incomplete row", rows)
		}
		if hint, _ := rows[0]["hint"].(string); !strings.Contains(hint, "slack activity list --cleared --type at_user") {
			t.Errorf("hint = %q, want it to point at the cleared listing for the type", hint)
		}
		if meta["error_count"] != float64(1) {
			t.Errorf("trailer = %v, want error_count 1", meta)
		}
		assertNoActivityWrites(t, m)
	})

	t.Run("live walk capped", func(t *testing.T) {
		m := &activityMock{live: mentionFixture(1001)}
		out, err := runWithMockSession(t, m.mux(), "activity", "unclear", "at_user-C01ABC-9.000009")
		assertExitError(t, err)
		rows, _ := rowsAndMeta(t, out)
		if len(rows) != 1 || rows[0]["error"] != "activity_lookup_incomplete" {
			t.Fatalf("rows = %v, want one activity_lookup_incomplete row", rows)
		}
		assertNoActivityWrites(t, m)
	})

	t.Run("capped cleared walk still finds a live key", func(t *testing.T) {
		m := &activityMock{
			cleared: mentionFixture(1001),
			live:    []map[string]any{mentionItem("at_user-C01ABC-9.000009", "9.000009", false)},
		}
		out, err := runWithMockSession(t, m.mux(), "activity", "unclear", "at_user-C01ABC-9.000009")
		if err != nil {
			t.Fatal(err)
		}
		rows, _ := rowsAndMeta(t, out)
		if len(rows) != 1 || rows[0]["status"] != "not_cleared" {
			t.Fatalf("rows = %v, want one not_cleared row", rows)
		}
		assertNoActivityWrites(t, m)
	})
}

func TestActivityUnclear_MixedKeysPrintInInputOrder(t *testing.T) {
	m := &activityMock{
		cleared: []map[string]any{
			mentionItem("at_user-C01ABC-1.000001", "1.000001", false),
			activityItem("dm-D01ABC", "dm", "1.000002", false, nil),
		},
		live: []map[string]any{
			activityItem("dm-D02DEF", "dm", "1.000003", true, nil),
		},
	}
	out, err := runWithMockSession(t, m.mux(), "activity", "unclear",
		"dm-D01ABC", "at_user-C01ABC-9.000009", "dm-D02DEF", "at_user-C01ABC-1.000001")
	assertExitError(t, err)

	rows, meta := rowsAndMeta(t, out)
	want := []map[string]any{
		{"key": "dm-D01ABC", "status": "uncleared"},
		{"key": "at_user-C01ABC-9.000009", "error": "activity_not_found"},
		{"key": "dm-D02DEF", "status": "not_cleared"},
		{"key": "at_user-C01ABC-1.000001", "status": "uncleared"},
	}
	if len(rows) != len(want) {
		t.Fatalf("rows = %v, want %d rows", rows, len(want))
	}
	for i, w := range want {
		for k, v := range w {
			if rows[i][k] != v {
				t.Errorf("row %d = %v, want %s=%v", i, rows[i], k, v)
			}
		}
	}
	if meta["error_count"] != float64(1) {
		t.Errorf("trailer = %v, want error_count 1", meta)
	}
	unarchives := m.unarchiveLog()
	if len(unarchives) != 2 {
		t.Fatalf("unarchive calls = %d, want 2", len(unarchives))
	}
	assertArchive(t, unarchives[0], "dm", "dm-D01ABC", "1.000002")
	assertArchive(t, unarchives[1], "at_user", "at_user-C01ABC-1.000001", "1.000001")
	if calls := m.archiveLog(); len(calls) != 0 {
		t.Errorf("activity.archive calls = %v, want none", calls)
	}
}

// A key present in both sets is found where unclear looks first, among the
// cleared items, and the live walk must not overwrite it to not_cleared.
func TestActivityUnclear_ClearedWinsOverLive(t *testing.T) {
	m := &activityMock{
		cleared: []map[string]any{mentionItem("at_user-C01ABC-1.000001", "1.000001", false)},
		live: []map[string]any{
			mentionItem("at_user-C01ABC-1.000001", "1.000009", false),
			mentionItem("at_user-C01ABC-1.000002", "1.000002", false),
		},
	}
	out, err := runWithMockSession(t, m.mux(), "activity", "unclear",
		"at_user-C01ABC-1.000002", "at_user-C01ABC-1.000001")
	if err != nil {
		t.Fatal(err)
	}
	rows, _ := rowsAndMeta(t, out)
	if len(rows) != 2 || rows[0]["status"] != "not_cleared" || rows[1]["status"] != "uncleared" {
		t.Fatalf("rows = %v, want not_cleared then uncleared", rows)
	}
	unarchives := m.unarchiveLog()
	if len(unarchives) != 1 {
		t.Fatalf("unarchive calls = %d, want 1", len(unarchives))
	}
	assertArchive(t, unarchives[0], "at_user", "at_user-C01ABC-1.000001", "1.000001")
}

func TestActivityUnclear_FailedLookupMakesNoWrite(t *testing.T) {
	m := &activityMock{cleared: []map[string]any{
		mentionItem("at_user-C01ABC-1.000001", "1.000001", false),
		activityItem("dm-D01ABC", "dm", "1.000002", false, nil),
	}}
	m.feedErr = func(_ int, form url.Values) string {
		if form.Get("types") == "dm" {
			return "fatal_error"
		}
		return ""
	}
	out, err := runWithMockSession(t, m.mux(), "activity", "unclear", "at_user-C01ABC-1.000001", "dm-D01ABC")
	meta := assertFatalAbort(t, err, out, "fatal_error", output.ExitGeneral, 0)
	if _, has := meta["error_count"]; has {
		t.Errorf("trailer = %v, want no error_count", meta)
	}
	assertNoActivityWrites(t, m)
}

func TestActivityUnclear_FirstWriteFailureAbortsWithNoRows(t *testing.T) {
	m := &activityMock{cleared: []map[string]any{
		mentionItem("at_user-C01ABC-1.000001", "1.000001", false),
		mentionItem("at_user-C01ABC-1.000002", "1.000002", false),
	}}
	m.unarchiveErr = func(int, url.Values) string { return "invalid_arguments" }

	out, err := runWithMockSession(t, m.mux(), "activity", "unclear",
		"at_user-C01ABC-1.000001", "at_user-C01ABC-1.000002")
	meta := assertFatalAbort(t, err, out, "invalid_arguments", output.ExitGeneral, 0)
	if _, has := meta["error_count"]; has {
		t.Errorf("trailer = %v, want no error_count", meta)
	}
	if n := len(m.unarchiveLog()); n != 1 {
		t.Errorf("unarchive calls = %d, want 1 (nothing after the failure)", n)
	}
}

func TestActivityUnclear_LaterWriteFailureKeepsRowsAndErrorCount(t *testing.T) {
	m := &activityMock{cleared: []map[string]any{
		mentionItem("at_user-C01ABC-1.000001", "1.000001", false),
		mentionItem("at_user-C01ABC-1.000002", "1.000002", false),
	}}
	m.unarchiveErr = func(n int, _ url.Values) string {
		if n == 2 {
			return "invalid_arguments"
		}
		return ""
	}
	out, err := runWithMockSession(t, m.mux(), "activity", "unclear",
		"at_user-C01ABC-9.000009", "at_user-C01ABC-1.000001", "at_user-C01ABC-1.000002")
	meta := assertFatalAbort(t, err, out, "invalid_arguments", output.ExitGeneral, 2)
	if meta["error_count"] != float64(1) {
		t.Errorf("trailer = %v, want error_count 1 for the not-found row", meta)
	}
	rows, _ := rowsAndMeta(t, out)
	if rows[0]["error"] != "activity_not_found" || rows[1]["status"] != "uncleared" {
		t.Errorf("rows = %v, want the not-found row then the first uncleared row", rows)
	}
}

func TestActivityUnclear_DuplicateKeyMakesOneWrite(t *testing.T) {
	m := &activityMock{cleared: []map[string]any{
		mentionItem("at_user-C01ABC-1.000001", "1.000001", false),
	}}
	out, err := runWithMockSession(t, m.mux(), "activity", "unclear",
		"at_user-C01ABC-1.000001", "at_user-C01ABC-1.000001")
	if err != nil {
		t.Fatal(err)
	}
	rows, _ := rowsAndMeta(t, out)
	want := []map[string]any{
		{"key": "at_user-C01ABC-1.000001", "status": "uncleared"},
		{"key": "at_user-C01ABC-1.000001", "status": "uncleared"},
	}
	if !reflect.DeepEqual(rows, want) {
		t.Errorf("rows = %v, want %v", rows, want)
	}
	if n := len(m.unarchiveLog()); n != 1 {
		t.Errorf("unarchive calls = %d, want 1", n)
	}
	if n := len(m.feedLog()); n != 1 {
		t.Errorf("feed calls = %d, want 1", n)
	}
}

func TestActivityUnclear_WriteRateLimitIsRetried(t *testing.T) {
	m := &activityMock{cleared: []map[string]any{
		mentionItem("at_user-C01ABC-1.000001", "1.000001", false),
	}}
	out, err := runWithMockSession(t, rateLimitFirst("/api/activity.unarchive", m.mux()), "activity", "unclear", "at_user-C01ABC-1.000001")
	if err != nil {
		t.Fatal(err)
	}
	rows, _ := rowsAndMeta(t, out)
	if len(rows) != 1 || rows[0]["status"] != "uncleared" {
		t.Errorf("rows = %v, want one uncleared row after the retry", rows)
	}
}

func TestActivityUnclear_SessionTokenRequired(t *testing.T) {
	m := &activityMock{}
	_, err := runWithMock(t, m.mux(), "activity", "unclear", "dm-D01ABC")
	var oErr *output.Error
	if !errors.As(err, &oErr) || oErr.Err != "session_token_required" {
		t.Fatalf("err = %v, want session_token_required", err)
	}
}

// clear then unclear returns the item to the live feed.
func TestActivity_ClearThenUnclearRoundTrip(t *testing.T) {
	m := &activityMock{live: []map[string]any{mentionItem("at_user-C01ABC-1.000001", "1.000001", false)}}
	srv := m.mux()
	if _, err := runWithMockSession(t, srv, "activity", "clear", "at_user-C01ABC-1.000001"); err != nil {
		t.Fatal(err)
	}
	out, err := runWithMockSession(t, srv, "activity", "unclear", "at_user-C01ABC-1.000001")
	if err != nil {
		t.Fatal(err)
	}
	rows, _ := rowsAndMeta(t, out)
	if len(rows) != 1 || rows[0]["status"] != "uncleared" {
		t.Fatalf("rows = %v, want one uncleared row", rows)
	}
	out, err = runWithMockSession(t, srv, "activity", "list", "--include-read")
	if err != nil {
		t.Fatal(err)
	}
	listed, _ := savedRows(t, out)
	if len(listed) != 1 || listed[0]["is_cleared"] != false {
		t.Errorf("list = %v, want the item back and not cleared", listed)
	}
}
