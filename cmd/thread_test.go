package cmd_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestThreadList_MockAPI(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/conversations.replies", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":       true,
			"has_more": false,
			"messages": []map[string]any{
				{"type": "message", "user": "U01", "text": "parent", "ts": "1709251200.000100", "thread_ts": "1709251200.000100", "reply_count": 2},
				{"type": "message", "user": "U02", "text": "reply 1", "ts": "1709251300.000150", "thread_ts": "1709251200.000100"},
				{"type": "message", "user": "U01", "text": "reply 2", "ts": "1709251400.000180", "thread_ts": "1709251200.000100"},
			},
			"response_metadata": map[string]string{"next_cursor": ""},
		})
	})

	out, err := runWithMock(t, mux, "thread", "list", "C01ABC", "1709251200.000100")
	if err != nil {
		t.Fatal(err)
	}

	lines := nonEmptyLines(out)
	// 3 messages (parent + 2 replies) + _meta
	if len(lines) != 4 {
		t.Fatalf("expected 4 lines, got %d:\n%s", len(lines), out)
	}

	parent := parseJSON(t, lines[0])
	if parent["text"] != "parent" {
		t.Errorf("expected first message to be parent, got %q", parent["text"])
	}

	// Verify timestamp enrichment on thread_ts.
	if _, ok := parent["thread_ts_iso"]; !ok {
		t.Error("expected thread_ts_iso field")
	}

	// Each reply should carry channel_id so agents can construct follow-ups.
	if parent["channel_id"] != "C01ABC" {
		t.Errorf("expected channel_id='C01ABC', got %q", parent["channel_id"])
	}
}

func TestThreadList_EmptyThread(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/conversations.replies", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":                true,
			"has_more":          false,
			"messages":          []map[string]any{},
			"response_metadata": map[string]string{"next_cursor": ""},
		})
	})

	_, err := runWithMock(t, mux, "thread", "list", "C01ABC", "9999999999.999999")
	if err == nil {
		t.Fatal("expected error for empty thread")
	}
}

func TestThreadList_NoReplies(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/conversations.replies", func(w http.ResponseWriter, r *http.Request) {
		// Slack API returns just the parent when there are no replies.
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":       true,
			"has_more": false,
			"messages": []map[string]any{
				{"type": "message", "user": "U01", "text": "parent only", "ts": "1709251200.000100", "reply_count": 0},
			},
			"response_metadata": map[string]string{"next_cursor": ""},
		})
	})

	_, err := runWithMock(t, mux, "thread", "list", "C01ABC", "1709251200.000100")
	if err == nil {
		t.Fatal("expected thread_not_found error when message has no replies")
	}
	if err.Error() != "thread_not_found" {
		t.Errorf("expected error 'thread_not_found', got %q", err.Error())
	}
}

func TestThreadList_ReadAlias(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/conversations.replies", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":       true,
			"has_more": false,
			"messages": []map[string]any{
				{"type": "message", "text": "parent", "ts": "1709251200.000100", "thread_ts": "1709251200.000100", "reply_count": 1},
				{"type": "message", "text": "reply", "ts": "1709251300.000150", "thread_ts": "1709251200.000100"},
			},
			"response_metadata": map[string]string{"next_cursor": ""},
		})
	})

	out, err := runWithMock(t, mux, "thread", "read", "C01ABC", "1709251200.000100")
	if err != nil {
		t.Fatal(err)
	}

	lines := nonEmptyLines(out)
	if len(lines) != 3 {
		t.Fatalf("expected 3 lines (parent + reply + meta), got %d:\n%s", len(lines), out)
	}
}

func TestThreadList_BoundPagination(t *testing.T) {
	for _, tc := range []struct {
		replies int
		limit   int
		startUS int64
	}{
		{10, 1, 9999999999000100},
		{10, 2, 999999999999999},
		{10, 3, 9999999999000100},
		{10, 5, 9999999999000100},
		{401, 200, 9999999999000100},
	} {
		t.Run(fmt.Sprintf("%d replies, limit %d", tc.replies, tc.limit), func(t *testing.T) {
			// Adjacent microseconds at the large timestamp catch rounding.
			// The shorter timestamp crosses a seconds digit boundary.
			timestamps := make([]string, tc.replies+1)
			for i := range timestamps {
				us := tc.startUS + int64(i)
				timestamps[i] = fmt.Sprintf("%d.%06d", us/1_000_000, us%1_000_000)
			}
			parent := timestamps[0]
			var bounds []string
			mux := http.NewServeMux()
			mux.HandleFunc("/api/conversations.replies", func(w http.ResponseWriter, r *http.Request) {
				oldest := r.FormValue("oldest")
				bounds = append(bounds, oldest)
				if r.FormValue("ts") != parent || r.FormValue("limit") != strconv.Itoa(tc.limit) ||
					r.FormValue("latest") != "" || (r.FormValue("inclusive") != "" && r.FormValue("inclusive") != "0") {
					t.Errorf("unexpected request: %v", r.Form)
				}

				var start int
				end := len(timestamps)
				if oldest == "" {
					// Slack starts from the newest end with no bounds.
					start = max(1, end-tc.limit)
				} else {
					i := slices.Index(timestamps, oldest)
					if i < 0 || r.FormValue("cursor") != "" {
						t.Errorf("expected an exclusive oldest bound with no Slack cursor: %v", r.Form)
						http.Error(w, "unexpected page request", http.StatusBadRequest)
						return
					}
					start = i + 1
				}
				end = min(start+tc.limit, end)
				msgs := []map[string]any{{"type": "message", "ts": parent, "reply_count": tc.replies}}
				for i := start; i < end; i++ {
					msg := map[string]any{"type": "message", "ts": timestamps[i], "thread_ts": parent}
					if i == tc.limit+1 {
						msg["subtype"] = "thread_broadcast"
					}
					msgs = append(msgs, msg)
				}
				hasMore := end < len(timestamps)
				next := ""
				if hasMore {
					next = "slack-opaque-cursor"
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"ok": true, "messages": msgs, "has_more": hasMore,
					"response_metadata": map[string]string{"next_cursor": next},
				})
			})

			args := []string{"--fields", "ts,subtype", "thread", "list", "C01ABC", parent, "--limit", strconv.Itoa(tc.limit)}
			run := func(want []string, flags ...string) map[string]any {
				t.Helper()
				out, err := runWithMock(t, mux, append(slices.Clone(args), flags...)...)
				if err != nil {
					t.Fatal(err)
				}
				if got := emittedTimestamps(t, out); !slices.Equal(got, want) {
					t.Fatalf("first emitted timestamps = %v, want %v (counts %d, %d)", got[:min(len(got), 5)], want[:min(len(want), 5)], len(got), len(want))
				}
				if slices.Contains(want, timestamps[tc.limit+1]) && !strings.Contains(out, `"subtype":"thread_broadcast"`) {
					t.Error("broadcast reply lost its subtype")
				}
				return metaTrailer(t, out)
			}
			// Walk with explicit resumes, including the last page.
			for start := 0; ; {
				end := min(start+tc.limit+1, len(timestamps))
				flags := []string(nil)
				want := timestamps[:end]
				if start > 0 {
					flags = []string{"--cursor", timestamps[start]}
					want = timestamps[start+1 : end]
				}
				meta := run(want, flags...)
				more := end < len(timestamps)
				if meta["has_more"] != more {
					t.Fatalf("unexpected trailer: %v", meta)
				}
				if !more {
					if _, ok := meta["next_cursor"]; ok {
						t.Fatalf("terminal page returned a cursor: %v", meta)
					}
					break
				}
				if meta["next_cursor"] != timestamps[end-1] {
					t.Fatalf("unexpected resume cursor: %v", meta)
				}
				start = end - 1
			}

			wantBounds := slices.Clone(bounds)
			bounds = nil
			meta := run(timestamps, "--all")
			if meta["has_more"] != false || !slices.Equal(bounds, wantBounds) || bounds[0] != parent {
				t.Fatalf("--all requested %v, want %v from the parent; trailer %v", bounds, wantBounds, meta)
			}
		})
	}
}

func TestThreadList_Continuation(t *testing.T) {
	const parent = "1709251200.000100"
	const boundary = "1709251200.000101"
	const reply = "1709251200.000102"
	for _, tc := range []struct {
		name    string
		replies []string
		parent  bool
		first   bool
		more    bool
		cursor  string
		failure string
	}{
		{name: "repeat parent", parent: true, replies: []string{reply}},
		{name: "no parent", replies: []string{reply}},
		{name: "empty final page"},
		{name: "parent-only final page", parent: true},
		{name: "no progress", parent: true, more: true, failure: "pagination_error"},
		{name: "cursor without progress", cursor: "upstream", failure: "pagination_error"},
		{name: "first page missing parent", first: true, replies: []string{reply}, failure: "pagination_error"},
		{name: "repeated boundary", parent: true, replies: []string{boundary, reply}, failure: "pagination_error"},
		{name: "backward reply", parent: true, replies: []string{reply, "1709251199.999999"}, failure: "pagination_error"},
		{name: "malformed reply", replies: []string{"1709251200.invalid"}, failure: "pagination_error"},
		{name: "cursor alone indicates more", replies: []string{reply}, cursor: "upstream"},
		{name: "has_more alone indicates more", replies: []string{reply}, more: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mux := http.NewServeMux()
			args := []string{"--fields", "ts", "thread", "list", "C01ABC", parent}
			oldest := parent
			if !tc.first {
				oldest = boundary
				args = append(args, "--cursor", boundary)
			}
			mux.HandleFunc("/api/conversations.replies", func(w http.ResponseWriter, r *http.Request) {
				if r.FormValue("oldest") != oldest || r.FormValue("cursor") != "" {
					t.Errorf("expected oldest=%s and no Slack cursor", oldest)
				}
				var msgs []map[string]any
				if tc.parent {
					msgs = append(msgs, map[string]any{"ts": parent})
				}
				for _, ts := range tc.replies {
					msgs = append(msgs, map[string]any{"ts": ts})
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"ok": true, "messages": msgs, "has_more": tc.more,
					"response_metadata": map[string]string{"next_cursor": tc.cursor},
				})
			})
			out, err := runWithMock(t, mux, args...)
			if tc.failure != "" {
				if err == nil || err.Error() != tc.failure {
					t.Fatalf("error = %v, want %s", err, tc.failure)
				}
				meta := assertFatalPage(t, out, tc.failure, 0)
				if meta["has_more"] != false || meta["next_cursor"] != nil {
					t.Fatalf("expected a terminal trailer, got %v", meta)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := emittedTimestamps(t, out); !slices.Equal(got, tc.replies) {
				t.Errorf("timestamps = %v, want %v", got, tc.replies)
			}
			meta := metaTrailer(t, out)
			more := tc.more || tc.cursor != ""
			if meta["has_more"] != more || (more && meta["next_cursor"] != reply) || (!more && meta["next_cursor"] != nil) {
				t.Errorf("unexpected continuation trailer: %v", meta)
			}
		})
	}
}

func TestThreadList_RejectsInvalidParentTimestamp(t *testing.T) {
	for _, parent := range []string{"1709251200.0001000", "1709251200.0001"} {
		t.Run(parent, func(t *testing.T) {
			for _, flags := range [][]string{nil, {"--cursor", "1709251200.000101"}} {
				args := append([]string{"thread", "list", "C01ABC", parent}, flags...)
				out, err := runWithMock(t, emptyMux(), args...)
				if err == nil || err.Error() != "invalid_input" || out != "" {
					t.Fatalf("got stdout %q and error %v, want invalid_input with empty stdout", out, err)
				}
			}
		})
	}
}

func TestThreadList_RejectsInvalidCursor(t *testing.T) {
	const parent = "1709251200.000100"
	for _, cursor := range []string{"bmV4dF90czox", "1709251200.bad", "1709251200.0001010", "01709251200.000101", "1709251200.000100", "1709251200.000099"} {
		t.Run(cursor, func(t *testing.T) {
			out, err := runWithMock(t, emptyMux(), "thread", "list", "C01ABC", parent, "--cursor", cursor)
			if err == nil || err.Error() != "invalid_cursor" {
				t.Fatalf("error = %v, want invalid_cursor", err)
			}
			meta := assertFatalPage(t, out, "invalid_cursor", 0)
			if meta["has_more"] != false || meta["next_cursor"] != nil {
				t.Fatalf("expected a terminal trailer, got %v", meta)
			}
		})
	}
}

func TestThreadList_FailedPageRetainsTimestamp(t *testing.T) {
	const parent = "1709251200.000100"
	const boundary = "1709251200.000101"
	mux := http.NewServeMux()
	mux.HandleFunc("/api/conversations.replies", func(w http.ResponseWriter, r *http.Request) {
		switch r.FormValue("oldest") {
		case parent:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true, "has_more": true,
				"messages": []map[string]any{{"ts": parent, "reply_count": 2}, {"ts": boundary}},
			})
		case boundary:
			http.Error(w, "upstream failure", http.StatusInternalServerError)
		default:
			t.Errorf("unexpected bound %q", r.FormValue("oldest"))
			http.Error(w, "unexpected bound", http.StatusBadRequest)
		}
	})
	out, err := runWithMock(t, mux, "--fields", "ts", "thread", "list", "C01ABC", parent, "--all", "--limit", "1")
	if err == nil || err.Error() != "http_error" {
		t.Fatalf("error = %v, want http_error", err)
	}
	meta := assertFatalPage(t, out, "http_error", 2)
	if meta["has_more"] != true || meta["next_cursor"] != boundary {
		t.Errorf("expected failed page's timestamp in trailer, got %v", meta)
	}
}
