# Changelog

All notable changes to Mammoth Mail are documented here. This project follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and
[Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- **Custom From names (opt-in per inbox).** An inbox can allow senders to
  supply a per-message From display name: the inbox settings dialog gains an
  **Allow custom From name** checkbox under Display name, and
  `PATCH /v1/inboxes/{id}` accepts `allow_custom_from_name`. When on, the
  send, reply, forward and draft endpoints accept `from_name`, and SMTP
  submissions keep the display name already present in their From header.
  When off (the default), a supplied name is ignored and the alias or inbox
  display name is used, exactly as before. A name used while the flag is on
  is capped at 128 characters with no control characters.

- **SMTP submission.** Connect applications over port 587 without managing
  certificates on trusted private networks. Authentication is always required,
  with a dedicated inbox-scoped Owner or Assistant credential. STARTTLS is
  available for encrypted connections and should be required on public or
  untrusted networks. The compact Clients table lets admins use the gear menu
  to see the inbox, update the role, or rotate the password.
- **Send allow list.** An inbox's **Allow list** tab now has a **Sending**
  section next to **Receiving**. When it is on, every message sent from the
  inbox (web UI, API keys and connectors) may only go to listed addresses or
  domain patterns; the inbox's own addresses and aliases always count. A send
  to an unlisted address returns 403 `recipient_not_allowed` and names the
  unlisted addresses. The list is Admin-only. Compose warns about unlisted
  recipients before Send. New `PATCH /v1/inboxes/{id}` fields include
  `allowed_recipients` and `recipient_restricted`.
  The **Add inbox** dialog's **Allow list** tab carries the same **Sending**
  section, so a new inbox can start fenced in. Opening the tab only moves the
  cursor to an open list; the restriction switches change only when clicked.
- **Opt-in telemetry and in-app feedback (QuollCall).** The system administrator
  can choose to share limited installation-wide statistics (configuration
  counts, send/sync counters and error categories, never content) from a
  first-run banner or the new **Settings → Privacy & Telemetry** tab. The tab
  shows a live preview of the payload. Telemetry is off until enabled.
  `DO_NOT_TRACK=1` forces it off, and consent is asked again if the scope
  expands. The Feedback dialog keeps its email and GitHub links and adds a
  **Submit feedback** form relayed through the server. New optional setting:
  `TELEMETRY_DEPLOYMENT` (the image sets `docker`).
  See docs/TELEMETRY.md. The feedback form includes basic technical
  information by default; users can untick the box to exclude it.
- Shortened the telemetry report disclosure for easier reading.
- Removed the confirmation toast when telemetry is disabled.
- **Two telemetry consent modes.** The banner and the Privacy & Telemetry tab
  now offer **Count my install** (a random install ID, app version and basic
  platform details; no metrics or error counts) or **Share usage metadata** (the
  existing full set), with **Don't share data** as a text link. Existing consent keeps its
  current behaviour. Consent level 1 means install count only; level 2 means usage metadata.

- **Default Reply-To per inbox.** The Identity tab of inbox settings and
  `PATCH /v1/inboxes/{id}` (`reply_to`) set a Reply-To that persists: any send,
  reply, forward or new draft that names none of its own gets it, and the compose
  form shows it. A message's own Reply-To replaces it. Drafts take the default
  when saved, so what an approver sees is what is sent. Migration 007 adds the
  inbox column.

- **Per-message Reply-To.** Send, reply, forward and drafts accept an optional
  `reply_to` (one address or a list of up to 5), and the compose form has a
  Reply-To field. Replies then go to that address instead of the From address.
  Reply-To is not an authenticated identity, so it needs no alias or DNS setup
  and does not affect deliverability. It is written into the stored MIME, so
  every retry and every connector carries it, and it is covered by the DKIM
  signature on Direct MX sends. On drafts it appears on the approval review and
  approval email and is part of the approval fingerprint; drafts already
  pending approval keep their fingerprint. Migration 006 adds the draft column.

- **A mailbox that keeps failing is no longer retried at full cadence.** After a
  failed automatic detection pass the next attempt waits for the inbox's own
  quick-poll interval, doubling per consecutive failure up to ten minutes, with a
  stable per-inbox jitter so a fleet that broke together does not retry together.
  One successful pass restores the configured cadence, and a manual sync still
  runs immediately, so a flaky provider is not hammered and a recovered one is not
  left idle.

- **A mailbox whose watch connection keeps dropping reconnects on a backoff.**
  When an IMAP watch session fails, or a provider accepts the session and tears
  it down again straight away, the inbox is no longer re-dialled every five
  seconds. The wait doubles per consecutive failure up to ten minutes, with the
  same stable per-inbox jitter the detection backoff uses, so a provider outage
  does not turn into a reconnect storm and does not put every affected mailbox on
  the same tick. A session that stays up for a minute counts as a recovery and
  restores the five-second first rung, and the ladder is process-local, so a
  restart tries every mailbox at once.

- **A slow page now names itself in the log.** Any non-streaming request that
  takes longer than 400 ms is logged at INFO on the ordinary process log with its
  method, path, status and duration, so an intermittently slow view can be
  attributed without a profiler and without enabling a debug level. SSE streams
  and long polls are excluded: their duration is the client's, not the server's.
  Only the path is recorded, never the query string.

### Fixed

- **The Tusk MX setup wizard no longer waits on a receiver before it saves.**
  The receivers step used to disable **Next** until a receiver went ready,
  leaving **Cancel** as the only way out of a dialog whose receiving config had
  already been saved; and a later attempt to hold back **Finish** produced the
  same dead end one step further on. No control in the wizard is gated on
  readiness now: **Next** advances, **Finish** stores the chosen enforcement and
  closes, and the saved status view reports the receiver's own verdict (`Key
  unavailable`, `Domain not authorized` with the TXT record to publish). See
  D174. (`internal/httpapp/assets/app.js`.)

- **Startup configuration fails fast on explicitly invalid values.** Boolean
  and integer environment variables (core, MX edge and the standalone
  receiver) that are set but unparseable now stop startup with an error naming
  the variable and its supplied value, instead of silently falling back to a
  default the operator did not intend (for example a mistyped
  `ALLOW_PRIVATE_OUTBOUND=false` previously left the SSRF guard off).
  Unset or empty variables keep their defaults unchanged. Negative session
  TTLs, rate limits, quota and timeouts are refused; an explicit 0 keeps its
  established meaning (throttle/quota/timeout disabled) and now logs a startup
  warning. `FORCE_HTTPS=true` without `TRUSTED_PROXIES` is refused at startup
  (it previously redirect-looped behind a TLS-terminating proxy).

- **SMTP submission TLS requirement and timeout overflow.**
  `SMTP_SUBMISSION_REQUIRE_TLS` now uses the same strict boolean parser, so
  `yes`/`1` really do require TLS, an invalid spelling fails startup naming
  the variable, and unset/empty keeps optional TLS. Duration-backed
  timeout values in the core, MX edge and standalone receiver are
  range-checked on the raw integer before conversion, so an absurd value
  that would wrap a `time.Duration` into a small positive timeout is
  refused instead of silently taking effect.

- **The Postmark webhook memory cap follows `MAX_MESSAGE_BYTES`.** The inbound
  JSON body cap is now 4x the configured message cap instead of a fixed
  120MB, so lowering the message cap also lowers the per-request memory
  bound. Identical at the 30MB default.

- **The OpenClaw plugin refuses plaintext transport to a remote host.** The
  Mammoth Mail base URL must be `https://` unless the host is literal loopback
  (`127.0.0.1`, `::1` or `localhost`), so the relay bearer, inbound mail events
  and outbound replies can no longer be downgraded to `ws://`. Setup URLs,
  setup codes, config promotion and named accounts all pass the same check.
  Published as `@mammothmail/openclaw` 0.1.1.

- **OpenClaw plugin documentation rewritten.** The packaged plugin
  README and the connector guide's OpenClaw section now separate a short
  Quickstart from Advanced configuration, describe the plugin as beta, and
  state the HTTPS base-URL rule and the inbox/OpenClaw sender-gate model.
  The Add Client dialog carries the same beta wording and HTTPS rule, and
  plugin version numbers are no longer stated in the UI or docs (the
  development-route tarball is matched by glob), so they cannot drift from
  the published package. Docs and copy only; no behaviour change.

- **ClawHub install command corrected.** The printed install command
  (connector guide, plugin README and the Add Client finish screen) now
  includes `--accept-capabilities`, which current OpenClaw builds require
  for non-interactive plugin installs; without it the documented command
  was refused. Docs and copy only.

- **OpenClaw setup failures now show their reason.** A refused one-time
  setup code (invalid, expired or already used) previously surfaced only
  OpenClaw's generic CLI failure; the plugin now reports the redemption
  failure — including an unreachable server — through the setup validation
  path the CLI displays.

- **Recipient validation at submission documented.** Sends are not refused
  at submission for an address on an operated domain that has no local
  inbox: delivery follows the domain's sending connector, so split-hosted
  domains deliver such mail externally and other domains bounce at the
  provider or MX. Documented in the connector guide and the mailbox
  behaviour notes. Docs only; no behaviour change.

- Sends through connected Gmail refuse Bcc explicitly. If a queued message
  containing Bcc resolves to Gmail at delivery time, it fails before contacting
  the provider.
- Inbox settings PATCH requests roll back all changes if any field fails.
- The web draft editor preserves a stored custom From name when the sender
  address stays the same and resolves the display name when switching aliases.
- The source Compose example leaves the SMTP submission port unpublished on
  the host by default. Apps on the Docker network can still connect on port 587.
- Select all works after a live mailbox refresh, and an in-flight refresh
  preserves a selection made while it was loading.
- Assistant SMTP submissions retain the custom From name on drafts when the
  inbox allows custom names.
- **The Add client role matrix keeps every column on screen.** A long inbox
  address, or a domain on the catch-all-sending inbox, could push the
  None/Read/Assistant/Owner controls past the right edge of the dialog, leaving
  them unreachable. The address now shrinks and wraps while the Domain send and
  role controls keep their width, and the catch-all icon sits after the address
  regardless of how the cell is laid out. Standalone-inbox rows also show their
  address again: the cell is rendered empty and filled from a data attribute,
  because the address is not valid text in a template action.

- **Mobile inbox layout.** The dashboard shows one compact row per inbox and
  moves connector creation and inbox deletion into inbox settings. The mailbox
  view puts Compose and a collapsible folder picker above the messages.

- **Inbox Save includes the alias being edited.** A complete alias is saved
  with the inbox settings. An incomplete alias brings you back to the Alias
  tab to finish or cancel it.

- **Feedback can be sent again.** The thank-you screen appears once per
  successful send. Reopening Feedback brings up a fresh form.

- **Adding a second OpenClaw connector preserves the first.** Existing default
  connector credentials now move with the default account during promotion.

- **OpenClaw named accounts now validate.** The plugin manifest accepts the
  account-scoped config written by `openclaw channels add --account`, while
  requiring credentials for each named account and for any configured default
  account.

- **Dependency security bumps.** The OpenClaw plugin's runtime tree now resolves
  `minimatch` 11.x (clearing the minimatch DoS advisory) and `undici` 8.x (clearing
  the undici TLS and DoS advisories for the runtime tree). The plugin pins move to
  `ws` 8.23.0, `openclaw` 2026.11.6 and `@types/node` ^26.6.6. The Go modules move
  to `go-imap/v2` beta.9, `go-smtp` v0.26.0, `x/crypto` v0.59.0, `x/net` v0.63.0
  and `x/sys` v0.50.0. The plugin's `@hono/node-server` resolves to 2.1.11
  (clearing the static-path middleware bypass advisory), and npm is pinned to
  12.2.3 so its bundled `undici` resolves to 6.29.1. Only npm's dev-only
  bundled `minimatch` 10.2.5 remains, since npm overrides do not reach it; that
  copy's Dependabot alert is dismissed as an accepted risk (`D163`).

- **Editing a placed draft is safer.** Saving a draft that lives in a connected
  mailbox now needs Assistant or Owner access (read access is no longer enough),
  keeps its Bcc recipients, and refuses to overwrite a copy that changed in the
  operator's own client: the change check reads the provider's live revision
  (Graph changeKey, Gmail draft message id, IMAP UID plus content hash) instead of
  the cached index, and a save with no marker is refused. An edited body no longer
  leaves the old HTML alternative behind, the editor hides file uploads it cannot
  honour, and the Outlook save check compares recipient addresses rather than
  counts. An Outlook save is also conditional on the entity tag it read
  (`If-Match`), so Graph itself refuses it if the draft moved mid-save, and a
  successful save refreshes the cached row immediately.

- **The Settings tab rail now centres its labels.** The rail rule set
  `display:flex` without `align-items`, which happened to look right in the inbox
  dialogs because their tabs are `<button>`s and inherit `align-items:center` from
  the global button rule. The Settings dialog's tabs link to real URLs (`/account`,
  `/account?tab=account`, `/admin`), so they are `<a>`s, and their labels sat at
  the top of the 34 px highlight instead of centred in it. The rail rule now sets
  `align-items:center` itself, and the stylesheet test pins it. No markup, route
  or API change.

- **A handler that writes a second status is now named by its route, not by the
  request-timing wrapper.** The wrapper forwarded every `WriteHeader` call to the
  server, so a handler that wrote a status after the response was already
  committed produced net/http's "superfluous response.WriteHeader call" line
  naming `timingWriter` rather than the handler at fault. The wrapper now keeps
  the first status and drops the rest, exactly as net/http already did, and
  records the dropped call at INFO with the request's route so the handler that
  writes twice can be found from `docker logs`. No response changes.

- **A dropped remote connection is no longer reported as an opaque internal
  error.** A provider that closes the socket mid-command returns `EOF`, which is
  not a `*net.OpError`, so it fell through to `internal` and the raw Go text
  (`unexpected EOF`) was written into the action queue while the outcome was
  treated as undetermined-but-never-retryable. It is now classified as an
  unavailable connection ("remote connection is closed", retryable), which is
  what it is: an uncertain Empty Trash purge carrying an exact locator can then
  be verified by the reconciler instead of sitting failed forever.

- **Clear all in the queue now dismisses, instead of hiding rows until the next
  page load.** The control only set a flag in memory, so the rows it removed came
  straight back on any navigation — plus whatever the next action added — and
  since a failed row never expires, they could not be removed at all. Clear all
  now sends the same dismissal the per-row Dismiss sends for each flagged row
  (the ones no server-side reconciliation can settle) and re-reads the queue, so
  the clearing survives a reload. A stopped metadata sync still has no dismiss
  path and stays hidden in the tab only.

- **A failed or uncertain action now leaves a line in the container log.** The
  queue kept the reason in its row only, so "why is this still queued?" could not
  be answered from `docker logs` at all. Every settlement that is not `done` or
  `pending` logs one WARN naming the action, inbox, kind, state and reason.

- **The first page load after a restart no longer re-reads the whole mailbox to
  count unread badges.** The dashboard's unread counts walked every row of each
  standalone inbox's remote index and of `messages`, and because no index carried
  `is_read` every candidate row cost a table page read. Warm, that was harmless;
  cold — which is every first render after the process starts, because nothing
  else scans those ranges — it took seconds, which is why only the first login
  after a restart was slow. Two partial `is_read=0` indexes now answer both counts
  from an unread-only index range. The dashboard also stopped summing `messages`
  to rebuild a Size column it already had from each inbox's maintained usage
  counter.

- **Slow-request log lines no longer carry credentials in the path.** The line now
  records the matched route pattern (`/invite/{token}`) instead of the concrete
  path, so an invitation token can never reach the log; an unmatched request is
  logged as `unmatched`. The field is `route=` rather than `path=`.
- **An uncertain Empty Trash on a Microsoft mailbox no longer sticks on
  "Verifying…".** Only IMAP purges with a frozen UID can be verified by the server,
  so any other uncertain purge, and the Empty Trash that waits on it, shows
  "Check provider" with Dismiss as before.
- **A watch session that ran for a minute resets the reconnect ladder even if it
  then errors.** Previously a healthy session that later lost its network counted
  as another consecutive failure.

- **A label view no longer reads every matching message just to count them.** The
  "select all N" total on a standalone inbox's label page counted by listing the
  whole filtered set — every row decoded and sorted — so the cost of opening a
  label grew with the mailbox. The total is now a `count(*)` over the same
  predicate, without the read, the sort or the decode.

- **A draft placed in a connected mailbox's Drafts folder now shows up in the
  local Drafts view at once.** The confirmed handoff writes the placed draft into
  the cached remote index from the append's own UID and UIDVALIDITY, and the
  standalone Drafts page lists those rows read-only above the local drafts, with
  the sidebar badge and live snapshot counting them. The folder pull that follows
  a confirmed write also moved off the whole-inbox reconcile pool onto its own
  single-slot lane, so a placed draft no longer waits behind a reconcile that can
  hold a slot for minutes, and a request to send wakes the outbox instead of
  waiting for its next tick.

- **Uncertain Empty Trash purges now verify themselves.** A purge whose reply was
  lost used to wait for a person to check the provider. The action worker now
  looks up the child's frozen UID and UIDVALIDITY on the server: an absent
  message settles the purge, a still-present one is purged again by that exact
  UID, and an unreachable provider, changed UIDVALIDITY or changed Trash mapping
  decides nothing. The parent finishes once no child is uncertain. An IMAP
  `FETCH` that fails is no longer reported as "message not found".
- **The action queue is quieter.** Empty Trash purge children no longer get rows
  of their own (the parent's progress covers them), an uncertain Empty Trash
  reads "Verifying…" instead of "Check provider", and raw provider or database
  error text sits behind a collapsed Details control.

- **A confirmed IMAP move no longer fails when sync already indexed the
  destination.** The local half of a move coalesced onto the destination row and
  failed with `UNIQUE constraint failed: inbox_remote_messages…` although the
  server move had succeeded. It now keeps the moved message's id, merges both
  rows' labels and keeps storage accounting exact.

- **An approval request on an inbox with no outbound provider now reports
  `failed`.** A standalone inbox in `local_approval` mode with an approver but no
  SMTP binding left `notification_status` at `queued` indefinitely, with no
  `draft.notification_failed` event. The first delivery attempt now marks the
  notification failed and emits the event, as `docs/API.md` describes; cancel and
  resend once a provider is configured.

- **Mapping a special folder role no longer fails when the folder already
  exists.** `POST /v1/inboxes/{id}/remote/roles/{role}` with `create` issued
  `CREATE` for a folder the server already had and returned `503` on servers that
  answer with a bare `NO`. It now treats an existing folder as success. When the
  folder exists but lies outside the inbox's sync scope (a top-level folder on a
  server without `NAMESPACE`), the response is a `400` that names the scope
  instead of a generic failure.

- **A single-core MX session test no longer fails on a busy CI runner.** The test
  resolved recipients against a fixed five-second budget while retrying blind. The
  receiver only publishes a single-core binding once the core's hello has been
  read, so on a loaded runner the first resolutions ran inside that window and
  came back `no_binding`, which is indistinguishable from a real routing failure:
  the test failed on an unrelated pull request with no results at all. It now
  waits for the receiver to report an admitted session before resolving, allows a
  CI-appropriate deadline, and reports the receiver's own connection count on
  failure so a future timeout names the cause.

- **A mailbox that has been failing for a long time is still retried off its own
  schedule.** Once the remote-sync backoff reached its ten-minute ceiling the
  delay was returned before the per-inbox jitter was applied, so every
  long-failing mailbox retried at exactly the same instant even though the
  shorter rungs were staggered. The cap is now a clamp the jitter runs through,
  so a fleet that broke together stays spread out at the ceiling too; the wait
  is the cap minus up to 20%, never above it.

- **The browser tab icon no longer sits on a white tile.** The favicons and the
  ICO carried the white background flattened into their pixels (a palette PNG
  with every `tRNS` entry opaque), so the mammoth showed as a white chip on a
  dark tab strip. They are regenerated from the transparent artwork with real
  alpha and framed tighter, so the mark reads at 16 px, and the icon links
  carry the build's asset version so a browser's favicon cache cannot keep
  serving the old tile. The touch icon stays opaque, as iOS requires.

- **The reader names system folders in sentence case.** The move chooser, the
  sidebar and the "Moved to …" notice show Inbox, Sent, Spam, Trash and the
  other system folders in our own wording, so an IMAP `INBOX` or an Outlook
  `Deleted Items` is no longer shown as the provider wrote it. A folder the
  account renamed, and every custom folder, keeps its own name. A Microsoft
  mailbox no longer lists an invented Archive destination: Graph answers the
  well-known name `archive` with an unrelated folder.
- **A message mutation answers with its result when it settles quickly.** A move,
  delete, label change, read/spam change, restore, purge or seen call now waits
  up to five seconds for its own action and returns the settled body (the
  message, `204`, or `{id,seen}`). A provider slower than that still returns
  `202` with the durable action and its `Location`, and `?wait=true` keeps its
  30-second bound, so a 23-second IMAP move no longer looks like a failed write
  to a client that reads straight back. The web UI stays asynchronous.
- **Re-issuing a move does not queue it twice.** While an identical move is
  pending or running, submitting it again returns the queued action instead of a
  second one that would apply the move again.
- **Deleting a folder that is already gone at the provider finishes locally.**
  A provider answering "no such folder" (a retry after the first delete landed,
  or an answer lost to a timeout) now prunes the cached row and reports success,
  so the folder disappears from `GET /folders` and its parent stops refusing
  deletion with `409`.
- **A confirmed folder delete always updates the local index.** The prune and the
  folder-tree mirror run on their own bounded context, so a client that gave up
  or a gateway that timed out cannot leave a deleted folder cached. A folder
  mutation with an unresolved provider outcome queues a reconcile instead of
  waiting for an operator refresh.
- **The Sent-placement backfill covers every inbox kind.** Migration `003` filed
  completed sends into the Sent folder only for domain inboxes; it now applies to
  a connected inbox's own Sent folder too, matching the placement every new send
  records. The statement changes data only, so the schema hash is unchanged.
- **The running build is reported.** `/healthz`, `/v1/health`, `/health` and
  `/.well-known/mailmoose` carry a `build` value (the commit passed as
  `MAILMOOSE_BUILD`, otherwise the build timestamp), so a deployed instance can
  be identified without shell access.
- **A folder keeps its id when it is renamed, or when a folder above it is
  renamed.** Renaming a parent used to re-mint the `fld_...` id of every folder
  beneath it, so a client holding a child id then got `404 folder not found`.
  The renamed folder and its whole subtree now keep their ids (only `path` and
  `parent_path` change), for every inbox kind: a domain inbox, Gmail, Outlook,
  IMAP and One. A Gmail label id and an Outlook folder entry id survive a rename
  at the provider, so they are reused rather than replaced; an IMAP rename
  carries its subtree in the local index first, since an IMAP mailbox has no
  stable folder identity. The rename response still returns only the renamed
  folder, so re-read `GET /v1/inboxes/{id}/folders` for descendant paths.

- **A domain inbox's folders report their real message counts.** The folder
  list only ever filled `message_count` and `unread_count` from the connected
  inbox's remote index, which holds nothing for a local mailbox, so every
  folder of a domain inbox reported `0` while its listing returned rows. Each
  role is now counted with the same membership rule the listing applies (Spam
  is spam-classified mail, Trash is trashed mail, Sent is completed outbound
  mail, and Inbox includes the unfiled bucket), so a count is the size of the
  view a client gets from `folder=<id>`.
- **An IMAP custom folder can be renamed.** A rename proposes a name that
  exists nowhere yet, and the scope check only admitted existing folders, so
  every rename — top-level or nested — answered `400` with "renamed folder
  would leave the mailbox scope". Rename now admits a new name by the same rule
  creation uses.
- **Creating a nested folder no longer hides its parent.** A folder create
  mirrored only the new path, and the folder reconcile replaces the remote set,
  so the empty parent (and every sibling) was pruned from the tree and could no
  longer be addressed. A create and a rename now re-read the discovered tree
  and reconcile it whole, so a parent survives its child and a rename carries
  its children.
- **A move to Trash lands without two extra IMAP round-trips.** The move
  re-selected the destination for a `UIDVALIDITY` the last sync already
  recorded, then opened a second connection to refresh the header of the
  message it had just written. Both are skipped: the cached tree supplies the
  destination validity (with a live `SELECT` only as fallback) and the moved
  message is reported from the move's own write.
- **An Outlook category can be renamed and deleted.** Both were refused with
  `409 unsupported_operation`, attributed to the provider, although Graph
  supports `PATCH` and `DELETE` on a master category. Both operations are now
  applied on the provider, addressed by Graph's category id, and the local
  catalogue follows; `rename_labels` and `delete_labels` are true for an
  Outlook inbox.
- **The legacy `folder=<path>` form finds the same mail as the id form.** A
  path selector (`folder=Spam`) was only resolved from a folder's stable
  `fld_…` id, so on a domain inbox it kept an exact-placement filter the
  classification never populates and answered 0 rows while `folder=<Spam id>`
  listed the mail. Folder selectors now resolve a legacy path to the same
  folder row on the inbox-scoped, account-wide, search, thread and Folder-tab
  reads, then apply the same membership rule; on an account-wide query without
  `inbox=` the path resolves only when one inbox uniquely holds it, while a
  path several inboxes share keeps its compatibility behaviour (connected
  inboxes narrowed by path).
- **The Spam folder lists its mail on a domain inbox.** `folder=<Spam id>`
  selected the folder by exact `mailbox_id` placement, but marking a message
  Spam records `is_spam` without filing it, so the folder looked empty while
  `spam=true` found the same message. The Spam folder now uses the Spam role's
  membership rule (spam-classified mail) on the API and in the reader's Folder
  tab, so the folder and the role selector agree.
- **The domain Sent folder lists its mail again.** `folder=<Sent id>` on a
  domain inbox returned an empty list for sends completed before explicit
  filing, because the folder filter matched the exact `mailbox_id` placement
  that those rows never had while every projection (including the listing the
  rows came from) still counts them as Sent by the role rule. All folder-scoped
  domain reads now select Sent by its membership rule — completed outbound mail
  in the inbox — through one shared mapping the account-wide, inbox-scoped,
  search and inbox-thread routes all apply.
- **A Gmail message deleted mid-pass no longer fails the whole sync.** Gmail
  drops a deleted message's history entry asynchronously, so a change window can
  still name a message that `messages.get` then answers 404 for. The deep index
  reconcile treated that as a failed pass, so it retried the same window on every
  pass and logged `remote sync ... status=error` each time (`gmail messages.get:
  Gmail could not find the resource`), while cheap detection already skipped it.
  Reconcile now drops the stale cached row and skips the message, as detection
  does, so the index completes and the error stops recurring.
- **A plain listing spans the whole mailbox on every inbox kind.** An unscoped
  listing is no longer narrowed to a single default folder on a connected
  mailbox: an Outlook inbox now returns the mail in every folder (user-created
  folders included) rather than only its Inbox, and Outlook, IMAP, Gmail and
  domain inboxes all apply the same Spam/Trash exclusion. A plain read is not a
  Trash or Spam view anywhere.
- **`folder=<fld_id>` and role filters compose the same way everywhere.** An
  explicit folder is the location and `trashed`/`spam`/`direction` narrow it,
  so `folder=<Sent>&direction=outbound` lists Sent, `folder=<Inbox>&trashed=true`
  lists nothing, and `folder=<Trash>&trashed=true` still lists Trash. A `fld_…`
  id is resolved to the provider's own folder for a connected mailbox instead of
  being passed through as a provider id, which returned no rows. An unknown
  folder id selects nothing.
- **A completed send is filed in the Sent folder it reports.** Domain system
  folders are seeded when the first send completes, so `folder=<Sent>` lists the
  message instead of an empty folder. Completed sends recorded before that
  filing began are now backfilled into the Sent folder on upgrade, so the
  stored placement agrees with the membership rule the reads apply.
- **Common mailbox contract before Beta 3.** Attachment listings now return
  descriptors with authenticated relative `download_url` values for both domain
  and connected mailboxes. Remote enumeration fetches size-limited MIME live,
  removes its temporary file and never marks mail read; provider/parse failures
  are errors rather than empty attachment lists. Existing local attachment IDs
  and download routes are preserved.
- Remote arrival handles now resolve for message mutations and inbox-scoped
  detail/content/attachment reads as well as the account-wide detail route.
  Mutation responses and polling locations use canonical message IDs; existing
  event payloads are unchanged. Inbox and account authorization still apply.
- Thread detail reports preview completeness and a paginated `messages_url`.
  Connected `thread` message filters span indexed folders instead of only the
  default Inbox. Ordinary thread listings exclude Spam and Trash unless explicitly
  selected. Existing legacy array routes retain their response shapes.
- OpenAPI now describes inbox kind/connection fields, attachment download URLs,
  action queue records, optional request bodies, settled delete/purge/seen
  responses and the inbox-label envelope. Repeated query encoding is corrected.
  Tag documentation makes clear that `tag:Name` is name-based, not an immutable
  object ID; a rename changes the tag on all messages carrying it.

- **Draft send and approval retries replay instead of returning 404.** A
  successful send consumes its draft, so a retry of the same request after a
  lost response previously failed at the draft lookup and never reached the
  idempotency check — a client following the retry contract could re-create
  the draft and send a duplicate. Both paths now match the key against the
  message it enqueued and return that message. The key's fingerprint now
  includes the draft's attachment bytes, so a key reused for different content
  still returns 409. See **D155** and `docs/API.md` §9.

### Changed

- **Dependency bumps from upstream Dependabot.** The Go modules move to
  `go-imap/v2` beta.10, `x/crypto` v0.61.0, `x/net` v0.64.0 and `x/sys`
  v0.51.0; the OpenClaw plugin's `@types/node` moves to ^26.6.12.
  `THIRD_PARTY_NOTICES.md` names the new versions.
- **The outbox's Trash action is labelled and described honestly.** Every
  outbox row now offers **Trash** as a labelled button beside **Retry** instead
  of an unlabelled icon, and its confirmation reads "Move this message to
  Trash? You can restore it later." The previous text ("Remove this message
  from the outbox?") described the opposite of what the action does: it moves
  the message to Trash, where it is restorable, rather than destroying it.
- **A failed send now stays in the outbox with its error marker.** A terminal
  outbound failure used to write a local `MAILER-DAEMON` bounce into the inbox
  and trash the original, so the message was reachable only as a soft-deleted
  row. It now stays queued in the outbox carrying `status: failed`, its
  `last_error` and its attempt count, shown with the **Failed** (or **Delivery
  uncertain**) marker and the existing **Retry** button. No bounce mail is
  generated any more, so automations that watched for an `Undeliverable:`
  message should read the message's `status`/`last_error` instead. See **D173**,
  which supersedes **D129**.
- **The send allow list always blocks unlisted recipients.** Legacy
  `recipient_violation: approve` settings and API writes now mean `block`.
  Off-list sends return 403 `recipient_not_allowed` instead of 202
  `held_for_approval`. Browser, API, and email approval all use the current
  allow list when queueing a pending draft.
- **API keys cannot approve their own send requests.** The requesting key
  gets 403 `approval_needs_person` on `/approve` and pending `/send`. A
  browser session established with that key also cannot approve the request.
- **Only an Admin can set an inbox's approver email.** An inbox-owner API key
  gets 403 `admin required` for `approver_email` on `PATCH /v1/inboxes/{id}`.

- **OpenClaw connector builds use a separate host SDK.** The connector lockfile
  drops the full OpenClaw dependency tree. CI still builds and tests against a
  pinned OpenClaw host. Source builds now run `npm run setup:sdk` before compiling.

- The OpenClaw connector uses Node's built-in WebSocket client for relay
  connections, removing its direct npm runtime dependency.

- The Privacy & Telemetry tab keeps consent controls visible and groups
  reporting details, report contents, the payload preview, and privacy policies
  into collapsible sections.

- **The telemetry consent banner is two buttons and a text link.** The
  **View collected data** link and the dismiss (×) button are gone, so the
  banner carries only **Count my install** and **Share usage metadata**.
  **Don't Share Data** appears as a text link immediately before the two buttons
  at the top right of the banner. The payload preview and full disclosure remain on
  **Settings → Privacy & Telemetry**, and an unanswered banner still keeps
  telemetry off.

- **The Feedback dialog sends once and then confirms.** The dialog's
  **Open email** and **Open GitHub** button row is gone; both targets are the
  links already in the dialog's opening sentence. Submitting the form
  successfully now replaces it with a short thanks screen with a **Close**
  button, instead of leaving the compose form open and ready to send again. A
  failed send still keeps the form and the typed message. The paragraph
  describing what travels with a submission was removed, since the Privacy &
  Telemetry tab documents it.

- **Every segmented control on the client-access form is the same height.** The
  domain header rows, the `Domain send` toggle and the `Set all:` header draw
  their ladder as `<button>`s, while the inbox rows draw the same pill from radio
  inputs and labels. The global button rule's `min-height` (34 px) was never reset
  on `.seg button`, so those rows stood 8 px taller than the inbox rows in the
  same table — the domain rows read as having their own bigger buttons. The
  button variant now sizes from its own padding like the labels, so the whole
  matrix (and the inbox-settings Access ladders, which `app.js` builds from
  buttons) is one height.

- **A draft placed in a connected mailbox is now an ordinary draft in Mammoth
  Mail.** The Drafts page used to list drafts placed in a standalone inbox's
  Outlook/Gmail/IMAP Drafts folder in a second, read-only group: no checkbox, no
  edit link, no actions — the draft the operator could see was the one they could
  not touch. It is now the same row as a local draft, in one list, with the same
  editor and the same delete button. The editor fetches the draft's body live and
  a save writes it back where it lives: an Outlook draft is patched in place, a
  Gmail draft is updated through `drafts.update`, and an IMAP draft is appended
  under the same Message-ID with the previous copy removed afterwards. A save is
  refused if the copy changed in the operator's own client since the editor
  opened it, and sending still happens there, not here. Attachments are carried
  through an edit unchanged. No schema change, no migration, and the JSON API's
  draft endpoints are untouched.

- **The web UI has one design system.** The 47 KB inline stylesheet, the
  per-template `<style>` blocks and the styles `app.js` injected at runtime now
  live in one embedded, content-hashed `/assets/app.css` built on `--mm-*`
  tokens, with colour reserved for state (amber = needs a decision or setup, red
  = failure, green = done, blue = unread and focus). The draft review page now
  states who asked to send, the exact From/To/Subject and body, and the approve
  confirmation names the subject and recipients. Inbox health on the dashboard
  distinguishes setup-needed (amber) from disconnected (red). Phones and
  tablets get stacked inbox and activity rows, two-line mail rows and dialogs
  that no longer clip; the settings side-nav active item is readable again.
  Button labels are sentence case. No routes, forms or API behaviour changed.
  Conventions are in `docs/maintainers/DESIGN.md`.

- **The draft-delete prompt says the deletion is permanent.** Deleting a draft
  from the Drafts list removes the draft and its attachments immediately — there
  is no Trash entry for drafts — and the confirmation now reads *Delete this
  draft permanently? This cannot be undone.* instead of a bare *Delete this
  draft?*.

- **Pre-promotion contract cleanup:** hosted Tusk MX uses `service: "hosted"` rather than `"antler"`, and the receiving API returns `receiver_manifest` instead of `antler_manifest`. Existing encrypted domain configurations are normalised on read and written with neutral receiver metadata keys at their next save; snapshotted receiver endpoints and setup credentials are preserved. `/.well-known/mailmoose`, the old Antler diagram route and outgoing `X-MailMoose-*` webhook header aliases are removed. The Cloudflare inbound and historical draft handoff compatibility readers remain.

- **The Go module follows the renamed upstream:** `github.com/dellarb/mammothmail`.
  New passphrase-encrypted credentials use a repository-independent salt; existing
  credentials remain readable with the legacy salt. Direct 32-byte keys are
  unchanged. Back up data before upgrading: older binaries cannot decrypt new
  passphrase-encrypted credentials after a rollback.

- **The hosted relay is named Tusk MX.** Antler MX is renamed to **Tusk MX**
  everywhere it is shown: the receiving provider selector, the Dial MX setup
  wizard and status view, the dashboard and domain log labels
  (`Tusk: <host>`), and the docs. The new mail-flow diagram replaces the old
  one. The `dialmx` provider, its `"service": "antler"` value and the legacy
  manifest URL remain unchanged. Saved setups keep their receiver snapshots,
  DNS records and live sessions; new enrolments use the renamed receivers as
  described below. See **D082**.
- **The docs call the product Mammoth Mail throughout.** Every reference in
  `README.md` and `docs/` now uses the current name. Protocol and storage
  identifiers keep their old spelling, because they are what the running code
  actually emits and accepts: `X-MailMoose-*`, `/.well-known/mailmoose`,
  `MAILMOOSE_BUILD`, `_mailmoose-mx` and the `github.com/dellarb/mailmoose`
  module path (subsequently renamed as noted above).
- **New Tusk MX setups enrol with the renamed Tusk receivers.** The receiver
  set now points at `tusk1.hgolabs.com` and `tusk2.hgolabs.com` (receiver ids
  `tusk-1`/`tusk-2`), so a setup saved from here publishes the new MX and TXT
  records and mail flows through the renamed service. The manifest is the copy of
  record at `endpoints.json`; the pre-rename `antler-endpoints.json` is kept at
  the same path with the same receiver set, because older cores still fetch it
  from there and its absence would send them to their compiled-in defaults. A
  core that cannot fetch either manifest falls back to the embedded copy, which
  carries the same two receivers. Existing setups are unaffected: each keeps the
  receiver snapshot it enrolled with, so their published records and live
  sessions do not move.
- **Client-facing names are brand-free (API change explicitly approved).**
  Webhook and forward headers are now `X-Mail-*` (for example
  `X-Mail-Signature`), sent alongside the old `X-MailMoose-*` names during the
  transition. Cloudflare Worker inbound headers are `X-Mail-*` and the old
  names are still accepted. Agent discovery is
  `GET /.well-known/mail-api` (the old path remains an alias) and the auth
  realm is `mail-api`. The DNS proof record is `_mail-proof.<domain>`, and
  environment variables and scripts use `MAIL_*`. GHCR images are
  `mammothmail` and `mammothmail-remote-mx`. See **D161**.

- **Product renamed to Mammoth Mail (API change explicitly approved).** The
  approval authoring mode `mailmoose_approval` is now **`local_approval`**
  everywhere it appears in the API, including `GET`/`PUT
  /v1/inboxes/{id}/authoring`. Clients sending or reading the old value must
  switch. Stored values are migrated (migration 004). The DNS proof record
  moves from `_mailmoose-mx.<domain>` to **`_mail-proof.<domain>`** (D161):
  every domain must republish it. The display name, environment variables,
  client configuration path and script names change to Mammoth Mail /
  `mammothmail`. See **D161**.

- **Unsupported-operation error code (API change explicitly approved).**
  Unsupported mailbox operations keep HTTP **409**, but return
  `code: "unsupported_operation"` instead of `conflict`. Ordinary conflicts
  remain `conflict`. Queued-action failure/timeout responses now include
  `error` and `code` alongside their existing action handles. See **D156**.
- Inbox capabilities add `archive` (null-destination move) and `purge`
  (permanent deletion after Trash), independently of caller permissions and
  provider availability. `realtime` means provider push detection, not whether
  the Mammoth Mail event/SSE API is available. The Beta 3 onward v1 compatibility
  policy is documented in `docs/API.md`.

- **Outbound idempotency rejects mismatched reuse (API change explicitly
  approved).** Keys remain account-wide across send/reply/forward and draft
  sends/approvals, but are now bound to the send inputs, action/source, sender
  and attachments. Reusing a key for a different request returns **409 Conflict**
  (`code: "conflict"`) rather than silently returning an unrelated message.
  Identical retries still replay the original message without sending again.
  Legacy keys without a fingerprint fail closed with 409; reconcile their
  original messages before choosing a new key to avoid duplicate delivery.
  See **D154** and `docs/API.md` §9.

- **Common outbound API response (API change explicitly approved).** Send,
  reply, forward, draft-send, draft writes with `action: "send"`, and draft
  approval now return **200 OK** with the same `queued`, `messageId`,
  `provider_message_id` and `message` fields. **Reply previously returned
  201**; clients checking that status must accept 200 instead. Reply gains
  `queued`/`messageId`; approval gains `provider_message_id`. All these send
  paths support `?wait=true`, and `queued` reflects whether the returned
  message is still pending. Reply also accepts optional `cc`, `bcc` and a
  `subject` override. New `POST /v1/messages/{id}/forward` exposes the UI's
  existing forwarding behavior for local and standalone mailboxes: a new
  conversation containing the original plain text and attachments, with
  explicit recipients and optional compose fields. Bundled Python/Bash
  clients include `forward`. See **D153** and `docs/API.md` §9.

- **API Beta 3 — folders and labels are now two separate things (API change
  explicitly approved).** A message's location is its `folder_id`: one stable
  Mammoth Mail folder id from `GET /v1/inboxes/{id}/folders`, or `null`. Its
  labels are the additive `label_ids` (`tag:Name` only). A folder id is no
  longer a label id: the `folder:<id>` catalogue identity is removed, the
  exclusive/system label classification is gone, and `label_ids` no longer
  carries Inbox, Sent, Spam or Trash as labels — those are folders again. The
  legacy `labels`, `mailbox_id` and `folder_path` fields stay, and now
  describe the same canonical folder. Clients that filtered by a
  `folder:<id>` label must scope the folder with `folder=` instead; clients
  that read system classifications out of `label_ids` must read `folder_id`.
  This supersedes the unreleased label-first contract; the final model is
  recorded as **D151** in `docs/maintainers/DECISIONS.md` and documented in
  `docs/API.md` §3b.

- Capability discovery is one surface: the inbox. `GET /v1/inboxes/{id}` now
  reports `create_folders`, `rename_folders`, `delete_folders`,
  `create_labels`, `rename_labels` and `delete_labels` beside the existing
  folder, move and label flags. A domain or Gmail inbox has system folders
  only and refuses folder creation, rename and delete; Outlook and IMAP
  inboxes keep their physical custom folders; an IMAP inbox has no canonical
  labels and refuses every label operation and label filter; Outlook
  categories can be created but not renamed or deleted. The label catalogue
  keeps its `capabilities` block for compatibility and still reports the
  label half of the same surface, including on an empty catalogue.

- Gmail mail now reports one canonical folder — the first of Trash, Spam,
  Drafts, Inbox, Sent that the message carries — instead of a set of overlapping
  system labels. A Gmail inbox's folder list is exactly those five system
  destinations: there is no virtual folder, no All Mail and no derived Archive
  view. `{"folder_id":null}` on a move means **archive**: a domain inbox files
  the message in its internal archive, which is not a canonical folder, so the
  message then reports `folder_id: null`; a Gmail inbox removes `INBOX` and
  keeps `SENT`, so an archived message still projects the Sent folder. An
  Outlook or IMAP message always lives in exactly one physical folder, so a
  null move is refused there. System folders stay protected, and Sent, Drafts
  and Outbox are never move destinations.

- A domain mailbox's legacy custom folders are mapped to additive labels
  without being flattened: the folder records keep their original full paths
  and the message relations that point at them, so the organisation can be
  restored, and the label mapping is deterministic, collision-safe (a taken
  name takes the first free numeric suffix) and idempotent through a mapping
  table. Mail in a legacy custom folder has no canonical folder — it reports
  `folder_id: null` and carries the folder's name as a label.

- The Microsoft connector now requests the `MailboxSettings.ReadWrite`
  delegated permission and creates an Outlook label as a native master
  category, recording it locally only after Graph accepts it. Renaming and
  deleting a category stay unsupported. **A Microsoft mailbox connected
  before this permission was added must be reconnected once** from its
  settings; a grant without the new permission is refused with `Microsoft
  mailbox permissions were not granted`. See decision **D152**.

- The domain Receiving dialog now keeps the two SMTP receivers apart. The
  bundled receiver's tuning — SMTP greeting hostname, limits, verification,
  network timeouts and STARTTLS — is shown only while Direct MX is selected, so
  it can no longer read as settings for a Remote MX receiver. The Remote MX
  panel carries the account receiver's URL and bearer key, and states that the
  receiver's own SMTP hostname, limits and verification are configured on the
  receiver. Remote MX uses the same single Save and Remove receiving controls
  as other providers: Save applies the receiver connection and domain settings;
  Remove receiving removes only this domain's selection, keeping shared settings.
- A Remote MX domain can now be given a per-domain authentication enforcement
  policy (moderate or hard) like a Direct MX domain, instead of always grading
  the receiver's evidence at moderate. The default is unchanged.
- The Receiving dialog now shows the account Remote MX receiver's status beside
  its connection, so a domain can be checked against the receiver it actually
  talks to.

- The provider guide and the self-hosting guide now say plainly that a Direct MX
  domain receives no mail until the installation's receiver is configured, and
  that selecting the provider in the dashboard does not configure the receiver.
  The provider list offers Direct MX before the receiver exists, so a domain
  that reads as set up may not be receiving yet.

- The dashboard now shows when a Direct MX domain is not receiving mail. Such a
  domain is flagged "Not receiving" in the domain list, and the Direct MX setup
  panel says that saving the receiving provider does not start the bundled SMTP
  receiver. The flag clears once the receiver is configured.

- Native search pagination is standardized on `before=<next_cursor>` for every
  inbox kind. The former standalone search `cursor` input is rejected with a
  migration hint. Clients must treat returned continuations as opaque strings,
  retain filters, and not treat `before` as a date. No route or message-schema
  replacement is introduced; explicit openagent.email compatibility stays separate.

- Inbox membership is now the same whether a folder is named explicitly or left
  implicit. Asking for the Inbox folder returns the messages that belong to it
  by default placement as well as those moved into it, across message search,
  threads, the local Inbox listing, its counts and its bulk actions. Outbound,
  spam and trashed mail stay out of the Inbox. An account-wide Inbox filter
  still does not reach another inbox's mail.

- Thread lists now accept repeated canonical `label_id` filters. Filters are
  intersected before thread counts and pagination are computed, for local and
  connected inboxes alike.

- The mailbox sidebar now separates the two. A **Folders** heading covers the
  system views, a **Custom folders** section lists the mailbox's physical
  custom folders with the native create, rename and delete controls, and a
  **Labels** section lists the additive classifications. A label never moves a
  message, so a mailbox without additive labels (IMAP) shows no label control
  at all, and a mailbox without custom folders (domain, Gmail) shows no folder
  control. The message reader gained a **Move to** control that files a
  message through the same folder action the API uses, so an archived message
  can be moved back to the Inbox.

### Fixed

- **A message mutation answers with its result when it settles quickly.** A move,
  delete, label change, read/spam change, restore, purge or seen call now waits
  up to five seconds for its own action and returns the settled body (the
  message, `204`, or `{id,seen}`). A provider slower than that still returns
  `202` with the durable action and its `Location`, and `?wait=true` keeps its
  30-second bound, so a 23-second IMAP move no longer looks like a failed write
  to a client that reads straight back. The web UI stays asynchronous.
- **Re-issuing a move does not queue it twice.** While an identical move is
  pending or running, submitting it again returns the queued action instead of a
  second one that would apply the move again.
- **Deleting a folder that is already gone at the provider finishes locally.**
  A provider answering "no such folder" (a retry after the first delete landed,
  or an answer lost to a timeout) now prunes the cached row and reports success,
  so the folder disappears from `GET /folders` and its parent stops refusing
  deletion with `409`.
- **A confirmed folder delete always updates the local index.** The prune and the
  folder-tree mirror run on their own bounded context, so a client that gave up
  or a gateway that timed out cannot leave a deleted folder cached. A folder
  mutation with an unresolved provider outcome queues a reconcile instead of
  waiting for an operator refresh.
- **The Sent-placement backfill covers every inbox kind.** Migration `003` filed
  completed sends into the Sent folder only for domain inboxes; it now applies to
  a connected inbox's own Sent folder too, matching the placement every new send
  records. The statement changes data only, so the schema hash is unchanged.
- **The running build is reported.** `/healthz`, `/v1/health`, `/health` and
  `/.well-known/mailmoose` carry a `build` value (the commit passed as
  `MAILMOOSE_BUILD`, otherwise the build timestamp), so a deployed instance can
  be identified without shell access.

- Message placement changes now publish durable lifecycle events consistently,
  and pending or failed outbound messages no longer appear in Sent. Connected
  message listings also honor `has_attachment=false`, as well as `true`.

- Restored beta-2 `unread_count` on connected-inbox thread lists and details,
  and included it consistently for domain inboxes and account-wide thread
  routes. Filtered lists count unread messages in the same matching subset as
  `message_count`, and all-read threads explicitly return `unread_count: 0`.

- Direct MX's DNS instruction now points the client domain at the hostname in
  Mammoth Mail's configured receiving URL (or public URL), not the separately
  configurable SMTP greeting hostname.
- Remote MX setup now saves the account connection, domain selection and spam
  policy in one submission. Validation errors reopen Receiving with non-secret
  inputs retained; a blank bearer key retains the saved credential. Unchanged
  connection settings are not rewritten when saving a domain's spam policy.
- The domain Receiving dialog no longer offers a Remote MX domain the shared
  Direct MX receiver's settings.
- The Direct MX panel now names both sides of the instruction — the domain whose
  MX records to publish and the receiver hostname to point them at.

- Connected mailbox search on an unknown folder now returns an empty page, like
  the connected message listing, instead of passing the nonexistent folder to
  the provider. Gmail in particular would otherwise surface its own
  invalid-label error to API clients.

- Domain and connected inbox listings now share message/thread/search handlers,
  filters and `before=<next_cursor>` pagination. Single-inbox thread/search
  continuations no longer disappear, standalone search respects `folder`, and
  local search respects `subject` and `unread`. Provider-native tie ordering is
  retained so a search continuation cannot skip equal-date results. Partial
  remote indexes are no longer advertised as complete by account-wide reads.
- Local attachment downloads now work through `/v1/messages/{id}/attachments/{part}`
  as well as the inbox-scoped and attachment-ID routes.
- Agent guidance, OpenAPI, examples and mailbox docs now describe the label
  catalogue, provider capabilities, authoring outcomes and current Empty Trash
  behavior. The Python client no longer fails at startup on duplicate `--table`
  arguments; both example clients show catalogue capabilities when scoped to an inbox.

- A remote-draft handoff whose destination folder does not exist now fails
  instead of ending up ambiguous. The remote server's refusal (`NO [TRYCREATE]
  No such folder`) is a definitive answer, but it was classified as a transient
  fault, so the product retried eight times over about half a minute and then
  settled the handoff as `ambiguous` — the one publication state an operator
  cannot act on, for an outcome where nothing had happened at all. The refusal
  is now terminal: the handoff settles as `failed` with the reason `the
  connected mailbox has no Drafts folder`, it is not retried, and the local
  draft is unfrozen so it can be edited or requested again. A server that
  refuses the operation for a reason of its own (a permission or policy
  refusal) is treated the same way. The API reference no longer claims such a
  handoff is refused at request time: it never was.
- The Receiving panel now names the HTTP status the receiver URL answered the
  session with, e.g. "receiver refused the session (HTTP 405)" or "receiver
  reported a server error (HTTP 502)". A proxy in front of a receiver answers in
  its own right, and the core cannot tell a proxy's answer from the receiver's,
  so the status is shown and nothing is attributed — but a self-hoster whose
  proxy answers an error no longer sees a bare "unreachable" or an endless
  "reconnecting" with nothing to match against the proxy's log. The status is
  also returned as `http_code` on the receiver status rows and on the account
  Remote MX status.
- The Dial MX `receiver_urls` receiving field is documented as what it is: a
  comma-separated string of HTTPS base URLs, not an array. The reference named
  the field without its type, so a caller sending an array got a `400` whose
  message was the only place the required shape appeared.
- An account Admin key now holds the domain-wide sending grant it was already
  advertised: it may send as any address on a domain, but only from that
  domain's enabled catch-all inbox. `GET /v1/bootstrap` reports
  `send_any_in_domain` only where the send is honoured, and always with
  `send_any_domain` naming the domain.
- The dashboard's "Recent messages" list shows each outbound message once,
  with its current delivery status. The delivery log records every state
  transition of a send, so one message contributed two or more rows that read
  as repeated sends; the rows are now collapsed to the message's latest
  transition, and the row says whether it was sent, failed, is in flight or was
  interrupted, with the attempt count when the delivery took more than one
  attempt. The per-attempt history is unchanged on the domain's activity log.
- `GET /v1/messages` now honours the `folder` filter for a domain inbox, the
  same way the inbox-scoped route does. The filter was accepted and ignored, so
  the whole inbox came back instead of the folder's messages.
- Inbound mail refused because the account or the inbox storage quota is full
  now leaves a trace in the product. The refusal appears in the domain's
  receiving log (`GET /v1/admin/domains/{id}/receiving/deliveries`) and on the
  dashboard as a `blocked` row with the reason `storage quota exceeded`, so an
  operator can see mail being turned away by a full mailbox instead of finding
  it only in the container log. The refusal itself is unchanged: the sender
  still retries, and the mail is still delivered once there is room.
- Moving a message to a folder is now discoverable by an API client. The route
  `POST /v1/inboxes/{id}/messages/{messageId}/move` has always worked, but it
  was missing from the machine-readable contract, so it appeared in neither
  `GET /openapi.json` nor the agent guide at `GET /agent`, and a client that
  read those could not find a way to file a message out of a custom folder. The
  route is now in both, with its request body documented. The two answers that
  used to be dead ends name it: a folder-backed label cannot be removed (the
  message says where to move it instead), and a system folder such as the
  Inbox is not a label (the answer still is a `404`, but it says to use the
  move route).
- A stale or unknown pagination cursor is now refused instead of being
  guessed at. A `before` cursor that no longer resolves — because the message
  it named was deleted, or because it was never a cursor at all — used to be
  treated as an empty position, so the listing silently restarted from the
  newest message and a pager looped forever, or came back empty and looked
  like the end of the mailbox. The listing now fails with an `invalid cursor`
  error, for local and connected inboxes alike, across message, thread and
  search pages. The old `cursor` query parameter is refused the same way and
  the answer names `before`, the parameter that does work; the API reference
  already said search no longer accepted `cursor`.
- The dashboard no longer shows an outbound delivery that has no message record
  as a second, unopenable row in "Recent messages". Such a transition is an
  audit event rather than a mail, and it now gets its own "Unlinked outbound
  delivery events" table, so one send is one row and the events that cannot be
  attributed to a message stay visible for investigation instead of being
  inferred from the subject, recipient and timing, which two independently
  sent messages can share.

### Changed

- The Remote SMTP receiving guide now states what a reverse proxy in front of a
  separate receiver has to do: the session endpoint speaks HTTP/2 only, the
  request body must be streamed rather than buffered, and a cleartext receiver
  admits sessions only from a trusted proxy peer.
- Direct MX and Remote MX setup now live in their respective domain Receiving
  panels. Direct MX shows its shared-receiver notice before enforcement and
  receiver tuning; Remote MX describes the outbound receiver connection and
  links to its setup guide. The Direct MX dialog widens while that provider is
  selected.
- Direct MX no longer tells operators to publish an SPF record just to receive
  mail. SPF verification checks the incoming sender's domain; the receiving
  domain needs an MX record pointing to the receiver.

## [0.1.0-beta.2] - 2026-10-20

- Release polish to address full github publish workflow.

## [0.1.0-beta.1] - 2026-10-20

Initial release of Mammoth Mail: self-hosted email infrastructure for people and
AI agents. Run it as one container, manage inboxes on your domains or connect
existing mailboxes, and give agents scoped access to read and send mail—with
approval controls when you need them.

Includes a web interface and REST API; message search, threads, labels and
attachments; inbound and outbound email integrations; durable events; Hermes
Relay; and an OpenClaw connector (early alpha).

### Upgrade notes

- This beta starts from a clean database baseline. Existing pre-beta databases
  are not migrated automatically.
- The default Compose file leaves host port 25 commented out. Enable the
  `25:2525` mapping only when using an Included MX receiver.
- If `APP_ENCRYPTION_KEY` is unset, the first start creates a key file under
  `DATA_DIR`. Back up that key with your data, or set your own key before adding
  provider credentials.

Behaviour and APIs may change between beta releases.
