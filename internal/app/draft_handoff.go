package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/dellarb/mammothmail/internal/idgen"
	"github.com/dellarb/mammothmail/internal/mailparse"
	"github.com/dellarb/mammothmail/internal/model"
	"github.com/dellarb/mammothmail/internal/safepath"
	"github.com/dellarb/mammothmail/internal/store"
)

// HandoffOutcome is the result of a remote Drafts append. A publisher never
// claims guaranteed exactly-once delivery: Confirmed is true only when the
// destination is known (an APPENDUID was reported, or a follow-up lookup found
// the appended draft). When Confirmed is false and err is nil the caller must
// treat the result as ambiguous, not as success and not as a blind retry.
type HandoffOutcome struct {
	// Confirmed reports that the appended draft was located on the remote server.
	Confirmed bool
	// Found reports that at least one remote match exists. It distinguishes a
	// definitive "not present" (Found=false, Confirmed=false) from "present but
	// ambiguous" (Found=true, Confirmed=false, Ambiguous=true), which the retry
	// decision depends on.
	Found bool
	// Ambiguous reports more than one remote match. A retry must not append when
	// Ambiguous is set: a second copy could be created.
	Ambiguous bool
	// RemoteUID is the appended message's UID when the server reported one, else
	// zero.
	RemoteUID uint32
	// UIDValidity is the destination folder's UIDVALIDITY as the append reported
	// it, when the server answered the APPEND with a UIDPLUS response. It is the
	// generation half of the cached index's locator key, so a caller can record
	// the appended draft locally without a folder round trip. Zero when unknown.
	UIDValidity uint32
	// RemoteFolder is the folder the draft was appended to.
	RemoteFolder string
}

// HandoffPublisher publishes a RemoteDraft handoff to a standalone inbox's
// connected remote server. The production implementation is
// RemoteHandoffPublisher (backed by the IMAP transport), installed by
// InstallRemoteBridges; tests use a deterministic fake.
//
// Append appends the frozen raw MIME to the inbox's remote Drafts folder with the
// stable handoff correlation header set, and reports whether the append was
// confirmed. When the server does not report an APPENDUID and confirmation is
// uncertain, Append returns Confirmed=false, err=nil; the caller then calls
// Lookup to verify by handoff id and Message-ID before deciding between Published
// and Ambiguous.
type HandoffPublisher interface {
	Append(ctx context.Context, inboxID string, raw []byte, messageID, handoffID string) (HandoffOutcome, error)
	// Lookup searches the inbox's remote Drafts folder for a previously appended
	// handoff by its stable handoff id (falling back to the Message-ID), returning
	// Confirmed=true with the locator when exactly one match exists.
	Lookup(ctx context.Context, inboxID, handoffID, messageID string) (HandoffOutcome, error)
}

// SetHandoffPublisher installs the remote-Drafts publisher. It is called once at
// startup by cmd/server when the remote integration is available. It sets the
// single bridge on this Service (never a global).
func (s *Service) SetHandoffPublisher(p HandoffPublisher) { s.HandoffPublisher = p }

// handoffFolderRole is the remote folder role a RemoteDraft handoff targets.
const handoffFolderRole = model.FolderRoleDrafts

// requestRemoteDraft creates a one-way handoff of a frozen draft to the inbox's
// connected remote Drafts folder. It requires Assistant or Owner on the inbox.
// The frozen raw MIME (with the handoff correlation header) is written once and
// is immutable; the worker appends it. The draft is never sent by Mammoth Mail, and
// no notification email is sent.
func (s *Service) requestRemoteDraft(ctx context.Context, p model.Principal, d model.Draft) (model.Draft, error) {
	to, err := cleanAddresses(d.To)
	if err != nil {
		return model.Draft{}, err
	}
	if len(to) == 0 {
		return model.Draft{}, fmt.Errorf("recipient required")
	}
	if strings.TrimSpace(d.Text) == "" && strings.TrimSpace(d.HTML) == "" {
		return model.Draft{}, fmt.Errorf("message body is required")
	}
	inbox, err := s.Store.GetInboxInternal(ctx, p.AccountID, d.InboxID)
	if err != nil {
		return model.Draft{}, err
	}
	if inbox.Kind != model.InboxKindStandalone {
		return model.Draft{}, store.ErrHandoffUnsupported
	}
	atts, err := s.Store.ListDraftAttachments(ctx, p, d.ID)
	if err != nil {
		return model.Draft{}, err
	}
	atts, err = s.ensureAttachmentHashes(ctx, p.AccountID, d.ID, atts)
	if err != nil {
		return model.Draft{}, err
	}
	contentHash := draftContentHash(d, atts)

	// The remote Drafts folder is resolved from the inbox's folder map up front
	// so publication is deterministic even if the folder is renamed locally later.
	folder, ferr := s.Store.GetSystemFolder(ctx, p.AccountID, d.InboxID, handoffFolderRole)
	if ferr != nil || strings.TrimSpace(folder.Path) == "" {
		return model.Draft{}, fmt.Errorf("%w: this inbox has no remote Drafts folder", store.ErrHandoffUnsupported)
	}

	handoffID := idgen.New("hnd")
	messageID := fmt.Sprintf("<%s@%s>", strings.TrimPrefix(idgen.New("msg"), "msg_"), domainOf(inbox.Address))
	// Freeze the exact bytes that will be appended. The handoff header and the
	// Message-ID travel with the frozen copy, so the remote draft is correlatable
	// and the handoff's own notification can be excluded from future detection.
	raw, err := s.buildHandoffMIME(ctx, inbox, d, atts, messageID, handoffID)
	if err != nil {
		return model.Draft{}, err
	}
	if int64(len(raw)) > s.Config.MaxMessageBytes {
		return model.Draft{}, fmt.Errorf("draft exceeds the maximum message size")
	}
	path := s.handoffPath()
	if err = os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return model.Draft{}, err
	}
	if err = os.WriteFile(path, raw, 0o600); err != nil {
		return model.Draft{}, err
	}
	rel, _ := filepath.Rel(s.Config.DataDir, path)

	_, events, err := s.Store.CreateAssistantHandling(ctx, p, store.AssistantHandlingInsert{
		DraftID:      d.ID,
		InboxID:      d.InboxID,
		Mode:         model.AuthoringRemoteDraft,
		ContentHash:  contentHash,
		HandoffID:    handoffID,
		MessageID:    messageID,
		RemoteFolder: folder.Path,
		RawPath:      filepath.ToSlash(rel),
		SizeBytes:    int64(len(raw)),
	})
	if err != nil {
		_ = os.Remove(path)
		return model.Draft{}, err
	}
	s.publishAll(events)
	// The handoff is durably queued: ask the outbox for an immediate pass so the
	// append starts now rather than on the next poll tick. Handoff publication is
	// the first step of a delivery pass, so the draft is placed, indexed and
	// visible without a tick's delay.
	s.wakeOutbox()
	return s.Store.GetDraft(ctx, p, d.ID)
}

// PublishHandoffs publishes due remote-draft handoffs through the injected
// HandoffPublisher. It is called by the outbox worker. When no publisher is
// injected (a deployment that wired no remote integration, or a test) it is a
// no-op: a handoff stays queued rather than being failed.
func (s *Service) PublishHandoffs(ctx context.Context) {
	if s.HandoffPublisher == nil {
		return
	}
	// Advance past failures so every handoff gets one attempt per pass.
	var after model.AssistantHandlingRequest
	for {
		if err := ctx.Err(); err != nil {
			return
		}
		r, ok, err := s.Store.ClaimNextHandoff(ctx, after.RequestedAt, after.ID)
		if err != nil {
			s.Log.Error("handoff claim", "error", err)
			return
		}
		if !ok {
			return
		}
		after = r
		s.publishOneHandoff(ctx, r)
	}
}

// publishOneHandoff appends one handoff's frozen draft to the remote Drafts
// folder and settles its publication state. It never claims guaranteed
// exactly-once: when the append is not confirmed and the follow-up lookup cannot
// verify, it records the explicit ambiguous state instead of retrying blindly.
func (s *Service) publishOneHandoff(ctx context.Context, r model.AssistantHandlingRequest) {
	acct := s.accountForHandoff(ctx, r)
	if acct == "" {
		s.Log.Warn("handoff account unresolved", "handoff_id", r.HandoffID)
		return
	}
	inbox, err := s.Store.GetInboxInternal(ctx, acct, r.InboxID)
	if err != nil {
		s.settleHandoffError(ctx, acct, r, err)
		return
	}
	rawPath, err := safepath.Join(s.Config.DataDir, r.RawPath)
	if err != nil {
		s.settleHandoffError(ctx, acct, r, err)
		return
	}
	raw, err := os.ReadFile(rawPath)
	if err != nil {
		// The frozen file is missing: the append cannot be reproduced and must
		// not be retried with different bytes. Verify by lookup and settle.
		s.verifyHandoffByLookup(ctx, acct, r, inbox)
		return
	}
	// A prior pass may already have appended this handoff (the append succeeded
	// but its APPENDUID/reply was lost). Verify by lookup before a second append
	// so a retry after a transient verification failure cannot create a duplicate
	// draft. r.Attempts > 1 means this handoff has been claimed at least once
	// before this pass.
	if r.Attempts > 1 {
		outcome, lerr := s.HandoffPublisher.Lookup(ctx, inbox.ID, r.HandoffID, r.MessageID)
		switch {
		case lerr != nil:
			// Verification is temporarily impossible: stay pending and re-verify
			// on the next pass, bounded by the append-attempt budget.
			s.deferHandoffRetry(ctx, acct, r)
			return
		case outcome.Confirmed:
			s.settleHandoffPublished(ctx, acct, r, outcome, nil)
			return
		case outcome.Ambiguous:
			s.markHandoffAmbiguous(ctx, acct, r, "more than one remote draft matched this handoff")
			return
		}
		// Definitively not present: fall through and append.
	}
	outcome, err := s.HandoffPublisher.Append(ctx, inbox.ID, raw, r.MessageID, r.HandoffID)
	if err != nil {
		s.settleHandoffError(ctx, acct, r, err)
		return
	}
	if !outcome.Confirmed {
		// The server did not report an APPENDUID: verify by lookup before
		// declaring success. An inconclusive lookup is an explicit ambiguous
		// state, never a retry that could append a duplicate.
		s.verifyHandoffByLookup(ctx, acct, r, inbox)
		return
	}
	s.settleHandoffPublished(ctx, acct, r, outcome, raw)
}

// accountForHandoff resolves the account id that owns a handoff record by way of
// its inbox.
func (s *Service) accountForHandoff(ctx context.Context, r model.AssistantHandlingRequest) string {
	if r.InboxID == "" {
		return ""
	}
	acct, err := s.Store.InboxAccountID(ctx, r.InboxID)
	if err != nil {
		return ""
	}
	return acct
}

// verifyHandoffByLookup confirms a handoff whose append did not report a
// destination by searching the remote Drafts folder for the handoff marker. It
// records Published when exactly one match is found and Ambiguous otherwise.
func (s *Service) verifyHandoffByLookup(ctx context.Context, accountID string, r model.AssistantHandlingRequest, inbox model.Inbox) {
	outcome, err := s.HandoffPublisher.Lookup(ctx, inbox.ID, r.HandoffID, r.MessageID)
	if err != nil {
		// A transient lookup failure is not a definitive outcome: leave the
		// handoff pending so it is retried by lookup (never a blind re-append),
		// bounded by the append-attempt budget.
		s.deferHandoffRetry(ctx, accountID, r)
		return
	}
	if outcome.Confirmed {
		s.settleHandoffPublished(ctx, accountID, r, outcome, nil)
		return
	}
	if outcome.Ambiguous {
		s.markHandoffAmbiguous(ctx, accountID, r, "more than one remote draft matched this handoff")
		return
	}
	// The append command was accepted but the draft cannot be located and no
	// other copy exists. Recording ambiguous (rather than re-appending) avoids
	// duplicating a draft that may exist but is not yet searchable.
	s.markHandoffAmbiguous(ctx, accountID, r, "append result could not be verified on the remote server")
}

// deferHandoffRetry leaves a handoff pending after a non-definitive verification
// failure, so the next pass re-verifies by lookup and never re-appends blindly.
// After the bounded attempt budget it becomes terminally ambiguous.
func (s *Service) deferHandoffRetry(ctx context.Context, accountID string, r model.AssistantHandlingRequest) {
	if r.Attempts >= maxHandoffAppendAttempts {
		s.markHandoffAmbiguous(ctx, accountID, r, "handoff verification did not complete within the retry budget")
		return
	}
	if err := s.Store.RecordHandoffError(ctx, accountID, r.ID, "handoff verification pending"); err != nil {
		s.Log.Warn("record handoff verification attempt", "handoff_id", r.HandoffID, "error", err)
	}
}

// markHandoffAmbiguous records the explicit ambiguous publication state and
// publishes its event. An ambiguous handoff is never automatically re-appended;
// the local draft is unfrozen so it is not trapped with no way to act on it.
func (s *Service) markHandoffAmbiguous(ctx context.Context, accountID string, r model.AssistantHandlingRequest, reason string) {
	ev, err := s.Store.MarkHandoffAmbiguous(ctx, accountID, r.ID, reason)
	if err != nil {
		s.Log.Warn("mark handoff ambiguous", "handoff_id", r.HandoffID, "error", err)
		return
	}
	s.publishEventPtr(ev)
}

// settleHandoffPublished records a confirmed publication, then queues the local
// draft's cleanup (its content is now durably on the remote server). Cleanup is
// best-effort here and retried by the sweep; the workflow state is retained.
//
// raw is the exact frozen MIME that was appended, when the caller still holds it.
// It lets the confirmed append's own UID/UIDVALIDITY seed the inbox's cached
// remote index immediately, so the placed draft is in the local read model at the
// moment publication settles instead of waiting for the folder pull. A nil raw
// (the lookup-confirmed path, where the frozen file was already gone) skips the
// seed and leaves the pull to record it.
func (s *Service) settleHandoffPublished(ctx context.Context, accountID string, r model.AssistantHandlingRequest, outcome HandoffOutcome, raw []byte) {
	ev, err := s.Store.MarkHandoffPublished(ctx, accountID, r.ID, outcome.RemoteUID)
	if err != nil {
		s.Log.Warn("mark handoff published", "handoff_id", r.HandoffID, "error", err)
		return
	}
	s.publishEventPtr(ev)
	s.recordPlacedDraftIndex(ctx, accountID, r, outcome, raw)
	if err := s.Store.CleanupPublishedHandoffLocalDraft(ctx, accountID, r.ID); err != nil {
		s.Log.Warn("cleanup published handoff local draft", "handoff_id", r.HandoffID, "error", err)
	}
	// The append is confirmed on the remote server, but the cached index of the
	// target folder stays stale until the next deep pass. Ask the remote bridge to
	// pull just that folder so the placed draft is visible immediately. The
	// publication is already settled, so a missing bridge or a failed pull can
	// never affect it.
	s.requestRoleFolderRefresh(accountID, r.InboxID, handoffFolderRole)
}

// recordPlacedDraftIndex seeds the inbox's cached remote index with the draft a
// confirmed append just placed. The append's own UIDPLUS answer carries the
// destination folder's UIDVALIDITY and the assigned UID — the index's locator key
// — so the row can be written with no provider round trip and is in the local
// read model the instant publication settles. A later folder pull upserts the
// same key, so this can never duplicate the row; it only closes the window in
// which the placed draft was on the server but absent from every local view.
//
// It is deliberately best-effort: publication is already settled and the folder
// pull remains the backstop, so a quota refusal or an unparseable frozen message
// is logged and dropped rather than surfaced.
func (s *Service) recordPlacedDraftIndex(ctx context.Context, accountID string, r model.AssistantHandlingRequest, outcome HandoffOutcome, raw []byte) {
	if len(raw) == 0 || outcome.RemoteUID == 0 || outcome.UIDValidity == 0 || strings.TrimSpace(outcome.RemoteFolder) == "" {
		return
	}
	in, err := remoteDraftIndexInput(raw, outcome.RemoteFolder, outcome.UIDValidity, outcome.RemoteUID)
	if err != nil {
		s.Log.Debug("parse placed draft for remote index", "handoff_id", r.HandoffID, "error", err)
		return
	}
	if _, err := s.Store.UpsertRemoteMessage(ctx, accountID, r.InboxID, in); err != nil {
		s.Log.Debug("seed placed draft into remote index", "handoff_id", r.HandoffID, "error", err)
	}
}

// draftSnippet reduces a text body to a one-line list snippet, bounded so a
// metadata row stays small no matter how long the draft is.
func draftSnippet(text string) string {
	const limit = 200
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return ""
	}
	out := []rune(strings.Join(fields, " "))
	if len(out) > limit {
		out = out[:limit]
	}
	return strings.TrimSpace(string(out))
}

// settleHandoffError classifies an append failure. A permanent error is
// terminal; anything else leaves the handoff Pending so it is retried, because
// the append is verified by lookup and never blindly duplicated.
func (s *Service) settleHandoffError(ctx context.Context, accountID string, r model.AssistantHandlingRequest, err error) {
	// A permanent error, or one that has exhausted the bounded retry budget, is
	// terminal: bounded retries keep a persistent transient fault from growing the
	// pending queue without limit.
	if isPermanentHandoffError(err) || r.Attempts >= maxHandoffAppendAttempts {
		if ev, ferr := s.Store.MarkHandoffFailed(ctx, accountID, r.ID, publicHandoffError(err)); ferr == nil {
			s.publishEventPtr(ev)
		}
		return
	}
	if rerr := s.Store.RecordHandoffError(ctx, accountID, r.ID, publicHandoffError(err)); rerr != nil {
		s.Log.Warn("record handoff attempt", "handoff_id", r.HandoffID, "error", rerr)
	}
}

// maxHandoffAppendAttempts bounds how many transient append attempts a handoff
// makes before it is terminally failed. Without a bound a persistent transient
// fault (for example a server that always times out) would retry the append
// forever; the bound keeps the pending queue from growing without limit.
const maxHandoffAppendAttempts = 8

// isPermanentHandoffError reports whether an append error is terminal.
func isPermanentHandoffError(err error) bool {
	if errors.Is(err, store.ErrHandoffUnsupported) || errors.Is(err, store.ErrForbidden) || errors.Is(err, store.ErrNotFound) {
		return true
	}
	// A definitive remote refusal is terminal too: a destination folder that does
	// not exist cannot appear by waiting, and a server that refuses the operation
	// will refuse it again. Treating these as transient is what turned a refusal
	// into eight pointless retries and then an ambiguous state — the one outcome
	// an operator cannot act on. The kinds are the transport's own vocabulary:
	// not_found is "the destination does not exist", forbidden is "refused".
	// An authentication failure is deliberately not here: a login refusal can be
	// transient, and after an accepted append it says nothing about whether the
	// draft landed.
	var mb *model.MailboxError
	if errors.As(err, &mb) {
		switch mb.Kind {
		case model.ErrKindNotFound, model.ErrKindForbidden:
			return true
		}
	}
	return false
}

// publicHandoffError returns a safe description of a handoff failure. It never
// includes credential material or a raw provider response body.
func publicHandoffError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, store.ErrHandoffUnsupported) {
		return "remote draft handoff is not available for this inbox"
	}
	// Name the two terminal remote refusals so a settled handoff says what to
	// fix rather than only that something failed.
	var mb *model.MailboxError
	if errors.As(err, &mb) {
		switch mb.Kind {
		case model.ErrKindNotFound:
			return "the connected mailbox has no Drafts folder"
		case model.ErrKindForbidden:
			return "the remote server refused the append"
		}
	}
	return "remote draft append failed"
}

// handoffPath returns a fresh path for a handoff's frozen raw MIME. It is kept
// under its own tree so mailbox cleanup never touches it.
func (s *Service) handoffPath() string {
	id := idgen.New("raw")
	return filepath.Join(s.Config.DataDir, "handoff", id[4:6], id[6:8], id+".eml")
}

// buildHandoffMIME renders the frozen raw MIME for a handoff, with the handoff
// correlation header as the first header line. Attachments are embedded so the
// frozen copy is self-contained. It uses the draft builder so Bcc recipients and
// reply headers travel with the stored draft (a draft has no Mammoth Mail envelope).
func (s *Service) buildHandoffMIME(ctx context.Context, inbox model.Inbox, d model.Draft, atts []model.DraftAttachment, messageID, handoffID string) ([]byte, error) {
	parts := make([]mailparse.Attachment, 0, len(atts))
	for i, a := range atts {
		ap, perr := safepath.Join(s.Config.DataDir, a.RawPath)
		if perr != nil {
			return nil, perr
		}
		data, err := os.ReadFile(ap)
		if err != nil {
			return nil, err
		}
		contentType := strings.TrimSpace(a.ContentType)
		if contentType == "" {
			contentType = "application/octet-stream"
		}
		filename := mailparse.SafeAttachmentFilename(a.Filename, i+1, contentType)
		parts = append(parts, mailparse.Attachment{Filename: filename, ContentType: contentType, Content: data})
	}
	from := model.Address{Name: inbox.DisplayName, Address: inbox.Address}
	if strings.TrimSpace(d.FromAddress) != "" {
		from.Address = d.FromAddress
		if strings.TrimSpace(d.FromName) != "" {
			from.Name = d.FromName
		}
	}
	// Resolve the reply source, when there is one, so the stored draft carries a
	// valid In-Reply-To/References and a human sending it replies in-thread. A
	// missing/unresolvable source omits the headers rather than failing the
	// handoff.
	inReply := ""
	var refs []string
	if strings.TrimSpace(d.ReplyToMessageID) != "" {
		if src, rerr := s.resolveSendSource(ctx, inbox.AccountID, d.InboxID, d.ReplyToMessageID); rerr == nil {
			inReply = ensureMessageID(src.RFCMessageID)
			for _, r := range src.References {
				refs = append(refs, ensureMessageID(r))
			}
			if inReply != "" {
				refs = appendUnique(refs, inReply)
			}
		}
	}
	raw, err := mailparse.BuildDraftMessage(mailparse.Address{Name: from.Name, Address: from.Address}, d.To, d.CC, d.BCC, d.ReplyTo, d.Subject, d.Text, d.HTML, messageID, inReply, refs, time.Now().UTC(), parts)
	if err != nil {
		return nil, err
	}
	return injectHandoffHeader(raw, handoffID), nil
}

// injectHandoffHeader inserts the handoff correlation header as the first header
// line of a raw RFC5322 message.
func injectHandoffHeader(raw []byte, handoffID string) []byte {
	if strings.TrimSpace(handoffID) == "" {
		return raw
	}
	header := []byte(model.HandoffHeader + ": " + handoffID + "\r\n")
	out := make([]byte, 0, len(raw)+len(header))
	out = append(out, header...)
	out = append(out, raw...)
	return out
}

// publishEventPtr publishes a single optional event.
func (s *Service) publishEventPtr(ev *model.Event) {
	if ev == nil {
		return
	}
	s.publish(*ev)
}
