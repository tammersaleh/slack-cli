# Draft Markdown handle mentions

`draft create --markdown` and `draft update --markdown` currently reject symbolic mentions.  Bare `@word` has no reliable boundary for a handle or a display name.  The angle form gives the handle an explicit boundary.

## Decisions

- Accept `<@handle>` for an exact, case-insensitive match on Slack's user `name` field.  Allow ASCII letters, digits, `.`, `_`, and `-`.  Reuse the resolver's active-account preference and ambiguity error within the handle tier.  This syntax names a person even if a user group shares the handle.
- Keep bare `@word` rejected and point to `<@handle>`.  Preserve ID mentions, broadcasts, and literal code and escapes.  Reject symbolic mentions in headings and link labels before looking them up.
- Use the draft's session resolver through an optional converter callback.  Keep preview offline and require `<@Uxxx>` or `<@Wxxx>` in preview.  Classify lookup failures with the existing user resolver errors before any draft write.
- Cached org and workspace snapshots contained only handles within the grammar.  The snapshots differed in directory membership and in a few handles for shared user IDs.  This keeps session routing explicit.  The snapshots do not establish current directory parity.  No user-group snapshot was available for a collision check.

## Steps

- [x] Read the spec and existing resolver and converter design.
- [x] Reproduce the rejection with `draft create --markdown --print-payload` and bare `@alice`.
- [x] Confirm new command tests fail on the old converter for accepted handles, typed lookup errors, and malformed syntax.
- [x] Implement conversion and command wiring.  Update SPEC, help, and skill guidance.
- [x] Pass targeted tests for create, update, session routing, resolver failures, preview, and paragraph, list, quote, and heading handling.
- [x] Pass `mise run test`, `mise run lint`, and `gopls` diagnostics offline.  Verify that the built CLI previews an ID mention and rejects a handle mention in preview.
