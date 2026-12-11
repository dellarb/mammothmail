package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/dellarb/mammothmail/internal/model"
	"github.com/dellarb/mammothmail/internal/safepath"
	"github.com/dellarb/mammothmail/internal/store"
	"github.com/dellarb/mammothmail/internal/transport"
)

var ErrSMTPUnsupported = errors.New("message cannot be submitted")

// SubmitSMTP hands an authenticated submission to the same service operations
// used by the API. Only the SMTP entry point needs a configured provider up
// front, so the API can continue to hold mail while its provider is configured.
func (s *Service) SubmitSMTP(ctx context.Context, p model.Principal, in SendInput) error {
	if p.SMTPClientID == "" || !p.CanAssist(in.InboxID) {
		return store.ErrForbidden
	}
	inbox, err := s.Store.GetInboxInternal(ctx, p.AccountID, in.InboxID)
	if err != nil {
		return err
	}
	if err := checkRecipientPolicy(inbox, in.To, in.CC, in.BCC); err != nil {
		return err
	}
	_, target, err := s.Store.ResolveSendingTarget(ctx, p.AccountID, in.InboxID, "", in.FromAddress)
	if err != nil {
		return err
	}
	// The submission's From display name passes through only when the inbox
	// allows custom From names; when it does, validate it here so a bad name
	// is a clean submission rejection rather than a downstream failure. When
	// the flag is off the name is dropped by the send/draft gates downstream,
	// matching how SMTP names were treated before custom names existed.
	if inbox.AllowCustomFromName && strings.TrimSpace(in.FromName) != "" {
		name, nerr := store.NormalizeCustomFromName(in.FromName)
		if nerr != nil {
			return fmt.Errorf("%w: %s", ErrSMTPUnsupported, nerr.Error())
		}
		in.FromName = name
	}
	if strings.TrimSpace(in.Subject) == "" || len(in.To) == 0 || (strings.TrimSpace(in.Text) == "" && strings.TrimSpace(in.HTML) == "") {
		return fmt.Errorf("%w: a subject, To recipient and body are required", ErrSMTPUnsupported)
	}
	if _, err := outboundAttachments(in.Attachments); err != nil {
		return fmt.Errorf("%w: invalid attachment", ErrSMTPUnsupported)
	}
	owner := p.CanOwn(in.InboxID)
	checkProvider := owner
	if !owner && inbox.Kind == model.InboxKindStandalone && len(in.BCC) > 0 {
		settings, err := s.Store.GetInboxAuthoringSettings(ctx, p, inbox.ID)
		if err != nil {
			return err
		}
		checkProvider = settings.Mode == model.AuthoringLocalApproval
	}
	if checkProvider {
		cfg, err := s.Store.SendingConfigForTarget(ctx, p.AccountID, in.InboxID, target)
		if err != nil && (owner || !errors.Is(err, store.ErrNoProvider)) {
			return err
		}
		provider, ok := transport.LookupOutbound(cfg.Provider)
		if !ok && owner {
			return store.ErrNoProvider
		}
		if limit := transport.MaxEnvelopeRecipients(provider); limit > 0 && len(uniqueEnvelopeRecipients(in.To, in.CC, in.BCC)) > limit {
			return fmt.Errorf("%w: provider recipient limit exceeded", ErrSMTPUnsupported)
		}
		if len(in.BCC) > 0 && !transport.SupportsEnvelopeBCC(provider) {
			return fmt.Errorf("%w: provider cannot deliver blind recipients", ErrSMTPUnsupported)
		}
	}
	if owner {
		_, err = s.Send(ctx, p, in, "")
		return err
	}

	// Clean up a partial SMTP draft so a temporary response can be retried.
	draft, err := s.Store.CreateDraft(ctx, p, model.Draft{
		InboxID: in.InboxID, FromAddress: in.FromAddress, FromName: in.FromName,
		To: in.To, CC: in.CC, BCC: in.BCC, ReplyTo: in.ReplyTo,
		Subject: in.Subject, Text: in.Text, HTML: in.HTML,
	})
	if err != nil {
		return err
	}
	_, err = s.PersistDraftAttachments(ctx, p, draft.ID, in.Attachments)
	requested := err == nil
	if requested {
		_, err = s.RequestSend(ctx, p, draft.ID, false)
	}
	if err == nil {
		return nil
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if requested {
		// The workflow may have committed before reloading the draft failed.
		// A fast remote publisher can even consume the draft before the reload.
		_, requestErr := s.Store.GetSendRequestByDraft(cleanupCtx, p, draft.ID)
		handoff, handoffErr := s.Store.LatestAssistantHandlingForDraft(cleanupCtx, p.AccountID, draft.ID)
		if requestErr == nil || handoff != nil {
			return nil
		}
		if !errors.Is(requestErr, store.ErrNotFound) || handoffErr != nil {
			return err
		}
	}
	if paths, cleanupErr := s.Store.DeleteDraftCascade(cleanupCtx, p, draft.ID); cleanupErr == nil {
		for _, path := range paths {
			if raw, pathErr := safepath.Join(s.Config.DataDir, path); pathErr == nil {
				_ = os.Remove(raw)
			}
		}
	}
	return err
}
