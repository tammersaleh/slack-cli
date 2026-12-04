package cmd

import (
	"regexp"

	"github.com/slack-go/slack"
	"github.com/tammersaleh/slack-cli/internal/output"
)

type ThreadCmd struct {
	List ThreadListCmd `cmd:"" aliases:"read" help:"List thread replies."`
}

type ThreadListCmd struct {
	Args   []string `arg:"" optional:"" name:"args" help:"Channel + parent timestamp, or a message URL."`
	Limit  int      `help:"Replies per page (max: 200)." default:"50"`
	Cursor string   `help:"Resume after the reply timestamp in next_cursor."`
	All    bool     `help:"Fetch all pages."`
}

func (ThreadListCmd) Help() string {
	return `List replies oldest first, with the parent included on the first page. Two forms:

  slack thread list <channel> <parent-ts>   # channel + parent timestamp
  slack thread list <message-url>             # a Slack message permalink

A link to any reply works too: its thread_ts resolves to the parent, so
you get the same thread. Use --all for every page.`
}

func (c *ThreadListCmd) Run(cli *CLI) error {
	if c.All && c.Cursor != "" {
		return &output.Error{Err: "invalid_input", Detail: "--all and --cursor are mutually exclusive", Code: output.ExitGeneral}
	}

	ref, err := parseThreadRef(c.Args)
	if err != nil {
		return &output.Error{Err: "invalid_input", Detail: err.Error(), Code: output.ExitGeneral}
	}
	if !threadTimestampRE.MatchString(ref.ts) {
		return &output.Error{
			Err:    "invalid_input",
			Detail: "Parent timestamp must use Slack's seconds.microseconds format",
			Input:  ref.ts,
			Code:   output.ExitGeneral,
		}
	}

	p := cli.NewPrinter()
	if c.Cursor != "" && !threadTimestampAfter(c.Cursor, ref.ts) {
		err := &output.Error{
			Err:    "invalid_cursor",
			Detail: "Thread cursor must be a Slack reply timestamp after the parent",
			Hint:   "Rerun without --cursor or use the next_cursor from this thread.",
			Code:   output.ExitGeneral,
		}
		_ = p.PrintMeta(output.Meta{Error: err.Err})
		return err
	}

	client, err := cli.NewClient()
	if err != nil {
		return err
	}

	r := cli.NewResolver(client)
	ctx, cancel := cli.Context()
	defer cancel()

	channelID, err := r.ResolveChannel(ctx, ref.channel)
	if err != nil {
		return cli.channelResolveError(ref.channel, err)
	}

	limit := c.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	fetch := func(cursor string) ([]slack.Message, string, error) {
		oldest := cursor
		if cursor == "" {
			oldest = ref.ts
		}
		// Slack's oldest-first cursor skips the reply at the page boundary.
		// Start each request strictly after the last reply we emitted.
		msgs, hasMore, slackCursor, err := client.Bot().GetConversationRepliesContext(ctx, &slack.GetConversationRepliesParameters{
			ChannelID: channelID,
			Timestamp: ref.ts,
			Limit:     limit,
			Oldest:    oldest,
		})
		if err != nil {
			return nil, "", err
		}

		replies := msgs
		hasParent := len(msgs) > 0 && msgs[0].Timestamp == ref.ts
		if hasParent {
			replies = msgs[1:]
		}
		// The not-found checks describe the whole thread, so run them only
		// when starting from the parent, including on a retry of page one.
		if cursor == "" {
			if len(msgs) == 0 {
				return nil, "", output.ThreadNotFoundNoMessage(ref.channel, ref.ts)
			}
			if !hasParent {
				return nil, "", threadPaginationError("Slack omitted the parent from the first page")
			}
			if len(msgs) == 1 && msgs[0].ReplyCount == 0 {
				return nil, "", output.ThreadNotFoundNoReplies(ref.ts)
			}
		} else {
			msgs = replies
		}

		last := oldest
		for _, reply := range replies {
			if !threadTimestampAfter(reply.Timestamp, last) {
				return nil, "", threadPaginationError("Slack returned a reply timestamp that is invalid or out of order")
			}
			last = reply.Timestamp
		}
		if !hasMore && slackCursor == "" {
			return msgs, "", nil
		}
		if len(replies) == 0 {
			return nil, "", threadPaginationError("Slack indicated more pages without returning a reply")
		}
		return msgs, last, nil
	}

	return streamPages(ctx, cli, p, "conversations.replies", c.Cursor, c.All, fetch, func(msgs []slack.Message) error {
		for _, msg := range msgs {
			m := messageToMap(msg)
			m["channel_id"] = channelID
			if err := p.PrintItem(m); err != nil {
				return err
			}
		}
		return nil
	})
}

var threadTimestampRE = regexp.MustCompile(`^(0|[1-9][0-9]*)\.[0-9]{6}$`)

// Compare seconds by digit count first, then compare the fixed-point strings.
// Floating point can round different Slack microsecond timestamps to one value.
func threadTimestampAfter(ts, bound string) bool {
	return threadTimestampRE.MatchString(ts) &&
		(len(ts) > len(bound) || (len(ts) == len(bound) && ts > bound))
}

func threadPaginationError(detail string) *output.Error {
	return &output.Error{
		Err:      "pagination_error",
		Detail:   detail,
		Endpoint: "conversations.replies",
		Code:     output.ExitGeneral,
	}
}
