package cmd

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/tammersaleh/slack-cli/internal/api"
	"github.com/tammersaleh/slack-cli/internal/mdblocks"
	"github.com/tammersaleh/slack-cli/internal/output"
	"github.com/tammersaleh/slack-cli/internal/resolve"
)

type DraftCmd struct {
	List   DraftListCmd   `cmd:"" help:"List drafts."`
	Create DraftCreateCmd `cmd:"" help:"Create a new draft."`
	Update DraftUpdateCmd `cmd:"" help:"Update an existing draft."`
	Delete DraftDeleteCmd `cmd:"" help:"Delete drafts."`
}

// skillHint is the recovery pointer for draft block/attachment validation
// rejections.
// Agents read it from the JSON error on stderr; humans see it via --help
// text. Points at the install command rather than a doc URL because the
// SKILL.md is meant to live on the agent host, not be fetched ad-hoc.
const skillHint = "For the rich_text shape, load the slack-cli skill (install: 'skills add tammersaleh/slack-cli -g -y')."

type DraftListCmd struct {
	Limit          int  `help:"Page size, 1-100 (Slack caps drafts.list at 100 and has no cursor). The default listing also asks Slack for its active drafts, so unsent drafts older than the newest page are still listed." default:"50"`
	IncludeSent    bool `help:"Include drafts already sent (hidden by default; the trailer's suppressed_sent counts them). Lists only the most recently updated --limit drafts."`
	IncludeDeleted bool `help:"Include drafts marked deleted server-side (hidden by default; the trailer's suppressed_deleted counts them). Lists only the most recently updated --limit drafts."`
}

func (DraftListCmd) Help() string {
	return `Lists the drafts that are neither sent nor deleted, most recently updated first.

Slack's drafts.list returns at most 100 drafts of every state and cannot page.
When that page is truncated, the default listing makes a second request for
the drafts Slack counts as active (neither sent nor deleted, filtered before
the limit), so an unsent draft older than the newest page is still listed.
--limit is the page size of each request, not a cap on rows. has_more: true then means Slack
holds more active drafts than --limit. Past 100 they cannot be listed.

--include-sent and --include-deleted read only the most recently updated
--limit drafts of every state. has_more: true there means older drafts exist
that no flag reaches.`
}

// draftData is the parsed draft object from Slack responses.
//
// Note there is no client_last_updated_ts field: that is a *request* parameter,
// which update and delete send derived from LastUpdatedTS via padDraftTS. The
// response carries last_updated_ts (and last_updated_client), verified against a
// real drafts.list payload.
//
// The three state flags are pointers because Slack omits them on some rows. An
// absent key is reported as absent, never as false. Read them through sent()
// and deleted().
type draftData struct {
	ID             string          `json:"id"`
	ClientMsgID    string          `json:"client_msg_id"`
	UserID         string          `json:"user_id"`
	TeamID         string          `json:"team_id"`
	DateCreated    int64           `json:"date_created"`
	DateScheduled  int64           `json:"date_scheduled"`
	LastUpdatedTS  string          `json:"last_updated_ts"`
	Blocks         json.RawMessage `json:"blocks"`
	Attachments    json.RawMessage `json:"attachments,omitempty"`
	FileIDs        []string        `json:"file_ids"`
	IsFromComposer *bool           `json:"is_from_composer"`
	IsDeleted      *bool           `json:"is_deleted"`
	IsSent         *bool           `json:"is_sent"`
	Destinations   []destination   `json:"destinations"`

	// files holds the file objects the same response carried for FileIDs,
	// joined by joinDraftFiles. It is not part of the draft object on the wire.
	files []draftFile
}

// sent reports whether Slack marked the draft as already sent.
func (d *draftData) sent() bool { return d.IsSent != nil && *d.IsSent }

// deleted reports whether Slack marked the draft as deleted (a tombstone).
func (d *draftData) deleted() bool { return d.IsDeleted != nil && *d.IsDeleted }

type destination struct {
	ChannelID string   `json:"channel_id,omitempty"`
	UserIDs   []string `json:"user_ids,omitempty"`
	ThreadTS  string   `json:"thread_ts,omitempty"`
	Broadcast bool     `json:"broadcast,omitempty"`
}

// normalizeDestinationsForWrite strips user_ids from destinations that also
// have a channel_id. Slack's drafts.list response includes both for
// single-recipient DMs, but drafts.update / drafts.create reject the combo
// with "both_user_ids_and_channel_id_provided_in_destination". channel_id
// wins since it's the canonical identifier once the conversation exists.
func normalizeDestinationsForWrite(dests []destination) []destination {
	out := make([]destination, len(dests))
	for i, d := range dests {
		out[i] = d
		if d.ChannelID != "" {
			out[i].UserIDs = nil
		}
	}
	return out
}

type draftsListResponse struct {
	Drafts  []draftData `json:"drafts"`
	Files   []draftFile `json:"files"`
	HasMore bool        `json:"has_more"`
}

// draftPageMax is the largest page drafts.list returns: a limit above 100 is
// clamped to 100, and the endpoint has no continuation parameter (measured
// 2026-11-10, see docs/draft-messages.md). One request therefore reaches the
// 100 most recently updated drafts, and draftLookup adds the active ones.
const draftPageMax = 100

func (c *DraftListCmd) Run(cli *CLI) error {
	if c.Limit < 1 || c.Limit > draftPageMax {
		return &output.Error{Err: "invalid_input", Detail: fmt.Sprintf("--limit must be between 1 and %d", draftPageMax), Code: output.ExitGeneral}
	}
	client, err := cli.NewSessionClient()
	if err != nil {
		return err
	}
	ctx, cancel := cli.Context()
	defer cancel()
	p := cli.NewPrinter()

	drafts, hasMore, err := fetchDrafts(ctx, client, false, c.Limit)
	if err != nil {
		return cli.ClassifyError(err)
	}
	// A hidden draft is counted once, under the first filter that hid it, so
	// the two counts add up to the number of rows withheld from this page.
	var suppressedSent, suppressedDeleted int
	listed := make(map[string]bool, len(drafts))
	for _, d := range drafts {
		if d.sent() && !c.IncludeSent {
			suppressedSent++
			continue
		}
		if d.deleted() && !c.IncludeDeleted {
			suppressedDeleted++
			continue
		}
		listed[d.ID] = true
		if err := p.PrintItem(formatDraft(d)); err != nil {
			return err
		}
	}

	// The page is the most recently updated drafts of every state, so on an
	// account with many sent and deleted drafts it can hold few live ones, or
	// none. The default listing asks for live drafts, and is_active=true
	// filters before the limit, so it reaches the ones the page left out.
	// Rows already printed are skipped: the two answers overlap.
	if hasMore && !c.IncludeSent && !c.IncludeDeleted {
		active, activeMore, err := fetchDrafts(ctx, client, true, c.Limit)
		if err != nil {
			return abortWithTrailer(p, cli.ClassifyError(err), 0)
		}
		for _, d := range active {
			if listed[d.ID] || d.sent() || d.deleted() {
				continue
			}
			if err := p.PrintItem(formatDraft(d)); err != nil {
				return err
			}
		}
		hasMore = activeMore
	}
	return p.PrintMeta(output.Meta{
		HasMore:           hasMore,
		SuppressedSent:    &suppressedSent,
		SuppressedDeleted: &suppressedDeleted,
	})
}

func fetchDrafts(ctx context.Context, client *api.Client, activeOnly bool, limit int) ([]draftData, bool, error) {
	params := map[string]string{
		"limit": strconv.Itoa(limit),
	}
	if activeOnly {
		params["is_active"] = "true"
	}
	data, err := client.RetryInternalForm(ctx, "drafts.list", params)
	if err != nil {
		return nil, false, err
	}
	var resp draftsListResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, false, err
	}
	joinDraftFiles(resp.Drafts, resp.Files)
	return resp.Drafts, resp.HasMore, nil
}

// resolveDestination turns the split recipients into a single draft
// destination: a channel_id (exactly one channel recipient, current behavior)
// or a user_ids set (one or more user recipients, a DM/MPDM that need not
// exist yet). Mixing kinds, multiple channels, or --thread/--broadcast on a
// user destination are fatal input errors. User recipients are resolved fully
// before any write; every unresolved input is reported and aborts the command.
func (c *DraftCreateCmd) resolveDestination(ctx context.Context, cli *CLI, r *resolve.Resolver, channels, users []string) (destination, error) {
	if len(channels) > 0 && len(users) > 0 {
		return destination{}, &output.Error{Err: "invalid_input", Detail: "cannot mix channel and user recipients; bare names are channels, use @name for a person", Code: output.ExitGeneral}
	}

	if len(users) > 0 {
		if c.Thread != "" || c.Broadcast {
			return destination{}, &output.Error{Err: "invalid_input", Detail: "--thread/--broadcast apply to a channel destination only, not a DM/MPDM (user) destination", Code: output.ExitGeneral}
		}
		// Malformed URLs were already rejected in splitRecipients, and a
		// well-formed user URL resolves cleanly, so a verdict on the input
		// here is a genuine not-found. Every unresolved input is collected
		// and reported together. A lookup that failed is not a verdict on
		// anyone: it stops resolution under its own code.
		ids := make([]string, 0, len(users))
		seen := make(map[string]bool, len(users))
		var failed []string
		for _, u := range users {
			id, err := r.ResolveUser(ctx, u)
			if err != nil {
				// A name several users hold stops here with its candidates;
				// it cannot share one row with the not-found inputs.
				if _, ambiguous := ambiguousUserError(err); ambiguous || !isInputResolveErr(err) {
					return destination{}, cli.userResolveError(u, err)
				}
				failed = append(failed, u)
				continue
			}
			if !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
		if len(failed) > 0 {
			return destination{}, output.UserNotFound(strings.Join(failed, ", "))
		}
		return destination{UserIDs: ids}, nil
	}

	if len(channels) != 1 {
		return destination{}, &output.Error{Err: "invalid_input", Detail: "exactly one channel recipient is allowed (use multiple @name/Uxxx args for a DM/MPDM)", Code: output.ExitGeneral}
	}
	channelID, err := r.ResolveChannel(ctx, channels[0])
	if err != nil {
		return destination{}, cli.channelResolveError(channels[0], err)
	}
	dest := destination{ChannelID: channelID}
	if c.Thread != "" {
		dest.ThreadTS = c.Thread
		dest.Broadcast = c.Broadcast
	}
	return dest, nil
}

type DraftCreateCmd struct {
	Recipients    []string `arg:"" required:"" name:"recipient" help:"Channel (one) or users (@name/email/Uxxx, one or more for a DM/MPDM)."`
	Thread        string   `help:"Thread timestamp to reply to."`
	Broadcast     bool     `help:"With --thread, also post to channel."`
	At            string   `help:"Schedule send at RFC 3339 timestamp or YYYY-MM-DD."`
	DateScheduled int64    `help:"Schedule send at Unix epoch (alternative to --at)."`
	Table         string   `help:"Build a table from a CSV/TSV file and attach it (first row bold)."`
	NoHeader      bool     `help:"With --table, treat the first row as data, not a bold header."`
	File          []string `sep:"none" placeholder:"PATH" help:"Upload a file and attach it to the draft (repeatable; kept in flag order). Alone, it makes a file-only draft."`
	Markdown      bool     `help:"Read Markdown on stdin instead of Block Kit JSON (see --help for the subset)."`
	PrintPayload  bool     `help:"With --markdown, print the payload as JSON without API calls. User mentions must use IDs."`
}

func (DraftCreateCmd) Help() string {
	return `Pipe the body on stdin. With --markdown it is Markdown; otherwise it
is Block Kit JSON - either a bare array of top-level blocks, or an object
{"blocks":[...],"attachments":[...]}.

Markdown subset: paragraphs, headings (# ## ### become header blocks at
level 1-3, the composer's big/medium/small; deeper clamps to 3; heading text
is plain, so formatting flattens and a link or mention in a heading is
rejected), horizontal rules (---, ***, ___ become divider blocks), bullet
and ordered lists nested to three levels, **bold**,
*italic* (single star is italic, not Slack-mrkdwn bold), ~~strike~~,
` + "`code`" + `, fenced and indented code blocks, > quotes (holding
paragraphs, lists, and code), [text](https://url), bare URLs, :emoji:,
<@U01XYZ>, <@handle>, <#C01ABC>, @here/@channel/@everyone. Heading levels past 3,
formatting inside headings and link text, code-fence language tags, link
titles, and <#C01ABC|label> labels are dropped. Anything else - bare @name
mentions (use <@handle> or <@Uxxx>), images, HTML, pipe tables (use --table) - is
rejected with invalid_markdown and a line number rather than dropped.
<@handle> matches a person's exact Slack handle, case-insensitively,
in the session user directory. Use <@Uxxx> or <@Wxxx> with --print-payload.

  cat body.md | slack draft create '#general' --markdown
  cat body.md | slack draft create '#general' --markdown --print-payload | jq .blocks

Top-level blocks must be rich_text, header, or divider - Slack's draft
compose editor strips section / context and bare table blocks when the
user opens the draft. A header is {"type":"header","level":1..3,
"text":{"type":"plain_text","text":"...","emoji":true}}, the composer's own
heading shape; a divider is {"type":"divider"}, its horizontal rule. A
table goes in an attachment instead: put a "table" block
in attachments[].blocks[], or use --table to build one from CSV/TSV.

Recipients: one channel (#name, bare name, or Cxxx/Dxxx id), or one or
more users (@name, email, or Uxxx id) for a DM / multi-person DM that need
not exist yet. Bare names are channels; use @name for a person. Channel
and user recipients can't be mixed. --thread / --broadcast apply to a
channel destination only.

  slack draft create @alice            < blocks.json   # new 1:1 DM
  slack draft create @alice @bob U0333 < blocks.json   # new MPDM (<=8 people)

Minimal invocation:

  echo '[{"type":"rich_text","elements":[{"type":"rich_text_section","elements":[{"type":"text","text":"hello"}]}]}]' \
    | slack draft create '#general'

With a table (the table block lives in an attachment):

  slack draft create '#general' < payload.json   # {"blocks":[...],"attachments":[{"blocks":[{"type":"table",...}]}]}
  slack draft create '#general' --table report.tsv   # build the table from a file (first row bold; --no-header to disable)

With files (each --file is uploaded, then attached in flag order; the body
is optional, so --file alone stages a file-only draft):

  cat body.md | slack draft create '#general' --markdown --file report.pdf
  slack draft create @alice --file a.png --file b.png

The upload happens last, after the body and recipients are validated. If
Slack then refuses the draft, the uploaded files are deleted. If the draft
write's outcome is unknown (timeout, rate limit, server error) they are left
in place and the error's detail names their ids. Nothing shares the file
with anyone until the draft is sent.

Thread reply / scheduled send:

  slack draft create '#general' --thread 1713299000.123456 < blocks.json
  slack draft create '#general' --at 2026-04-20T09:00:00-07:00 < blocks.json

For the full Block Kit shape, load the slack-cli skill
(install: 'skills add tammersaleh/slack-cli -g -y').`
}

func (c *DraftCreateCmd) Run(cli *CLI) error {
	if c.Broadcast && c.Thread == "" {
		return &output.Error{Err: "invalid_input", Detail: "--broadcast requires --thread", Code: output.ExitGeneral}
	}
	if c.At != "" && c.DateScheduled > 0 {
		return &output.Error{Err: "invalid_input", Detail: "--at and --date-scheduled are mutually exclusive", Code: output.ExitGeneral}
	}
	if c.PrintPayload {
		if err := checkPrintPayloadFlags(c.Markdown, c.At != "" || c.DateScheduled > 0 || c.Thread != "" || c.Broadcast || len(c.File) > 0); err != nil {
			return err
		}
	}
	if err := validateDraftFiles(c.File); err != nil {
		return err
	}

	session := draftSession{cli: cli}
	defer session.close()
	payload, err := readDraftPayload(cli, c.Markdown, session.mentionLookup(c.PrintPayload))
	if err != nil {
		return err
	}
	if payload, err = applyTableFlag(payload, c.Table, !c.NoHeader); err != nil {
		return err
	}
	// A file is renderable content by itself: the composer's own file-only
	// draft is an empty blocks array plus file_ids.
	if len(c.File) == 0 {
		if payload.empty() {
			return output.MissingBlocks()
		}
		if !payload.hasRenderableContent() {
			return errNoRenderableContent()
		}
	}
	if c.PrintPayload {
		return printPayload(cli, payload)
	}

	scheduled := c.DateScheduled
	if c.At != "" {
		epoch, err := parseScheduledTime(c.At)
		if err != nil {
			return output.InvalidTimestamp("--at", c.At)
		}
		scheduled = epoch
	}

	// The internal drafts.create endpoint needs a session (xoxc-) token. Build
	// that client first so a non-session token fails fast, before resolution.
	client, err := session.open()
	if err != nil {
		return err
	}
	// NewClient below (channel-name path only) overwrites the auth method
	// captured by NewSessionClient. Restore it for the session writes.
	sessionAuthMethod := cli.authMethod

	channels, users, derr := splitRecipients(c.Recipients)
	if derr != nil {
		return derr
	}

	// A name-shaped channel recipient resolves on the workspace (T-prefix)
	// client: users.conversations and conversations.list are both
	// enterprise_is_restricted on the org context the session client targets
	// on Enterprise Grid, so no #name/bare name could ever resolve on it.
	// Every other form stays on the session client so it acquires no
	// workspace-credential requirement it never had: channel/user IDs and
	// URLs resolve locally, and @name/email users keep the org-level
	// directory that has always worked (users.list works on the org token;
	// moving it to a workspace credential is an unverified scope change that
	// could narrow visibility or change a duplicated name's collision
	// winner, and a workspace OAuth bot lacks users:read.email). Invalid
	// recipient sets also stay here so their invalid_input verdict can't be
	// preempted by a not_authed from a client the command never needed.
	resolverClient := client
	resolveAuthMethod := sessionAuthMethod
	if len(users) == 0 && len(channels) == 1 && resolve.ChannelInputNeedsLookup(channels[0]) {
		pubClient, err := cli.NewClient()
		if err != nil {
			return err
		}
		resolveAuthMethod = cli.authMethod
		cli.authMethod = sessionAuthMethod
		resolverClient = pubClient
	}
	r := session.resolver
	if r == nil || resolverClient != client {
		r = cli.NewResolver(resolverClient)
	} else {
		cli.resolver = r
	}
	p := cli.NewPrinter()
	ctx := session.context()

	// A failed lookup is classified against the credential it ran on.
	var dest destination
	derr = cli.withAuthMethod(resolveAuthMethod, func() error {
		var err error
		dest, err = c.resolveDestination(ctx, cli, r, channels, users)
		return err
	})
	if derr != nil {
		return derr
	}
	destsJSON, err := json.Marshal([]destination{dest})
	if err != nil {
		return &output.Error{Err: "encode_error", Detail: err.Error(), Code: output.ExitGeneral}
	}

	// Upload last, once nothing local can still fail: an input error must
	// never leave an uploaded file behind.
	uploaded, err := cli.uploadDraftFiles(ctx, client, c.File)
	if err != nil {
		return err
	}
	fileIDs, err := fileIDsJSON(uploaded)
	if err != nil {
		return err
	}

	params := map[string]string{
		"blocks":           payload.blocksOrEmpty(),
		"destinations":     string(destsJSON),
		"client_msg_id":    uuid.NewString(),
		"file_ids":         fileIDs,
		"is_from_composer": "true",
	}
	if payload.hasAttachments {
		params["attachments"] = payload.attachments
	}
	if scheduled > 0 {
		params["date_scheduled"] = strconv.FormatInt(scheduled, 10)
	}

	data, err := client.PostInternalForm(ctx, "drafts.create", params)
	if err != nil {
		return settleUploads(ctx, client, err, cli.ClassifyError(err), uploaded)
	}

	// The write succeeded, so a response that does not parse deletes nothing.
	draft, err := parseDraftWrite(data, "drafts.create")
	if err != nil {
		return err
	}
	if err := p.PrintItem(formatDraft(draft)); err != nil {
		return err
	}
	return p.PrintMeta(output.Meta{})
}

type DraftUpdateCmd struct {
	DraftID       string   `arg:"" required:"" help:"Draft ID to update."`
	At            string   `help:"Reschedule send at RFC 3339 timestamp or YYYY-MM-DD."`
	DateScheduled int64    `help:"Reschedule send at Unix epoch (use --clear-schedule to remove)."`
	ClearSchedule bool     `help:"Remove scheduled send."`
	Table         string   `help:"Replace attachments with a table built from a CSV/TSV file (first row bold)."`
	NoHeader      bool     `help:"With --table, treat the first row as data, not a bold header."`
	File          []string `sep:"none" placeholder:"PATH" help:"Upload a file and replace the draft's files with it (repeatable; kept in flag order). Without --file the draft's files are kept."`
	NoFiles       bool     `help:"Remove every file from the draft. The files themselves are not deleted."`
	Markdown      bool     `help:"Read Markdown on stdin instead of Block Kit JSON; replaces the blocks, keeps attachments."`
	PrintPayload  bool     `help:"With --markdown, print the payload as JSON without API calls. User mentions must use IDs."`
}

func (DraftUpdateCmd) Help() string {
	return `Update a draft's content and/or reschedule it. Optional body on
stdin: Markdown with --markdown (replaces the blocks, keeps attachments; same
subset as draft create), or Block Kit JSON - a bare blocks array, or an
object {"blocks":...,"attachments":...}. Each field is independent - a
provided field replaces, an absent one is preserved; {"attachments":[]}
clears attachments. --table replaces the attachments with a table built
from a CSV/TSV file. Same rich_text-only rule for top-level blocks as draft
create. --print-payload prints what this invocation would submit (not the
merged draft - the existing draft is not fetched) and updates nothing.
Use <@Uxxx> or <@Wxxx> for user mentions with --print-payload.

Files are a third independent field: with no file flag the draft's files
are kept, --file PATH (repeatable) uploads and replaces them with the given
files, and --no-files removes them all. Neither deletes the files it
displaces. A file counts as content, so a file-only draft can be
rescheduled, and --no-files on one is refused (invalid_blocks) unless a body
or a table comes with it. If Slack refuses the update the files uploaded for
it are deleted (or, when the draft turns out to be tombstoned, attached to
its replacement); if the update's outcome is unknown they are left in place
and the error's detail names their ids.

A draft that was already sent is refused with draft_already_sent and
nothing is written; use draft create for a new message.

If Slack Desktop has already tombstoned the draft (is_deleted=true), the
CLI transparently creates a replacement at the same destination - carrying
its blocks, attachments, and files - and emits the new draft to stdout with
replaced_draft_id naming the old one. A changed id means a tombstone was
replaced, never that a sent draft was.

Examples:

  slack draft update Dr01234 --markdown < body.md    # replace blocks from Markdown
  slack draft update Dr01234 < blocks.json           # replace blocks
  echo '{"attachments":[{"blocks":[{"type":"table","rows":[...]}]}]}' | slack draft update Dr01234
  slack draft update Dr01234 --table report.tsv      # replace attachments with a table
  slack draft update Dr01234 --file report.pdf       # replace the draft's files
  slack draft update Dr01234 --no-files              # remove the draft's files
  slack draft update Dr01234 --at 2026-04-22         # reschedule only
  slack draft update Dr01234 --clear-schedule        # drop scheduled send`
}

func (c *DraftUpdateCmd) Run(cli *CLI) error {
	scheduledFlags := 0
	if c.At != "" {
		scheduledFlags++
	}
	if c.DateScheduled > 0 {
		scheduledFlags++
	}
	if c.ClearSchedule {
		scheduledFlags++
	}
	if scheduledFlags > 1 {
		return &output.Error{Err: "invalid_input", Detail: "--at, --date-scheduled, and --clear-schedule are mutually exclusive", Code: output.ExitGeneral}
	}

	if len(c.File) > 0 && c.NoFiles {
		return &output.Error{Err: "invalid_input", Detail: "--file and --no-files are mutually exclusive: --file already replaces the draft's files", Code: output.ExitGeneral}
	}
	fileFlags := len(c.File) > 0 || c.NoFiles

	if c.PrintPayload {
		if err := checkPrintPayloadFlags(c.Markdown, scheduledFlags > 0 || fileFlags); err != nil {
			return err
		}
	}
	if err := validateDraftFiles(c.File); err != nil {
		return err
	}

	// stdin payload (blocks and/or attachments); absent fields keep their
	// existing values.
	session := draftSession{cli: cli}
	defer session.close()
	payload, err := readDraftPayload(cli, c.Markdown, session.mentionLookup(c.PrintPayload))
	if err != nil {
		return err
	}
	if payload, err = applyTableFlag(payload, c.Table, !c.NoHeader); err != nil {
		return err
	}
	if payload.empty() && scheduledFlags == 0 && !fileFlags {
		return &output.Error{Err: "invalid_input", Detail: "No update specified: pipe Block Kit JSON (blocks and/or attachments) on stdin, pass --table, pass --file / --no-files, or pass --at / --date-scheduled / --clear-schedule", Code: output.ExitGeneral}
	}
	if c.PrintPayload {
		// Preview shows what this invocation would submit, not the merged
		// draft: the existing draft is not fetched, so preserved attachments
		// are not shown.
		return printPayload(cli, payload)
	}

	client, err := session.open()
	if err != nil {
		return err
	}
	p := cli.NewPrinter()
	ctx := session.context()

	existing, err := findDraftByID(ctx, client, c.DraftID)
	if err != nil {
		if oe, ok := err.(*output.Error); ok {
			return oe
		}
		return cli.ClassifyError(err)
	}

	// A sent draft is refused, and checked before the tombstone branch: a
	// replacement would be an unsent copy of a message the recipient already
	// has, one click from being sent twice.
	if existing.sent() {
		return output.DraftAlreadySent(c.DraftID)
	}

	intent, err := c.buildIntent(existing, payload)
	if err != nil {
		return err
	}

	// Skip the doomed update when we already know the draft is tombstoned.
	// Desktop's Drafts-panel reconciliation tombstones any server draft
	// whose blocks lack a rich_text body (see validateBlockShapes), and
	// a second Slack client (browser, another Desktop) can tombstone one
	// out of band too. Once tombstoned, drafts.update and drafts.delete both
	// reject the draft. The only path forward is to create a fresh draft at
	// the same destination.
	// Upload once the effective draft is known to be valid, and before the
	// tombstone branch: the replacement create carries the same ids.
	uploaded, err := cli.uploadDraftFiles(ctx, client, c.File)
	if err != nil {
		return err
	}
	if len(c.File) > 0 {
		if intent.fileIDs, err = fileIDsJSON(uploaded); err != nil {
			return err
		}
	}

	if existing.deleted() {
		warnTombstoned(p.Err, c.DraftID)
		return c.createReplacement(ctx, cli, client, p, intent, uploaded)
	}

	params := map[string]string{
		"draft_id":               existing.ID,
		"client_last_updated_ts": padDraftTS(existing.LastUpdatedTS),
		"blocks":                 intent.blocks,
		"destinations":           intent.destinations,
		"client_msg_id":          existing.ClientMsgID,
		"file_ids":               intent.fileIDs,
		"is_from_composer":       "true", // match drafts.create; heal old drafts stuck at false
		"date_scheduled":         strconv.FormatInt(intent.scheduled, 10),
	}
	if intent.attachments != "" {
		params["attachments"] = intent.attachments
	}

	data, err := client.PostInternalForm(ctx, "drafts.update", params)
	if err != nil {
		// Every exit below but the replacement settles the files uploaded
		// for this update against the write's own error: deleted when Slack
		// refused it, left in place and named when its outcome is unknown.
		oErr := cli.ClassifyError(err)
		if isSystemicErr(oErr) {
			return settleUploads(ctx, client, err, oErr, uploaded)
		}
		// The draft may have been sent or tombstoned between the lookup and
		// the write. Slack's error string does not say which (a sent draft
		// and a tombstone were both seen as draft_update_invalid), so the
		// draft's state on a second look decides: sent is refused, deleted is
		// replaced, and anything else is Slack's own error. The second look
		// comes before any cleanup, because the replacement reuses the files.
		current, lookupErr := findDraftByID(ctx, client, c.DraftID)
		switch {
		case lookupErr != nil:
			return settleUploads(ctx, client, err, oErr, uploaded)
		case current.sent():
			return settleUploads(ctx, client, err, output.DraftAlreadySent(c.DraftID), uploaded)
		case current.deleted():
			warnTombstoned(p.Err, c.DraftID)
			return c.createReplacement(ctx, cli, client, p, intent, uploaded)
		}
		return settleUploads(ctx, client, err, oErr, uploaded)
	}
	// The write succeeded, so a response that does not parse deletes nothing.
	draft, err := parseDraftWrite(data, "drafts.update")
	if err != nil {
		return err
	}
	if err := p.PrintItem(formatDraft(draft)); err != nil {
		return err
	}
	return p.PrintMeta(output.Meta{})
}

// draftWriteIntent holds the pre-serialized form fields shared between an
// in-place update and a replacement create. Built once per command.
type draftWriteIntent struct {
	blocks       string // JSON-encoded Block Kit array
	attachments  string // JSON-encoded attachments array; "" omits the param
	destinations string // JSON-encoded destinations array (normalized)
	fileIDs      string // JSON-encoded file_ids array; --file overwrites it after the upload
	scheduled    int64
}

func (c *DraftUpdateCmd) buildIntent(existing *draftData, payload draftPayload) (*draftWriteIntent, error) {
	// Tri-state per field: a provided field replaces, an absent one preserves
	// the existing value. Provided fields were shape-checked at parse time.
	blocksJSON := string(existing.Blocks)
	if payload.hasBlocks {
		blocksJSON = payload.blocks
	}
	if blocksJSON == "" || blocksJSON == "null" {
		blocksJSON = "[]"
	}

	attachmentsJSON := string(existing.Attachments)
	if payload.hasAttachments {
		attachmentsJSON = payload.attachments
	}
	// Don't echo a server-sent null back as the attachments param; treat it
	// as "none" so it's omitted (preserve-nothing) rather than sent.
	if attachmentsJSON == "null" {
		attachmentsJSON = ""
	}

	// Renderable-content rule on the EFFECTIVE draft. Re-running
	// validateBlockShapes also guards a schedule-only update that would
	// round-trip existing blocks unable to survive reconciliation. Existing
	// attachments are detected leniently (round-tripped verbatim, not
	// re-validated against the supported subset).
	hasBody, err := validateBlockShapes([]byte(blocksJSON))
	if err != nil {
		return nil, err
	}
	// Files are the third kind of content. --no-files leaves none, --file
	// will leave at least one once uploaded, and otherwise the draft keeps
	// what it has. A dangling id (its file deleted) still counts: Slack keeps
	// it in file_ids and the CLI cannot tell from the draft alone.
	keptFileIDs := existing.FileIDs
	if c.NoFiles || len(c.File) > 0 {
		keptFileIDs = nil
	}
	hasFiles := len(keptFileIDs) > 0 || len(c.File) > 0
	if !hasBody && !attachmentsContainTable([]byte(attachmentsJSON)) && !hasFiles {
		return nil, errNoRenderableContent()
	}

	destsJSON, err := json.Marshal(normalizeDestinationsForWrite(existing.Destinations))
	if err != nil {
		return nil, &output.Error{Err: "encode_error", Detail: err.Error(), Code: output.ExitGeneral}
	}

	scheduled := existing.DateScheduled
	switch {
	case c.ClearSchedule:
		scheduled = 0
	case c.At != "":
		epoch, err := parseScheduledTime(c.At)
		if err != nil {
			return nil, output.InvalidTimestamp("--at", c.At)
		}
		scheduled = epoch
	case c.DateScheduled > 0:
		scheduled = c.DateScheduled
	}

	fileIDs, err := fileIDsJSON(keptFileIDs)
	if err != nil {
		return nil, err
	}

	return &draftWriteIntent{
		blocks:       blocksJSON,
		attachments:  attachmentsJSON,
		destinations: string(destsJSON),
		fileIDs:      fileIDs,
		scheduled:    scheduled,
	}, nil
}

// createReplacement creates a fresh draft from intent in place of a
// tombstoned one. uploaded names the files this invocation uploaded, which a
// failed create has to settle; files the old draft already had are in
// intent.fileIDs too and are never deleted.
func (c *DraftUpdateCmd) createReplacement(ctx context.Context, cli *CLI, client *api.Client, p *output.Printer, intent *draftWriteIntent, uploaded []string) error {
	params := map[string]string{
		"blocks":           intent.blocks,
		"destinations":     intent.destinations,
		"client_msg_id":    uuid.NewString(),
		"file_ids":         intent.fileIDs, // one file id on two drafts is accepted
		"is_from_composer": "true",
	}
	// Block attachments (e.g. a table) DO carry across - dropping them here
	// would silently lose the table on the very path meant to preserve drafts.
	if intent.attachments != "" {
		params["attachments"] = intent.attachments
	}
	if intent.scheduled > 0 {
		params["date_scheduled"] = strconv.FormatInt(intent.scheduled, 10)
	}

	data, err := client.PostInternalForm(ctx, "drafts.create", params)
	if err != nil {
		return settleUploads(ctx, client, err, cli.ClassifyError(err), uploaded)
	}
	draft, err := parseDraftWrite(data, "drafts.create")
	if err != nil {
		return err
	}
	// The row's id is not the one the caller passed. Say so on stdout, where
	// a JSONL consumer reads it, not only in the stderr warning.
	row := formatDraft(draft)
	row["replaced_draft_id"] = c.DraftID
	if err := p.PrintItem(row); err != nil {
		return err
	}
	return p.PrintMeta(output.Meta{})
}

// warnTombstoned writes a structured warning to stderr when a tombstoned
// draft forces auto-replacement. Not a fatal error - the replacement draft
// still lands on stdout as the command's normal output.
func warnTombstoned(w io.Writer, draftID string) {
	_, _ = fmt.Fprintf(w,
		`{"warning":"draft_tombstoned","draft_id":%q,"detail":"Draft was tombstoned by Slack Desktop (likely viewed there). Creating replacement at same destination - new draft ID on stdout."}`+"\n",
		draftID,
	)
}

type DraftDeleteCmd struct {
	DraftIDs []string `arg:"" required:"" name:"draft-id" help:"Draft IDs to delete."`
}

func (c *DraftDeleteCmd) Run(cli *CLI) error {
	client, err := cli.NewSessionClient()
	if err != nil {
		return err
	}
	p := cli.NewPrinter()
	ctx, cancel := cli.Context()
	defer cancel()

	lookup, err := newDraftLookup(ctx, client)
	if err != nil {
		return cli.ClassifyError(err)
	}

	errorCount := 0
	for _, id := range c.DraftIDs {
		d, err := lookup.find(ctx, id)
		if err != nil {
			var miss *output.Error
			if !errors.As(err, &miss) {
				return abortWithTrailer(p, cli.ClassifyError(err), errorCount)
			}
			errorCount++
			if err := p.PrintItem(miss.AsItem()); err != nil {
				return err
			}
			continue
		}
		// A draft Slack already marked deleted is the state the caller asked
		// for. drafts.delete would reject it, so none is sent.
		if d.deleted() {
			if err := p.PrintItem(draftDeleteRow(id, draftStatusAlreadyDeleted)); err != nil {
				return err
			}
			continue
		}
		params := map[string]string{
			"draft_id":               d.ID,
			"client_last_updated_ts": padDraftTS(d.LastUpdatedTS),
		}
		if _, err := client.PostInternalForm(ctx, "drafts.delete", params); err != nil {
			oErr := cli.ClassifyError(err)
			if isSystemicErr(oErr) {
				return abortWithTrailer(p, oErr, errorCount)
			}
			// The draft may have been deleted between the lookup and the
			// write. A second look decides on the draft's state, as draft
			// update does, never on Slack's error string. A draft still live
			// or absent from the list keeps Slack's error.
			if current, lookupErr := findDraftByID(ctx, client, id); lookupErr == nil && current.deleted() {
				if err := p.PrintItem(draftDeleteRow(id, draftStatusAlreadyDeleted)); err != nil {
					return err
				}
				continue
			}
			errorCount++
			// AsItem keeps the classifier's hint, which a hand-built row
			// dropped. The classifier does not know the draft id.
			item := oErr.AsItem()
			item["input"] = id
			if err := p.PrintItem(item); err != nil {
				return err
			}
			continue
		}
		if err := p.PrintItem(draftDeleteRow(id, draftStatusDeleted)); err != nil {
			return err
		}
	}

	meta := output.Meta{ErrorCount: errorCount}
	if err := p.PrintMeta(meta); err != nil {
		return err
	}
	if errorCount > 0 {
		return &output.ExitError{Code: output.ExitGeneral}
	}
	return nil
}

// draft delete reports each draft's outcome as a status, the way channel
// invite and kick do: one for the delete this run made, one for a draft that
// was already in the state asked for.
const (
	draftStatusDeleted        = "deleted"
	draftStatusAlreadyDeleted = "already_deleted"
)

func draftDeleteRow(id, status string) map[string]any {
	return map[string]any{"id": id, "status": status}
}

// draftLookup finds drafts by id across the two answers drafts.list can
// give: the most recently updated draftPageMax drafts of every state, and the
// drafts Slack counts as active (neither sent nor deleted), which it filters
// before the limit. The second is requested once, and only when an id is
// absent from a truncated first page, so a live draft pushed off that page by
// newer sent and deleted ones is still found.
type draftLookup struct {
	client       *api.Client
	byID         map[string]*draftData
	hasMore      bool // the every-state page was truncated
	activeLoaded bool
}

func newDraftLookup(ctx context.Context, client *api.Client) (*draftLookup, error) {
	drafts, hasMore, err := fetchDrafts(ctx, client, false, draftPageMax)
	if err != nil {
		return nil, err
	}
	l := &draftLookup{client: client, byID: make(map[string]*draftData, len(drafts)), hasMore: hasMore}
	l.add(drafts)
	return l, nil
}

// add indexes drafts, keeping the first record seen for an id.
func (l *draftLookup) add(drafts []draftData) {
	for i := range drafts {
		if _, ok := l.byID[drafts[i].ID]; !ok {
			l.byID[drafts[i].ID] = &drafts[i]
		}
	}
}

// find returns the draft with the given id. A miss is an *output.Error:
// draft_not_found when the first page held every draft, and
// draft_lookup_incomplete otherwise, because a sent or deleted draft past
// that page is out of reach and "not found" would be a claim the lookup
// cannot back. Any other error is a failed request, returned raw for the
// caller to classify.
func (l *draftLookup) find(ctx context.Context, id string) (*draftData, error) {
	if d, ok := l.byID[id]; ok {
		return d, nil
	}
	if !l.hasMore {
		return nil, output.DraftNotFound(id)
	}
	if !l.activeLoaded {
		active, _, err := fetchDrafts(ctx, l.client, true, draftPageMax)
		if err != nil {
			return nil, err
		}
		l.activeLoaded = true
		l.add(active)
		if d, ok := l.byID[id]; ok {
			return d, nil
		}
	}
	return nil, output.DraftLookupIncomplete(id)
}

// findDraftByID looks one draft up with a fresh draftLookup. A miss is an
// *output.Error. The caller is responsible for wrapping fetch errors via
// cli.ClassifyError.
func findDraftByID(ctx context.Context, client *api.Client, id string) (*draftData, error) {
	l, err := newDraftLookup(ctx, client)
	if err != nil {
		return nil, err
	}
	return l.find(ctx, id)
}

// padDraftTS normalises a Slack timestamp to exactly 7 decimal places.
// drafts.update and drafts.delete reject unpadded or over-long timestamps
// with conflicts. Shorter fractions are right-padded with zeros; longer
// fractions are truncated.
func padDraftTS(ts string) string {
	i := strings.Index(ts, ".")
	if i < 0 {
		return ts
	}
	frac := ts[i+1:]
	switch {
	case len(frac) < 7:
		frac += strings.Repeat("0", 7-len(frac))
	case len(frac) > 7:
		frac = frac[:7]
	}
	return ts[:i+1] + frac
}

// draftPayload is the parsed stdin payload for a draft write. stdin may be a
// bare JSON array (the legacy "just blocks" form) or an object
// {"blocks":[...],"attachments":[...]}. Tables live in attachments[].blocks[],
// never top-level blocks (the compose editor strips them there). Presence is
// tracked per field so `draft update` can tell "replace this" from "leave it
// alone".
type draftPayload struct {
	blocks         string // JSON array; meaningful only when hasBlocks
	hasBlocks      bool
	attachments    string // JSON array; meaningful only when hasAttachments
	hasAttachments bool
}

func (p draftPayload) empty() bool { return !p.hasBlocks && !p.hasAttachments }

// blocksOrEmpty returns the blocks JSON to send, defaulting to an empty array
// when only attachments were provided (an attachments-only table draft).
func (p draftPayload) blocksOrEmpty() string {
	if p.hasBlocks {
		return p.blocks
	}
	return "[]"
}

// hasRenderableContent reports whether a freshly-provided payload carries a
// non-empty rich_text body, a header or divider block, or a table attachment. A draft
// with none of those, and no file, gets tombstoned by Slack's reconciliation
// pass. Inputs are already shape-valid. Files are the caller's to count.
func (p draftPayload) hasRenderableContent() bool {
	if p.hasBlocks {
		if has, _ := validateBlockShapes([]byte(p.blocks)); has {
			return true
		}
	}
	return p.hasAttachments && attachmentsContainTable([]byte(p.attachments))
}

// errNoRenderableContent is the shared "draft would tombstone" rejection.
func errNoRenderableContent() error {
	return &output.Error{
		Err:    "invalid_blocks",
		Detail: "a draft needs a non-empty rich_text block, a header block, a divider block, a table attachment, or a file (--file) - Slack tombstones drafts with no renderable content.",
		Hint:   skillHint,
		Code:   output.ExitGeneral,
	}
}

// applyTableFlag folds a --table CSV/TSV file into the payload as a table
// attachment. It is mutually exclusive with stdin-provided attachments to
// avoid silent merge/ordering questions.
func applyTableFlag(p draftPayload, file string, header bool) (draftPayload, error) {
	if file == "" {
		return p, nil
	}
	if p.hasAttachments {
		return p, &output.Error{Err: "invalid_input", Detail: "--table and stdin attachments are mutually exclusive; provide one or the other", Code: output.ExitGeneral}
	}
	att, err := buildTableAttachment(file, header)
	if err != nil {
		return p, err
	}
	p.attachments, p.hasAttachments = att, true
	return p, nil
}

// buildTableAttachment reads a CSV/TSV file and renders it as a single table
// block wrapped in an attachment. The delimiter is auto-detected (tab vs
// comma) from the first line. With header, the first row's cells are bold
// rich_text; all other cells are plain raw_text - matching what Slack's own
// composer produces when you paste a table.
func buildTableAttachment(path string, header bool) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", &output.Error{Err: "invalid_input", Detail: "reading --table file: " + err.Error(), Code: output.ExitGeneral}
	}
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")) // strip UTF-8 BOM
	delim := ','
	firstLine, _, _ := bytes.Cut(data, []byte{'\n'})
	if bytes.IndexByte(firstLine, '\t') >= 0 {
		delim = '\t'
	}
	r := csv.NewReader(bytes.NewReader(data))
	r.Comma = delim
	r.FieldsPerRecord = -1 // tolerate ragged rows
	records, err := r.ReadAll()
	if err != nil {
		return "", &output.Error{Err: "invalid_input", Detail: "parsing --table file: " + err.Error(), Code: output.ExitGeneral}
	}
	if len(records) == 0 {
		return "", &output.Error{Err: "invalid_input", Detail: "--table file has no rows", Code: output.ExitGeneral}
	}
	rows := make([][]map[string]any, len(records))
	for i, rec := range records {
		cells := make([]map[string]any, len(rec))
		for j, field := range rec {
			if header && i == 0 {
				cells[j] = boldTableCell(field)
			} else {
				cells[j] = plainTableCell(field)
			}
		}
		rows[i] = cells
	}
	table := map[string]any{"type": "table", "rows": rows}
	att := []map[string]any{{"blocks": []map[string]any{table}, "fallback": "[table]"}}
	b, err := json.Marshal(att)
	if err != nil {
		return "", &output.Error{Err: "encode_error", Detail: err.Error(), Code: output.ExitGeneral}
	}
	return string(b), nil
}

// plainTableCell is a raw_text table cell.
func plainTableCell(s string) map[string]any {
	return map[string]any{"type": "raw_text", "text": s}
}

// boldTableCell is a rich_text table cell with bold text, for header rows.
func boldTableCell(s string) map[string]any {
	return map[string]any{"type": "rich_text", "elements": []map[string]any{
		{"type": "rich_text_section", "elements": []map[string]any{
			{"type": "text", "text": s, "style": map[string]any{"bold": true}},
		}},
	}}
}

// checkPrintPayloadFlags rejects --print-payload combinations that would
// silently do nothing: it needs --markdown (there is nothing to preview for
// JSON the caller already has), and write-only flags (scheduling, thread,
// files) have no effect on a preview that promises zero API calls.
func checkPrintPayloadFlags(markdown, writeOnlyFlags bool) error {
	if !markdown {
		return &output.Error{Err: "invalid_input", Detail: "--print-payload requires --markdown; it previews the Markdown conversion", Code: output.ExitGeneral}
	}
	if writeOnlyFlags {
		return &output.Error{Err: "invalid_input", Detail: "--print-payload creates nothing, so --at, --date-scheduled, --clear-schedule, --thread, --broadcast, --file, and --no-files cannot be combined with it", Code: output.ExitGeneral}
	}
	return nil
}

// printPayload emits the payload this invocation would submit as one JSONL
// row ({"blocks":[...]} plus "attachments" when present) and a _meta trailer.
func printPayload(cli *CLI, payload draftPayload) error {
	p := cli.NewPrinter()
	row := map[string]any{"blocks": json.RawMessage(payload.blocksOrEmpty())}
	if payload.hasAttachments {
		row["attachments"] = json.RawMessage(payload.attachments)
	}
	if err := p.PrintItem(row); err != nil {
		return err
	}
	return p.PrintMeta(output.Meta{})
}

// readPipedStdin returns everything piped on stdin, or nil when stdin is a
// terminal. In tests cli.in is set to a reader and is always read.
func readPipedStdin(cli *CLI) ([]byte, error) {
	if cli.in == nil {
		info, err := os.Stdin.Stat()
		if err != nil {
			return nil, &output.Error{Err: "stdin_error", Detail: err.Error(), Code: output.ExitGeneral}
		}
		if (info.Mode() & os.ModeCharDevice) != 0 {
			return nil, nil
		}
	}
	raw, err := io.ReadAll(cli.Stdin())
	if err != nil {
		return nil, &output.Error{Err: "stdin_error", Detail: err.Error(), Code: output.ExitGeneral}
	}
	return raw, nil
}

// readDraftPayload reads and shape-validates the stdin payload, if any. Returns
// an empty payload when stdin is a TTY or nothing is piped. Shape validation
// runs here; the renderable-content rule is applied by the caller (create
// requires content in what's provided; update may inherit it from the existing
// draft). With markdown set, stdin is Markdown and is converted to a bare
// blocks array first; the result goes through the same shape validation as
// caller-supplied JSON.
func readDraftPayload(cli *CLI, markdown bool, lookup func(string) (string, error)) (draftPayload, error) {
	raw, err := readPipedStdin(cli)
	if err != nil {
		return draftPayload{}, err
	}
	if strings.TrimSpace(string(raw)) == "" {
		return draftPayload{}, nil
	}
	if markdown {
		blocks, err := mdblocks.ConvertWithUserLookup(raw, lookup)
		if err != nil {
			var markdownErr *mdblocks.Error
			if !errors.As(err, &markdownErr) {
				return draftPayload{}, err
			}
			return draftPayload{}, &output.Error{
				Err:    "invalid_markdown",
				Detail: err.Error(),
				Hint:   markdownHint,
				Code:   output.ExitGeneral,
			}
		}
		raw = blocks
	}
	return parseDraftPayload(raw)
}

// markdownHint summarizes the Markdown subset for the invalid_markdown error.
const markdownHint = "Supported: paragraphs, headings (# ## ### become header blocks; no links or mentions inside), horizontal rules (--- becomes a divider block), bullet/ordered lists nested to 3 levels, **bold**, *italic*, ~~strike~~, `code`, fenced code, > quotes (may hold lists and code), [text](https://url), :emoji:, <@handle>, <@Uxxx>, <#Cxxx>, @here. Use IDs for user mentions with --print-payload."

// parseDraftPayload accepts either a bare blocks array or a {blocks,
// attachments} object and shape-validates whatever is present.
func parseDraftPayload(raw []byte) (draftPayload, error) {
	var p draftPayload
	switch firstJSONToken(raw) {
	case '[':
		p.blocks, p.hasBlocks = string(raw), true
	case '{':
		var obj struct {
			Blocks      *json.RawMessage `json:"blocks"`
			Attachments *json.RawMessage `json:"attachments"`
		}
		if err := json.Unmarshal(raw, &obj); err != nil {
			return p, &output.Error{Err: "invalid_blocks", Detail: "stdin is not valid JSON: " + err.Error(), Code: output.ExitGeneral}
		}
		// A literal JSON null for either field is treated as absent (preserve
		// on update), not as a value to send.
		if obj.Blocks != nil && string(*obj.Blocks) != "null" {
			p.blocks, p.hasBlocks = string(*obj.Blocks), true
		}
		if obj.Attachments != nil && string(*obj.Attachments) != "null" {
			p.attachments, p.hasAttachments = string(*obj.Attachments), true
		}
	default:
		return p, &output.Error{
			Err:    "invalid_blocks",
			Detail: "stdin must be a JSON array of blocks or an object with \"blocks\" and/or \"attachments\". Tables go in attachments (or use --table); prose goes in top-level rich_text blocks. To write Markdown instead, pass --markdown.",
			Hint:   skillHint,
			Code:   output.ExitGeneral,
		}
	}
	if p.hasBlocks {
		if _, err := validateBlockShapes([]byte(p.blocks)); err != nil {
			return p, err
		}
	}
	if p.hasAttachments {
		if _, err := validateAttachmentBlocks([]byte(p.attachments)); err != nil {
			return p, err
		}
	}
	return p, nil
}

// firstJSONToken returns the first non-whitespace byte of raw, or 0 if none.
func firstJSONToken(raw []byte) byte {
	for _, b := range raw {
		switch b {
		case ' ', '\t', '\r', '\n':
			continue
		default:
			return b
		}
	}
	return 0
}

// validateBlockShapes is the local gate for a draft's top-level blocks. It
// enforces:
//
//  1. Every top-level block is rich_text, header, or divider. Slack Desktop's
//     Drafts compose editor silently strips every other top-level block type
//     when the user opens the draft. A table belongs in an attachment (the
//     only place a draft preserves it); data_table isn't draftable anywhere.
//     A divider needs only its type (measured 2026-11-06,
//     docs/divider-blocks-plan.md); every other field passes through.
//
//  2. A header carries plain_text with non-empty text and, when present, an
//     integer level >= 1 - the shapes Slack stores (measured 2026-11-06,
//     docs/header-blocks-plan.md; level 0, mrkdwn, and empty text are
//     invalid_message server-side, so they fail here with a named fix).
//
//  3. A rich_text_section directly before a rich_text_list,
//     rich_text_preformatted, or rich_text_quote must terminate its element
//     stream with a text inline whose `text` ends with "\n", or the following
//     container absorbs it. The check spans adjacent rich_text blocks,
//     because Desktop flattens them before rendering, but a header between
//     them resets it: Desktop renders [section without "\n", header, list]
//     as paragraph, heading, bullet with no glue (inspected 2026-11-06).
//
// It returns whether renderable content is present - a non-empty rich_text,
// any header, or any divider - so the caller can apply the renderable-content rule (a
// draft needs that or a table attachment, else reconciliation tombstones it).
func validateBlockShapes(raw []byte) (hasBody bool, err error) {
	var arr []map[string]any
	if err := json.Unmarshal(raw, &arr); err != nil {
		return false, &output.Error{
			Err:    "invalid_blocks",
			Detail: "blocks is not a JSON array of objects: " + err.Error(),
			Code:   output.ExitGeneral,
		}
	}
	// Track the last recognized container type seen across the flattened
	// element stream. Desktop merges adjacent top-level rich_text blocks
	// before rendering, so absorption reaches across block boundaries.
	var prevElem string
	var prevBlock, prevIdx int
	var prevSection map[string]any
	for i, block := range arr {
		t, ok := block["type"].(string)
		if !ok || t == "" {
			return false, &output.Error{
				Err:    "invalid_blocks",
				Detail: fmt.Sprintf("blocks[%d] is missing a string \"type\" field", i),
				Code:   output.ExitGeneral,
			}
		}
		if t == "header" {
			if err := validateHeaderBlock(i, block); err != nil {
				return false, err
			}
			// A header-only draft survives reconciliation (measured 2026-11-06),
			// so a header counts as renderable content. It is also an
			// absorption boundary: Desktop renders [section without "\n",
			// header, list] as paragraph, heading, bullet with no glue
			// (inspected 2026-11-06), so the section-before-container state
			// resets here.
			hasBody = true
			prevElem, prevSection = "", nil
			continue
		}
		if t == "divider" {
			// The composer's horizontal rule: a bare {"type":"divider"}
			// between rich_text runs. A divider-only draft survives
			// reconciliation and consecutive dividers are stored as two
			// (measured 2026-11-06, docs/divider-blocks-plan.md), so it
			// counts as renderable content and needs no fields beyond type.
			// Whether Desktop treats it as an absorption boundary is pending
			// a Desktop check, so the section-before-container state carries
			// across it (the conservative reading).
			hasBody = true
			continue
		}
		if t != "rich_text" {
			// table/data_table feel supported as top-level blocks (drafts.create
			// returns ok and stores them) but the compose editor strips them on
			// open. The two diverge in attachments, verified end-to-end
			// 2026-05-29 (see docs/draft-messages.md): a `table` survives and
			// renders as an editable Table card, but a `data_table` (the
			// interactive variant) is still stripped and a data_table-only draft
			// is tombstoned - it is not draftable at all. Steer accordingly.
			if t == "data_table" {
				return false, &output.Error{
					Err:    "invalid_blocks",
					Detail: fmt.Sprintf("blocks[%d] is a data_table block. data_table is stripped from drafts and a data_table-only draft is tombstoned - it is not draftable, even in an attachment. Use a table block (in an attachment, or via --table) instead.", i),
					Hint:   skillHint,
					Code:   output.ExitGeneral,
				}
			}
			if t == "table" {
				return false, &output.Error{
					Err:    "invalid_blocks",
					Detail: fmt.Sprintf("blocks[%d] is a table block. A table in top-level blocks is stripped by Slack's draft compose editor. Put the table in an attachment instead - pipe {\"blocks\":[...],\"attachments\":[{\"blocks\":[<table>]}]} - or use --table to build one from CSV/TSV.", i),
					Hint:   skillHint,
					Code:   output.ExitGeneral,
				}
			}
			return false, &output.Error{
				Err:    "invalid_blocks",
				Detail: fmt.Sprintf("blocks[%d] is %q; drafts must contain only rich_text, header, and divider top-level blocks. Slack Desktop's Drafts compose editor strips every other block type when the user opens the draft.", i, t),
				Hint:   skillHint,
				Code:   output.ExitGeneral,
			}
		}
		elems, _ := block["elements"].([]any)
		if len(elems) > 0 {
			hasBody = true
		}
		for j, elem := range elems {
			em, ok := elem.(map[string]any)
			if !ok {
				continue
			}
			et, _ := em["type"].(string)
			if et == "" {
				continue
			}
			if absorbingContainerType(et) && prevElem == "rich_text_section" && !sectionEndsWithNewline(prevSection) {
				return false, &output.Error{
					Err:    "invalid_blocks",
					Detail: fmt.Sprintf("blocks[%d].elements[%d] is a %s directly after the rich_text_section at blocks[%d].elements[%d]; Slack absorbs the section into the following container (heading glues onto the first bullet / merges into the code block / glues into the quote) unless the section's element stream ends with a text inline whose text ends with \"\\n\". Append {\"type\":\"text\",\"text\":\"\\n\"} (or extend the existing trailing text element with \"\\n\") to the section's elements.", i, j, et, prevBlock, prevIdx),
					Hint:   skillHint,
					Code:   output.ExitGeneral,
				}
			}
			if et == "rich_text_section" {
				prevSection = em
			} else {
				prevSection = nil
			}
			prevElem, prevBlock, prevIdx = et, i, j
		}
	}
	return hasBody, nil
}

// validateHeaderBlock checks one top-level header block against the shape
// the composer stores: text is a plain_text object with non-empty text, and
// level, when present, is an integer >= 1. There is no upper bound: the
// composer emits 1..3 and the API stores 4, which Desktop renders as the
// small (level 3) heading (inspected 2026-11-06).
// emoji and block_id pass through untouched.
func validateHeaderBlock(i int, block map[string]any) error {
	reject := func(detail string) error {
		return &output.Error{
			Err:    "invalid_blocks",
			Detail: fmt.Sprintf("blocks[%d] is a header block %s", i, detail),
			Hint:   skillHint,
			Code:   output.ExitGeneral,
		}
	}
	text, ok := block["text"].(map[string]any)
	if !ok {
		return reject(`without a "text" object; a header needs {"type":"plain_text","text":"..."}.`)
	}
	if tt, _ := text["type"].(string); tt != "plain_text" {
		return reject(fmt.Sprintf(`whose text.type is %q; Slack accepts only "plain_text" in a header (mrkdwn is invalid_message).`, tt))
	}
	if s, ok := text["text"].(string); !ok || s == "" {
		return reject("with empty text.text; Slack rejects an empty heading (invalid_message). Give it text or drop the block.")
	}
	if lvl, present := block["level"]; present {
		f, ok := lvl.(float64)
		if !ok || f != math.Trunc(f) || f < 1 {
			return reject(fmt.Sprintf("with level %v; level must be an integer >= 1 (the composer uses 1, 2, and 3 for big, medium, and small).", lvl))
		}
	}
	return nil
}

// validateAttachmentBlocks shape-checks CALLER-SUPPLIED attachments. Each
// attachment's blocks must be a `table` - the only block type that survives a
// draft round-trip in attachments (verified end-to-end 2026-05-29). A
// `data_table` (the interactive variant) is rejected: the compose editor
// strips it and a data_table-only draft is tombstoned, so it is not draftable.
// Other attachment shapes Slack itself round-trips are NOT validated here; this
// gate only constrains what the caller hands us. Returns whether a table is
// present for the renderable-content rule.
func validateAttachmentBlocks(raw []byte) (hasTable bool, err error) {
	var arr []struct {
		Blocks []map[string]any `json:"blocks"`
	}
	if err := json.Unmarshal(raw, &arr); err != nil {
		return false, &output.Error{
			Err:    "invalid_blocks",
			Detail: "attachments is not a JSON array of objects: " + err.Error(),
			Code:   output.ExitGeneral,
		}
	}
	for i, att := range arr {
		if len(att.Blocks) == 0 {
			return false, &output.Error{
				Err:    "invalid_blocks",
				Detail: fmt.Sprintf("attachments[%d] has no blocks; a draft attachment must hold a table block. Put prose in top-level rich_text blocks; only a table belongs in the attachment.", i),
				Hint:   skillHint,
				Code:   output.ExitGeneral,
			}
		}
		for j, block := range att.Blocks {
			t, _ := block["type"].(string)
			if t == "data_table" {
				return false, &output.Error{
					Err:    "invalid_blocks",
					Detail: fmt.Sprintf("attachments[%d].blocks[%d] is a data_table; data_table is not draftable - the compose editor strips it and a data_table-only draft is tombstoned. Use a table block instead.", i, j),
					Hint:   skillHint,
					Code:   output.ExitGeneral,
				}
			}
			if t != "table" {
				return false, &output.Error{
					Err:    "invalid_blocks",
					Detail: fmt.Sprintf("attachments[%d].blocks[%d] is %q; draft attachments support only table blocks. Put prose in top-level rich_text blocks; only a table belongs in the attachment.", i, j, t),
					Hint:   skillHint,
					Code:   output.ExitGeneral,
				}
			}
			hasTable = true
		}
	}
	return hasTable, nil
}

// attachmentsContainTable reports whether an attachments array carries a
// `table` block - the only attachment content that renders in a draft. Unlike
// validateAttachmentBlocks it rejects nothing; it detects renderable content in
// EXISTING attachments (round-tripped verbatim rather than re-validated). A
// data_table does NOT count: it is stripped/tombstoned, so it is not renderable.
func attachmentsContainTable(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	var arr []struct {
		Blocks []map[string]any `json:"blocks"`
	}
	if json.Unmarshal(raw, &arr) != nil {
		return false
	}
	for _, att := range arr {
		for _, block := range att.Blocks {
			if t, _ := block["type"].(string); t == "table" {
				return true
			}
		}
	}
	return false
}

// absorbingContainerType reports whether a rich_text element type
// absorbs a preceding rich_text_section's content when that section
// does not terminate with a newline. Confirmed by reproduction against
// Slack's drafts.create + compose editor: list, preformatted, and
// quote all exhibit the behavior.
func absorbingContainerType(t string) bool {
	switch t {
	case "rich_text_list", "rich_text_preformatted", "rich_text_quote":
		return true
	}
	return false
}

// sectionEndsWithNewline reports whether the given rich_text_section's
// element stream terminates with a text inline whose `text` ends with
// "\n". Trailing empty text inlines are ignored. Non-text trailing
// inlines (link, emoji, user, channel, broadcast) do not satisfy the
// rule by themselves - callers must append a final text inline ending
// in "\n".
func sectionEndsWithNewline(section map[string]any) bool {
	if section == nil {
		return false
	}
	elems, _ := section["elements"].([]any)
	for i := len(elems) - 1; i >= 0; i-- {
		em, ok := elems[i].(map[string]any)
		if !ok {
			return false
		}
		if t, _ := em["type"].(string); t != "text" {
			return false
		}
		text, _ := em["text"].(string)
		if text == "" {
			continue
		}
		return strings.HasSuffix(text, "\n")
	}
	return false
}

// parseScheduledTime parses a date string into Unix seconds.
// Accepts RFC 3339, "YYYY-MM-DDTHH:MM:SS", or "YYYY-MM-DD".
func parseScheduledTime(s string) (int64, error) {
	for _, layout := range []string{
		time.RFC3339,
		"2006-01-02T15:04:05",
		"2006-01-02",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.Unix(), nil
		}
	}
	return 0, fmt.Errorf("unparseable time: %s", s)
}

// formatDraft is the row for one draft. file_ids is always an array, empty
// when the draft has no files. files is present only when the response the
// draft came from carried file objects for those ids.
func formatDraft(d draftData) map[string]any {
	fileIDs := d.FileIDs
	if fileIDs == nil {
		fileIDs = []string{}
	}
	m := map[string]any{
		"file_ids":         fileIDs,
		"id":               d.ID,
		"client_msg_id":    d.ClientMsgID,
		"destinations":     d.Destinations,
		"date_created":     d.DateCreated,
		"date_created_iso": time.Unix(d.DateCreated, 0).UTC().Format(time.RFC3339),
		"date_scheduled":   d.DateScheduled,
		"last_updated_ts":  d.LastUpdatedTS,
		"blocks":           d.Blocks,
	}
	if len(d.Attachments) > 0 {
		m["attachments"] = d.Attachments
	}
	if len(d.files) > 0 {
		m["files"] = d.files
	}
	// State flags are emitted only when Slack sent them.
	for key, v := range map[string]*bool{
		"is_sent":          d.IsSent,
		"is_deleted":       d.IsDeleted,
		"is_from_composer": d.IsFromComposer,
	} {
		if v != nil {
			m[key] = *v
		}
	}
	if d.DateScheduled > 0 {
		m["date_scheduled_iso"] = time.Unix(d.DateScheduled, 0).UTC().Format(time.RFC3339)
	}
	return m
}
