# Mailbox behavior

This guide describes how Mammoth Mail presents a consistent API for domain inboxes and connected Gmail, Microsoft, One and IMAP mailboxes. It covers which operations are supported, which data is stored locally and which is retrieved from the provider.

It is a **maintainer reference**, not a setup guide. For configuration, see [Email providers](../EMAIL-PROVIDERS.md). The public database baseline (`internal/dbschema/baseline.sql`) defines the schema; the current code defines the implementation.

### Google extension (D098)

Standalone Google inboxes use the same `RemoteMailboxService` and canonical
HTTP/UI surface. The IMAP-specific descriptions below apply to IMAP bindings;
Google uses `internal/transport/gmail`, encrypted per-inbox OAuth grants and
opaque provider message/thread IDs. The baseline includes binding, OAuth-attempt,
ID mapping, native label-membership and independent detection-cursor tables.
Google messages have one cache row and multiple label memberships; `folder_path`
is an internal `gmail:<provider-id>` storage locator, while the public
projection reports one canonical folder — the first of Trash, Spam, Drafts,
Inbox, Sent that the message carries — and the user labels as additive
`tag:Name` labels. A Gmail inbox exposes exactly those five system
destinations: there is no All Mail, no virtual folder and no derived Archive
view. Read/star/
label/archive/trash operations execute live, as do send, raw/attachment
reads and native draft creation. Metadata backfill is progressive and History API
updates catch up external changes; API list reads synchronize, UI navigation
schedules synchronization. Search uses string continuation tokens (including
within-page position) rather than the IMAP UID continuation. Permanent deletion
and remapping Google's system roles return unsupported. See `docs/EMAIL-PROVIDERS.md#google-gmail`.

## 1. Domain model (`internal/model`)

### Inbox kinds — `internal/model/mailbox.go`
- `InboxKindDomain = "domain"`, `InboxKindStandalone = "standalone"`.
- Immutable after creation; the store rejects any change (`store.ErrKindImmutable`).

### `model.Inbox` (`internal/model/model.go`)
- `Kind string` — one of the two kinds above.
- `DomainID string` — empty for a standalone inbox; `NULL` in the database.
- `LocalPart string` — empty for standalone; the address is self-contained.
- `Address string` — the full primary address for both kinds.
- `Namespace string` — the selected remote root (an explicit IMAP folder path)
  for standalone; the scope of every remote operation. The default is `INBOX`.
- `Remote *RemoteConnection` — non-secret remote binding description.
- `RemoteConfigured bool` — whether encrypted remote credentials are present.
- `RemoteSentCopyEnabled bool` / `RemoteSentCopyFolder string` — the standalone
  Sent-copy switch and its optional explicit destination.
- `Capabilities *Capabilities` — populated on retrieval.

### Namespaces and folder scope — the INBOX default is the personal namespace
- The default root (`NamespaceDefault = INBOX`, or an empty namespace) resolves
  to the server's **personal namespace** as discovered by the IMAP `NAMESPACE`
  command: the personal prefix and everything under it. When the server reports
  a non-empty personal prefix, only that prefix and its children are in scope.
- **Shared and Other-users namespaces are always excluded**, whatever the
  personal prefix — even when the personal prefix is empty (INBOX at the top
  level). The adapter records the server's `Other` and `Shared` namespace
  prefixes as exclusions and rejects any path under them first, so a single
  personal mailbox never mirrors or reaches a shared/upstream namespace.
- **When `NAMESPACE` is unsupported (or reports no personal descriptor)** there is
  no discoverable personal boundary, so the scope is deliberately **conservative**:
  only the explicit selected root (the default `INBOX`) and its children, never
  the whole login. An empty prefix is therefore not treated as "everything".
- An **explicit custom root** (any other folder path) is a strict root: it scopes
  the inbox to that folder **and its children only**. A path outside it is not
  addressable. This is the fallback when the server exposes no personal
  namespace, and the way to point an inbox at a single non-INBOX folder.
- Enforcement lives in the IMAP adapter's `RootScope.InScope`
  (`internal/transport/imap/adapter.go`, resolved in `folders.go`) for discovery,
  and in `RemoteMailboxService.folderInScope`
  (`internal/app/remote_mailbox_ops.go`) for every remote read and mutation.
- **Setup note / limitation:** the connector setup UI accepts a "sync root"
  namespace. A blank value means the personal namespace; a non-blank value is a
  literal folder path used as a strict root. On a server whose personal namespace
  is genuinely top-level (empty prefix) the conservative fallback still scopes to
  `INBOX` and its children unless the operator enters an explicit root, so a
  top-level sibling folder on such a server must be reached by setting that root
  (or mapping it by role via the connection-settings page).

### Common types — `internal/model/mailbox.go`
- `Folder{ID, AccountID, InboxID, Path, Name, ParentPath, Role, MessageCount,
  UnreadCount, Selectable, IsSystem, RoleLocked, Origin, CreatedAt, UpdatedAt}`
  — a folder is an explicit member of the inbox's single selected root; `Path`
  is the stable opaque hierarchical locator relative to the root. Roles are
  `FolderRole*` constants (`folder`, `inbox`, `sent`, `drafts`, `trash`, `spam`,
  `archive`, `outbox`, `label`). `Origin` is `local` (owned by the account:
  seeded system or operator-created) or `remote` (mirrored from the provider).
  `IsSystem` marks a protected seeded folder; `RoleLocked` marks an explicit
  operator role mapping that a reconcile must never re-infer. Folders are
  **not** aliases: managed aliases belong to inboxes. A folder is also not a
  label: a message's location is its `folder_id` and its metadata is the
  additive `label_ids` (`tag:Name`, empty for IMAP). Capability descriptors
  on the inbox (`folders`, `move`, `create_folders`, `rename_folders`,
  `delete_folders`, `labels`, `create_labels`, `rename_labels`,
  `delete_labels`) determine what is supported (D151).
- `RemoteLocator{FolderPath, UIDValidity, UID, MessageID}` — the remote routing
  address. `Empty()` reports a local record. A locator is valid only while its
  `UIDValidity` still matches the folder.
- `RemoteConnection{Host, Port, Username, Security, SMTP *RemoteSMTP}` and
  `RemoteSMTP{Host, Port, Username, Security}`. Security is `RemoteSecurityTLS`
  (implicit, default), `RemoteSecurityStartTLS`, or `RemoteSecurityPlain`.
  Plaintext is an **explicit operator choice**, never an automatic downgrade;
  there is no runtime fallback from a stronger to a weaker mode. A self-hosted
  deployment may refuse it (see the UI warnings and `docs/SELFHOSTING.md`).
- `Capabilities{...}` with `DomainCapabilities()` / `StandaloneCapabilities()`
  (`StandaloneCapabilities` sets `Sync=true`; `Outbound` is refined per inbox to
  whether an SMTP binding exists). The folder and label half of the surface is
  explicit: `Folders`, `Move`, `CreateFolders`, `RenameFolders`,
  `DeleteFolders`, `Labels`, `CreateLabels`, `RenameLabels`, `DeleteLabels`.
  A domain or Gmail inbox exposes system folders only (`CreateFolders`,
  `RenameFolders`, `DeleteFolders` false); Outlook and IMAP expose physical
  custom folders. An IMAP inbox has no canonical labels (`Labels`,
  `CreateLabels`, `RenameLabels`, `DeleteLabels` false); Outlook categories
  can be created but not renamed or deleted — creation writes a native
  master category and needs the `MailboxSettings.ReadWrite` grant (D152). The
  capability block on the inbox is the authoritative discovery surface
  (D151).
- `ListEnvelope[T]{Items, NextCursor, Completeness, Errors []InboxFailure}` —
  the common listing shape. `Completeness` describes whether the source could
  enumerate the whole result set and is **independent of pagination**: having a
  `NextCursor` does not make a listing "partial". `Errors` carries per-inbox
  failures (`model.InboxFailure{InboxID, Code, Message, Retryable}`, built via
  `NewInboxFailure`) so a multi-inbox listing can report one failure without
  failing the whole request; failures expose only the normalized `ErrKind*` code
  and a short safe message, never raw provider or store error text.
- `MailboxError{Kind, Message, Retryable, Cause}` with `NewMailboxError` and the
  `ErrKind*` vocabulary. Provider and store failures map onto it so workflow
  code never inspects a native error.

## 2. Persistence (`internal/store`)

The schema starts with public baseline `001` in `internal/dbschema/baseline.sql`.
Public migration `002` adds the retained domain-folder-to-label mapping;
`internal/dbschema` validates both versions and the resulting fingerprint.
The data conversion is transactional and idempotent. Key tables:

- `inboxes` — `kind`, `address`, `namespace`, `remote_*`, `smtp_*`,
  `remote_configured`, `remote_sent_copy_enabled`, `remote_sent_copy_folder`,
  `authoring_mode`, `notify_default_address`, and the remote index state
  (`remote_index_status/remote_indexed_at/remote_index_error`).
- `inbox_folders` — the single folder table for BOTH inbox kinds: `path`, `name`,
  `parent_path`, `role`, `selectable`, `is_system`, `origin`, `role_locked`,
  `remote_uid_validity`, `remote_indexed_at`, and opaque `remote_metadata_json`.
- `messages.mailbox_id` — retained internal location. `NULL` permits an implicit
  Inbox for incoming mail or Sent for successfully sent mail; it is not the
  public nullable `folder_id`. Domain archive and legacy custom-folder records
  remain stored while their public location is `null`.
- `inbox_folder_labels` — the durable domain custom-folder-to-label mapping.
  Original folder paths and message relationships are retained, and conversion
  never returns previously filed messages to Inbox.
- `inbox_remote_credentials` — the encrypted IMAP and optional SMTP secrets
  under `APP_ENCRYPTION_KEY`.
- `inbox_remote_messages` (header/thread metadata cache only), `inbox_remote_labels`,
  `inbox_remote_cursors`, `inbox_remote_arrivals`, `inbox_remote_notifications`,
  `inbox_remote_actions`, `remote_sent_copies`, `assistant_handling_requests`,
  and the durable `pending_file_cleanup` queue. The stored remote metadata
  (`inbox_remote_messages`, remote-owned `inbox_folders`, `inbox_remote_labels`)
  counts toward the account and per-inbox storage quota exactly like a stored
  message: the charged bytes are the text we persist, **not** the row's
  `size_bytes` claim about the remote body. See D102 in `DECISIONS.md`.

### Folder and message membership (`internal/store/folders.go`)
- A message is in exactly one folder (`MoveMessageToFolder`); a move emits a
  durable `message.folder_changed` event. `EnsureSystemFolders` seeds the
  protected system folder set (Inbox, Sent, Drafts, Archive, Outbox, Spam,
  Trash) lazily per inbox of either kind.
- `SetFolderRole` maps an existing folder (possibly an arbitrarily-named remote
  folder such as "Old Mail") to a role and persists `role_locked=1`, so a later
  reconcile never resets it by re-inferring the role from the name. Roles map to
  at most one folder. A seeded system role is asserted, never reassigned.

### Standalone CRUD and remote input (`internal/store/standalone.go`)
- `CreateStandaloneInbox`, `ListStandaloneInboxes`, `SetInboxKind` (idempotent
  else `ErrKindImmutable`), `UpdateStandaloneRemote`, `SaveRemoteCredentials`,
  `GetRemoteCredentials`, `UpsertFolders`, `ListFolders`, `GetFolder`,
  `UpsertRemoteMessage`, `GetRemoteMessage`, `GetRemoteMessageByUID`,
  `ListRemoteMessages`, `DeleteRemoteMessage`, `SetRemoteSentCopy`.
- Validation helpers: `ValidateStandaloneAddress`, `FolderRoleForName`.
- `inbox_folders` / `inbox_remote_messages` operations return
  `ErrStandaloneRequired` when the inbox is a domain inbox.

### Sending (`internal/store/sending.go`)
External aliases are removed, so sending has one target shape per kind:
- `SendingTarget{DomainID string}` — the managed domain whose connector sends
  (domain inbox), resolved through `ResolveSendingTarget` /
  `SendingConfigForTarget` / `SendingConfigForMessage`.
- `SendingTarget{InboxID string}` — a standalone inbox's own remote SMTP
  binding, resolved through the injected `StandaloneSenderResolver`
  (`SetStandaloneSenderResolver`). When no resolver is installed the
  configuration is `ErrNoProvider`, so a standalone message is **queued and
  held** rather than attributed to a domain that does not exist.
- `resolveSendingTargetQuery` resolves a requested sender to the inbox primary,
  a managed `inbox_aliases` entry, or — when the sending key holds a **live
  domain-wide sending grant** on this inbox — any local part on the inbox's
  domain (a standalone inbox sends as its own connected address only). The grant
  is live only while the inbox is its domain's enabled catch-all; a standalone
  request, or one that matches none of the above, is `ErrSenderNotAllowed`.
  The grant is key-scoped: the resolution takes the sending key's id, so a
  session or the principal-free approval path never widens the address space.

## 3. Application boundary (`internal/app`)

### Capability surface and config (`internal/app/mailbox_boundary.go`)
- `MailboxBackendKind` — `BackendLocal` (domain) / `BackendRemote` (standalone),
  reported by `internal/httpapp/mailbox_access.go`.
- `mapStoreError` normalizes store errors to `*model.MailboxError`.
- `ErrRemoteNotBound` — a remote operation on a standalone inbox with no
  configured remote connector.
- Older router interfaces were removed; the active entry points are described above.
- **Configuration:** `ConfigureStandaloneRemote` (non-secret fields plus
  encrypted secrets; a blank secret retains it only for an unchanged host, effective
  port, username and security), `TestStandaloneRemote`
  (authenticate + resolve folder scope + optional SMTP AUTH check, no mailbox
  mutation), `ResolveRemote`, `InstallRemoteBridges`.
- **Folders:** live `DiscoverFolders`, `CreateRemoteFolder`,
  `RenameRemoteFolder`, `DeleteRemoteFolder` (refuses a non-empty folder),
  `SetRemoteFolderRole`.
- **Messages:** `ReconcileRemote`, `ListRemoteMessages`, `GetRemoteMessage`
  (best-effort live header refresh, never marks seen), `FetchRemoteRaw` /
  `FetchRemoteAttachment` (streamed to a transient temp file, bounded by the
  message-size cap, **never archived**), `SetRemoteRead`, `SetRemoteFlagged`,
  `MoveRemoteMessage`, `PurgeRemoteMessage` (UID-targeted `UID EXPUNGE`, owner
  only, only from the Trash-role folder), `ResolveRemoteReply`,
  `ResolveRemoteForward`.
- **The common single-message GET returns the live body, or `503`.**
  `GET /v1/inboxes/{id}/messages/{messageId}` hydrates the body live (fetch +
  parse, never archived), so a remote read matches a local read. There is **no
  offline/degraded fallback**: if the connector is unreachable or the body cannot
  be parsed, the request answers `503`, rather than silently serving cached
  metadata. List reads stay metadata-only.
- **Threads and search:** `ListRemoteThreads`, `GetRemoteThread`, `SearchRemote`,
  `ListRemoteLabels`, `SetRemoteLabels` / `AddRemoteLabels` / `RemoveRemoteLabels`.
  These low-level methods retain legacy IMAP data internally, but the public
  message PATCH rejects IMAP `labels` writes; canonical IMAP labels are unsupported.
- **Sending / copies:** `RemoteStandaloneSender.ResolveInboxSendingConfig` (the
  injected `StandaloneSenderResolver`), `RemoteHandoffPublisher` (append the
  frozen draft to the remote Drafts folder and verify),
  `RemoteSentCopyPublisher` + `CopyPendingSentCopies` (a durable queue copying a
  sent message into the remote Sent folder; it never re-sends). The copy job
  **owns an independent frozen copy of the raw MIME** for its whole lifetime, so
  trashing and purging the outbound message before the copy settles cannot make a
  pending/ambiguous copy unverifiable.

### Remote mailbox indexing limits
`ReconcileRemote` refreshes the folder tree and each selectable folder's header
index **progressively**. Every pass refreshes the newest `remoteNewestRefresh`
(500) messages so recent mail and flag changes are current, and advances a
**persisted per-folder backfill cursor** (`inbox_folders.backfill_before_uid` /
`backfill_complete`) downward by one bounded batch of
`DefaultRemoteReconcileLimit` (2000) messages. A folder larger than one batch is
therefore **eventually indexed in full over successive passes — it is not
permanently truncated**. The persisted cursor is scoped to the folder's
UIDVALIDITY; a UIDVALIDITY change resets it.

The index `status` (`never_started`, `partial`, `complete`, `error`) is recorded
on the inbox and exposed via `GET /v1/inboxes/{id}/remote/refresh` and the
remote-config view. It is `partial` while any selectable folder's backfill has not
reached the bottom (or a pass was interrupted / a provider error occurred), and
`complete` only once every folder's backfill has reached the bottom. A scoped
read reconciles on demand when its cached view is stale, and paging through older
mail also drives one backfill batch so old mail is never permanently hidden.

**Hard ceiling — a distinct, honest limit:** the reconcile holds the folder's
**complete UID set** in memory to prune removals safely. That set is capped at
`remoteUIDSetCap = 500000` UIDs (four bytes each). A folder whose UID set exceeds
this cap is **not snapshotted in full**: the pass indexes the newest window only,
**skips prune**, and does **not** advance the backfill cursor or claim
completeness (the cursor is relative to the full set, which it does not have). Such
a folder remains `partial` and is never falsely reported done. This is not the
normal case — ordinary folders (even large ones) backfill progressively to
`complete`; the 500k UID cap is the extreme-size guard.

Removals are pruned only against a **complete** UID snapshot (`fullKnown`); a
partial or windowed view never deletes cached mail.

### Quick new-mail index and the quiescent fast-path
Detection (`RemoteWorker.detectInbox`) records durable arrivals and, for a
standalone inbox, also **quick-indexes** the new INBOX UIDs' headers into the read
index (`inbox_remote_messages`) in the same pass, so new mail appears in the inbox
list immediately rather than waiting for the next deep reconcile. This is the
standard client "fetch only new" behaviour; the deep reconcile later upserts the
same rows in place.

Once a folder's backfill has reached the bottom, `indexRemoteFolder` runs a
**quiescent fast-path**: a single `STATUS` read establishes that the folder's
highest cached UID and cached message count both match the live mailbox (so
neither a new arrival nor a mid-folder deletion occurred), and then only the
flag state is refreshed. When the server advertises CONDSTORE and the folder has
a stored modification sequence, that refresh is an incremental
`FLAGS CHANGEDSINCE` fetch (the stored `inbox_folders.remote_highest_modseq` is
advanced); otherwise the newest window is re-fetched (one bounded newest-first
SEARCH plus a header fetch). The full UID snapshot, prune and backfill batch are
skipped. A new arrival or a deletion moves the max UID or the count and falls
through to the full pass.

### Immediate folder pull after a confirmed write
A **confirmed** remote write refreshes just the folder it landed in, so the new
item is visible to reads without waiting for the next deep reconcile. When a
RemoteDraft handoff settles `published` (confirmed by APPENDUID or verified by
lookup) the inbox's Drafts folder is pulled; when a sent copy settles `copied`
the Sent folder is pulled. `RemoteMailboxService.PullRoleFolder` resolves the
role folder per connector — an IMAP folder reconcile for the mapped role path, a
Gmail system-label (`DRAFT`/`SENT`) message page, or an Outlook folder delta —
and stores metadata only. It runs on its own single-slot lane, not the
whole-inbox reconcile pool, so a pull scheduled by a write never queues behind a
reconcile that may hold a slot for minutes; it is coalesced per inbox+role and
is best-effort: it never blocks or fails the write, and a miss is still covered
by the normal cadence. An `ambiguous` or `failed` append pulls nothing (nothing
was confirmed).

An IMAP append that reports a UID (UIDPLUS) also carries the destination
folder's UIDVALIDITY, so the confirmed handoff writes the placed draft's
metadata row into the cached index directly, with no round trip: the row is in
the local read model the moment publication settles and the pull only confirms
it. The standalone Drafts view lists those placed drafts as ordinary drafts in
one list with the drafts Mammoth Mail still holds: the same row, the same editor
and the same delete button, because a placed draft is the operator's draft
wherever they open it.

A placed draft is edited through the connected mailbox, not copied back. The
editor fetches its body live (nothing is archived, so the draft consumes no
account storage), and a save writes it to the provider: an Outlook draft is
patched in place, a Gmail draft is replaced through `drafts.update`, and an IMAP
draft is appended under the same Message-ID with the previous copy deleted
afterwards, so a failure between the two leaves a duplicate the folder pull
reconciles by Message-ID rather than a lost draft. The editor carries a change
marker built from the copy it loaded; a save whose marker no longer matches the
server's copy is refused, because the operator's own mail client autosaves a
draft and a silent overwrite would discard that work. Attachments are carried
through a save unchanged rather than edited here. Sending stays in the operator's
own client: the compose page offers no Send for a placed draft, and Mammoth Mail
never sends one.

### Sync cadence (per-inbox) and the manual refresh
Each standalone inbox carries two optional overrides (`inboxes.remote_poll_seconds`,
`inboxes.remote_full_sync_minutes`; NULL inherits the process default, clamped to
the model minimums). The quick interval governs the fallback poll when the server
does not advertise IDLE, and it is the only delivery path for a provider mailbox
with no push; IDLE-capable servers still deliver new mail instantly. Its floor is
one minute, equal to the process default, so an override can only slow a mailbox
down (a sub-minute value stored before the floor moved off 15s is clamped up on
read). A stored 0 is an explicit "no quick poll": the inbox relies on push (IMAP
IDLE or an active Microsoft webhook) and the full sync, and the worker skips both
its watcher quick poll and the demand coalescing onto it. The full interval governs
how often the deep reconcile runs (previously the
worker re-ran it roughly every minute). Both are reported by
`GET /v1/inboxes/{id}/remote` (`poll_seconds`, `full_sync_minutes`) for every
standalone provider — IMAP, Google and Microsoft — so a client sees one unit per
field. On the Identity tab they are edited from the sync schedule block, which is
shown for every standalone inbox — including a provider-connected one — as whole
minutes for the poll and minutes for the full sync; entering 0 turns the poll off.

Microsoft uses the same split: the quick pass applies only the Inbox folder's
stored delta cursor (no folder-tree enumeration), and the deep reconcile runs on
the full interval. While a Microsoft push subscription is active, the quick poll
is dropped for the full interval as a safety net (a notification wakes the quick
pass immediately); if push is unavailable, the quick poll applies.

Client-driven detection (the events stream, events/messages/thread reads, the
long-poll waits and the reload button) is coalesced onto each inbox's quick
interval: at most one demand pass per inbox per interval, shared by all callers.
A manual reload always runs. The stream's own tick is a coarse nudge, not a sync
rate.

### Failure backoff

A failed automatic pass does not leave the mailbox retrying at its configured
cadence. The worker keeps an in-memory per-inbox tally of consecutive failed
automatic passes and the instant its next retry is allowed; the wait is the
inbox's own quick-poll cadence, doubling per consecutive failure and capped at 10
minutes, shortened by a stable per-inbox fraction of up to 20% so the retry lands
just before the matching poll tick rather than a full interval after it. While
that instant is in the future every automatic pass for the inbox is skipped — the
poll tick, client demand, an IDLE or push wake-up — while an explicitly manual
pass still runs. One successful pass clears the tally, and a successful manual
pass counts, so a mailbox that recovers returns to its cadence immediately.

The state is process-local on purpose: a restart clears it and tries every
mailbox once. Nothing durable depends on it, and a failed pass leaves the fetch
cursor untouched, so a delayed retry only delays discovery and never loses mail.
A permanent failure (a rejected grant, a refused password) backs off the same way
and is still surfaced by the connector's own disconnected state; the cap bounds
how long that looks like silence.

`POST /ui/inboxes/{id}/sync` is the toolbar's square reload button. It runs the
fast new-mail detection/index, re-syncs the headers of the messages currently on
screen (so read/flag changes show immediately), and redirects back to the same
view. It requires only Read on the inbox (it performs no remote mutation) and is
shown to every user on a standalone inbox. It deliberately does **not** schedule
the deep reconcile: that concurrent rebuild could transiently empty a folder.
The deep reconcile runs on the worker's own cadence.

### Conservative prune (metadata durability)
A reconcile never deletes cached message metadata against a partial view. A
`UIDVALIDITY` change does not delete a folder's rows up front; the stale-
generation rows are removed only once a **complete** new-generation snapshot
proves them obsolete (they remain visible, and readable, until then). Folder
discovery never prunes a remote folder that still holds cached messages, and an
empty discovery prunes nothing. This keeps recent mail in the list across a
transient scope/`LIST` shortfall or a generation flip.

### Assistant handling modes, drafts, notify (`internal/app/draft_workflow.go`,
`draft_handoff.go`, `remote_worker.go`, `control.go`)
- **`LocalApproval`** (a domain inbox's preset and default): the in-product
  approval workflow; the approval email carries the one-time token and the frozen
  `From`.
- **`RemoteDraft`** (a standalone inbox's default): a one-way handoff that
  appends the frozen draft to the connected remote Drafts folder. Mammoth Mail
  never sends it and sends no notification email. The frozen draft carries the
  correlation header used to verify publication. Once publication is confirmed
  the placed draft is recorded in the local index and the Drafts folder is
  pulled immediately (see "Immediate folder pull after a confirmed write"), so
  the standalone Drafts view shows it read-only without waiting for a sync.
- The mode is snapshotted onto each request at creation, so an inbox setting
  change never affects an in-flight request. A standalone inbox can be switched
  to `LocalApproval` (its approver identity is matched against the message
  `From`; see the accepted risk below). `RemoteDraft` is a standalone-only mode:
  a domain inbox cannot be set to it (the write is rejected, and a legacy domain
  row stored as `remote_draft` normalizes back to the kind default on read), and
  `requestRemoteDraft` requires `kind=standalone`. A remote Drafts folder that
  does not exist is not a request-time refusal: the remote server refuses the
  append and the handoff settles terminally as `failed` (see "Settlement").
- **Publication and Sent-copy are separate state machines.** A
  handoff's publication state (`pending`/`published`/`ambiguous`/`failed`) is
  independent of its Sent-copy, which is a separate durable job that never
  re-runs the SMTP send. Publication never claims guaranteed
  exactly-once: an append whose result cannot be verified is `ambiguous`, not a
  blind retry.
- **A handoff's outcome is exposed on the Draft response and in a history
  listing.** `model.Draft.Handoff` (`AssistantHandlingRequest`) carries the
  immutable handoff id plus the publication state, populated on
  draft retrieval (`internal/store/drafts.go`), and `GET
  /v1/inboxes/{id}/handoffs` lists the inbox's handoffs newest first, **retaining
  terminal records** (`published`, `ambiguous`, `failed`) even after the local
  draft has been cleaned up. The handoff events
  (`draft.handoff_requested`/`_published`/`_ambiguous`/`_failed`) carry the same
  non-secret fields. A handoff never queues a notification job and never sends a
  notification email; the web UI exposes no handoff surface at all.
- **Settlement is automatic, bounded and never a blind retry.** A handoff that
  publishes is cleaned up. A terminal outcome (a permanent append failure — a
  remote refusal that cannot resolve itself, such as a destination folder that
  does not exist or a server that refuses the operation — an unverifiable append
  after the bounded attempt budget, or more than one remote match) **unfreezes
  its local draft** so it is never trapped now that no resolve
  or retry UI remains: the human acts on the draft directly. An append is
  **never automatically retried** once terminal — an `ambiguous` outcome is not
  re-appended (a second copy could be created). A **transient verification
  failure** (a lookup error after an unconfirmed append) is *not* terminal: the
  handoff stays pending and the next pass re-verifies by lookup (never a blind
  re-append), bounded by `maxHandoffAppendAttempts`. A retry of a missing frozen
  file verifies by lookup instead of re-appending different bytes.
- **A failed handoff does not block the rest of the queue.** Each worker pass
  visits pending handoffs in `(requested_at, id)` order, including tied timestamps,
  and counts one attempt per visited handoff. Transient failures wait until the
  next pass while later handoffs, including other accounts' handoffs, proceed.
- **Effective-mode controls.** `GET /v1/inboxes/{id}/authoring` reports the
  effective `mode`, the kind `default_mode`, whether the inbox `standalone`, and
  `approver_enabled` — which is true exactly when the effective mode is
  `local_approval` (a `remote_draft` inbox has no approver, regardless of
  kind). Setting a standalone inbox to `remote_draft` (via `PUT /authoring`, the
  inbox edit form, or `PATCH /v1/inboxes/{id}`) clears any stored approver. A
  domain inbox is preset to `local_approval`: `PUT /authoring` rejects
  `remote_draft` for a domain inbox with `400`, and the UI hides the mode
  selector for a domain inbox rather than offering it. The legacy notify fields
  are retained but have no effect.

### Remote detection and approval (`internal/app/remote_worker.go`, `control.go`)
- `RemoteWorker` watches each remote-configured standalone inbox (IDLE with a
  bounded polling fallback), records exactly one durable arrival per genuinely
  new message, and emits a durable event before any fan-out. The first pass
  establishes a baseline without emitting, so enabling the watcher never floods.
  Both reads are bounded and correct on a folder larger than one search page: the
  baseline reads the true maximum UID with a newest-first single-UID search, and
  each incremental pass fetches the oldest new UIDs with an IMAP-native
  `(cursor+1):*` search (`SearchQuery.AfterUID`), never the whole folder and never
  the oldest page in place of the newest.
- **Event entity ids for remote mail are the arrival id, and the canonical read
  resolves it.** A remote arrival event's `entity_id` is the durable arrival id,
  which is deliberately distinct from the cached-metadata id (detection is
  independent of, and may run before, the metadata reconcile). The canonical read
  surface resolves an arrival id to its metadata row — materializing the row from
  the arrival's durable header fields when the reconcile has not yet run — so a
  client that follows an event straight into `GET /v1/messages/{id}` (or the
  common read) always resolves the message. An arrival whose recorded UIDVALIDITY
  has since changed cannot be resolved and reports `not_found`.
- A standalone approval control message is handled by
  `Service.HandleRemoteApprovalControl`, which matches the message's `From`
  address directly against the nominated approver plus the single-use token.
  There is no provider envelope attestation on this path; see the accepted risk
  in `SECURITY.md`.

## 4. HTTP / API (`internal/httpapp`, `internal/apispec`)

- `internal/httpapp/mailbox_access.go` is the single local/remote dispatch: it
  resolves an inbox to a `mailboxBackend` (`routed` = standalone/remote) and
  every `/v1` read/mutation branches on capability, never on a transport type.
- Common routes (`internal/httpapp/standalone_api.go`) return the shared envelope
  `{items, next_cursor, completeness, errors}` for folders, messages, threads,
  search and labels, on both inbox kinds.
- **One native message item schema (D109).**
  `internal/httpapp/message_response.go` owns the API projection for local and
  remote messages, across inbox-scoped/account-wide lists, search, thread
  messages, detail reads, and message results from sends/mutations. OpenAPI's
  `Message` schema defines a stable required core with availability-based optional
  fields; `inbox_kind` and `provider` identify the backend without changing
  the item schema. The internal read model carries optional mailbox metadata
  through `model.Message.ReadMetadata` instead of dropping it in UI projections.
  Lists/search/thread messages omit bodies for all inbox kinds; details carry
  plain text and sanitized HTML. Known false flags remain present; unknown
  status/spam/creation time stay absent. Direction is consistently
  `inbound`/`outbound`/`unknown` under the shared recorded/role-evidence policy
  (D110), and unknown-direction replies require explicit recipients.
  `message_transport` names local delivery transport or equals `provider` for a
  connected inbox. Public IMAP UIDs are removed, including event/webhook/relay
  metadata. `snippet` is always a bounded string, with `"-"` for unavailable
  previews. New local previews are cached, and new ordinary
  IMAP arrivals are queued for bounded background prefix reads in the existing worker;
  existing mail is not back-generated. `created_at` is never replaced
  by `indexed_at`, which may advance on header refresh. See `docs/API.md` §4.
- **One location, one additive label set (D151).**
  `internal/httpapp/message_response.go` projects a message's location as
  `folder_id` (one stable Mammoth Mail folder id, `null` when there is none) and
  its labels as the additive `label_ids` (`tag:Name` only, empty for IMAP).
  A folder is never a label: the `folder:<id>` catalogue identity and the
  exclusive/system label classification are gone. Gmail's overlapping native
  system labels collapse to one deterministic folder (Trash, Spam, Drafts,
  Inbox, Sent; first match wins), and a Gmail inbox exposes exactly those five
  system destinations — no All Mail, no virtual folder, no derived Archive
  view. Outlook and IMAP additionally expose custom physical folders. A domain
  inbox's internal archive and retained legacy custom folders project
  `folder_id: null`; legacy custom-folder organisation becomes additive labels
  without changing the retained original folder relationships. The legacy
  `mailbox_id` and `folder_path` fields now describe
  that same canonical folder and are omitted when there is none. Folder CRUD is
  provider-scoped (domain and Gmail have no custom folders), label operations
  are refused on IMAP, and a `folder:` label id is refused everywhere.
  See `docs/API.md` §3b.
- **Account-wide listings merge sources rather than concatenate inboxes.**
  `internal/httpapp/mailbox_merge.go` resumes each source through its native
  keyset or provider continuation, carried inside an opaque `commonCursor`.
  Message/search pages select the newest available source head without
  reordering an individual provider's results: provider tie-breaking need not
  match Mammoth Mail IDs, and sorting a provider window then resuming its native
  cursor could skip unreturned messages. Local message/search ordering uses
  received time (creation time if unavailable), then ID. Thread merging also
  carries a global stable key. A source failure is recorded per-inbox and never
  fails the account-wide page; a single-inbox request reports its source failure.
  Provider ordering remains provider-defined; pagination is not a frozen snapshot
  when mail changes between requests.
- **One pagination input for native mailbox listings.** Both inbox-scoped and
  equivalent `?inbox=` message/thread/search routes use the same handlers.
  Continue with `before=<next_cursor>` and unchanged filters. Tokens are opaque,
  not dates or IMAP UIDs; the old standalone search `cursor` input is rejected
  with an instruction to use `before`. See `docs/API.md` §3a for the capability
  matrix and §6 for the portable search boundary.
- **Search and filtered lists continue correctly under local filtering.**
  Because the remote source cannot express every local filter (notably
  `has_attachment`), the merge and the scoped remote list pull successive raw
  pages until enough matches are collected or the source is exhausted, resuming
  from each returned item's own native cursor (`SearchRemoteResult.NextCursor`
  for search; the metadata id for a list). They never stop at the first
  filtered-out window, so older matching mail is not hidden behind a page of
  non-matches. When a bounded scan reaches its per-request page cap without
  finding a match, it carries a **scan continuation** (`commonCursor.Scan`, or the
  returned `next_cursor` for the scoped list) so the next request resumes deeper
  instead of silently omitting a match beyond the cap. Completeness describes
  source coverage, not the existence of a next page: completed indexes/provider
  enumerations can be `complete`; known incomplete coverage or source failures
  are `partial`; indeterminate coverage is `unknown`. Remote participation alone
  does not force `partial`.
- Routes are registered in `internal/httpapp/server.go`; the API reference is a
  generated artifact (`make docs`) and `tests/unit/apispec` guards its counts.
  The external-alias UI/API/routes/schemas are removed with no compatibility
  shim.

## 5. Known limitations

- **Progressive backfill, with a 500k UID snapshot ceiling.** Ordinary large
  folders are backfilled to `complete` over successive passes via the persisted
  per-folder cursor; the 2000-message batch is a per-pass bound, **not** a
  permanent cap. The one hard ceiling is `remoteUIDSetCap = 500000`: a folder
  whose complete UID set exceeds it is indexed newest-window-only, prune is
  skipped, and it stays `partial` (never falsely `complete`). Do not describe a
  status that is `partial` as complete.
- **Remote bodies are transient, and the common GET has no offline fallback.**
  Only header/thread/folder metadata is cached. A body or attachment is fetched
  live per request and never archived; if the connector is unreachable the common
  single-message GET answers `503` rather than serving cached metadata as the
  body.
- **Remote metadata is quota-charged, and the cap stops indexing rather than
  erroring.** The stored metadata bytes count against the account and per-inbox
  storage quota (the remote-reported `size_bytes` is excluded). Because metadata
  is a derivative cache, reaching the cap does **not** return `ErrQuota`: the
  reconcile stops admitting new rows, leaves the folder `partial`, and resumes
  once room frees up (purge/reset). Existing cached rows are never evicted.
  Single-message upserts return `store.ErrRemoteMetadataQuota` when they would
  grow past the cap.
- **Shared/Other namespaces are excluded, and an empty-prefix namespace is
  conservative.** A personal scope never reaches the server's Shared or Other
  namespaces. On a server with no discoverable personal namespace the scope falls
  back to the explicit root (`INBOX`) and its children, so a top-level sibling
  requires setting an explicit root — see the setup note in §1.
- **Provider Trash expiry is the provider's concern.** The local retention
  sweeper touches only locally-persisted messages; a remote Trash folder's
  server-side expiry is never swept locally.
- **Deployment policy for `RemoteSecurityPlain`** is enforced by the runtime
  layer, not the model: the standalone UI warns before a plaintext binding is
  saved (on the create dialog and the connection-settings page), plain is never
  auto-selected, and a connector never downgrades at runtime.
- **Submission does not validate local recipients.** Neither SMTP submission
  nor the API send path checks that a recipient on an operated domain
  resolves to a local inbox, alias, or catch-all (the inbound MX edge does
  reject unknown local-parts at `RCPT TO`). All sends go out through the
  domain's configured sending connector, and a domain registered here for
  sending may be split-hosted, with its mailboxes elsewhere — so the
  connector/provider remains the authority on recipient validity. Mail to an
  address on an operated domain with no local inbox may therefore be
  delivered externally or bounce at the provider/MX rather than being
  refused at submission. This is accepted behaviour, not an oversight to
  "fix" with a local existence check.
