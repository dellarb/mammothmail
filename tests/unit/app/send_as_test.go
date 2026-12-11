package app_test

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/dellarb/mammothmail/internal/app"
	"github.com/dellarb/mammothmail/internal/model"
	"github.com/dellarb/mammothmail/internal/store"
)

// TestSendAsAliasUsesAliasDomainAndName proves that sending as a cross-domain
// alias resolves the provider from the alias's own domain and writes the
// alias's display name into the stored From header.
func TestSendAsAliasUsesAliasDomainAndName(t *testing.T) {
	t.Parallel()
	svc, u, d, box := testService(t)
	ctx := context.Background()
	p := model.Principal{AccountID: u.AccountID, Admin: true, MailboxRoles: map[string]string{}}

	d2, err := svc.Store.CreateDomain(ctx, u.AccountID, "other.com")
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Store.SetInboxAliases(ctx, model.Principal{AccountID: u.AccountID, Admin: true}, box.ID, []store.AliasInput{{DomainID: d2.ID, LocalPart: "sales", DisplayName: "Acme Sales"}}); err != nil {
		t.Fatal(err)
	}

	// Configuring the alias domain lets the cross-domain send deliver.
	var calls atomic.Int32
	api := providerServer(t, "<alias-out>", &calls)
	seedSending(t, svc, u.AccountID, d2.ID, "brevo", map[string]any{"api_key": "k", "api_base": api.URL})
	_ = d

	res, err := svc.Send(ctx, p, app.SendInput{InboxID: box.ID, FromAddress: "sales@other.com", To: []string{"friend@example.net"}, Subject: "Hi", Text: "hello"}, "alias-key")
	if err != nil {
		t.Fatal(err)
	}
	if res.Message.From.Address != "sales@other.com" || res.Message.From.Name != "Acme Sales" {
		t.Fatalf("from %+v", res.Message.From)
	}
	if err = svc.Deliver(ctx, u.AccountID, res.Message.ID, ""); err != nil {
		t.Fatal(err)
	}
	sent, err := svc.Store.GetMessageByID(ctx, u.AccountID, res.Message.ID)
	if err != nil {
		t.Fatal(err)
	}
	if sent.Status != "sent" || calls.Load() != 1 {
		t.Fatalf("status %q calls %d", sent.Status, calls.Load())
	}
}

// TestSendRejectsUnknownAliasSender proves a sender that is neither the primary
// nor one of the inbox's aliases is rejected before anything is enqueued.
func TestSendRejectsUnknownAliasSender(t *testing.T) {
	t.Parallel()
	svc, u, _, box := testService(t)
	ctx := context.Background()
	p := model.Principal{AccountID: u.AccountID, Admin: true, MailboxRoles: map[string]string{}}
	if _, err := svc.Send(ctx, p, app.SendInput{InboxID: box.ID, FromAddress: "nope@example.com", To: []string{"friend@example.net"}, Subject: "Hi", Text: "hello"}, ""); err == nil {
		t.Fatal("unknown sender was accepted")
	}
}

// TestDraftFromFrozenInApproval verifies the draft's sender and display name
// are frozen at creation: renaming the alias afterwards does not change the
// already-reviewed draft, and the approved send uses the frozen name exactly as
// the approver saw it.
func TestDraftFromFrozenInApproval(t *testing.T) {
	t.Parallel()
	svc, u, d, box := testService(t)
	ctx := context.Background()
	p := model.Principal{AccountID: u.AccountID, Admin: true, MailboxRoles: map[string]string{}}

	if err := svc.Store.SetInboxAliases(ctx, model.Principal{AccountID: u.AccountID, Admin: true}, box.ID, []store.AliasInput{{DomainID: d.ID, LocalPart: "sales", DisplayName: "Acme Sales"}}); err != nil {
		t.Fatal(err)
	}
	draft, err := svc.Store.CreateDraft(ctx, p, model.Draft{InboxID: box.ID, FromAddress: "sales@example.com", To: []string{"friend@example.net"}, Subject: "Hi", Text: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	if draft.FromAddress != "sales@example.com" || draft.FromName != "Acme Sales" {
		t.Fatalf("draft from %q name %q", draft.FromAddress, draft.FromName)
	}
	if _, err := svc.RequestSend(ctx, p, draft.ID, false); err != nil {
		t.Fatal(err)
	}
	// Renaming the alias after the request does not change the frozen draft, so
	// the approval still matches and proceeds with the reviewed name.
	if err := svc.Store.SetInboxAliases(ctx, model.Principal{AccountID: u.AccountID, Admin: true}, box.ID, []store.AliasInput{{DomainID: d.ID, LocalPart: "sales", DisplayName: "Other Name"}}); err != nil {
		t.Fatal(err)
	}
	refetched, err := svc.Store.GetDraft(ctx, p, draft.ID)
	if err != nil {
		t.Fatal(err)
	}
	if refetched.FromName != "Acme Sales" {
		t.Fatalf("frozen draft name changed to %q", refetched.FromName)
	}
	res, err := svc.ApproveDraft(ctx, p, draft.ID, "", model.DecisionMethodUI, "")
	if err != nil {
		t.Fatalf("approval refused after alias rename: %v", err)
	}
	if res.Message.From.Name != "Acme Sales" || res.Message.From.Address != "sales@example.com" {
		t.Fatalf("approved send from %+v, want frozen Acme Sales <sales@example.com>", res.Message.From)
	}
}

// TestCustomFromNameGatedByInboxFlag proves a caller-supplied display name is
// ignored while the inbox flag is off (the resolved inbox name is used and
// nothing fails), honoured and validated while it is on, stored on drafts
// under the same gate, and kept by a frozen draft send even after the flag
// is turned back off.
func TestCustomFromNameGatedByInboxFlag(t *testing.T) {
	t.Parallel()
	svc, u, _, box := testService(t)
	ctx := context.Background()
	p := model.Principal{AccountID: u.AccountID, Admin: true, MailboxRoles: map[string]string{}}
	send := func(name string) (model.Message, error) {
		res, err := svc.Send(ctx, p, app.SendInput{InboxID: box.ID, FromName: name, To: []string{"friend@example.net"}, Subject: "Hi", Text: "hello"}, "")
		return res.Message, err
	}

	// Flag off (default): the supplied name is ignored, never an error.
	msg, err := send("Alerts Bot")
	if err != nil {
		t.Fatal(err)
	}
	if msg.From.Name != "Hermes" {
		t.Fatalf("flag off: from name %q, want resolved inbox name Hermes", msg.From.Name)
	}
	draft, err := svc.Store.CreateDraft(ctx, p, model.Draft{InboxID: box.ID, FromName: "Nope", To: []string{"friend@example.net"}, Subject: "Hi", Text: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	if draft.FromName != "Hermes" {
		t.Fatalf("flag off: draft name %q, want Hermes", draft.FromName)
	}

	// Flag on: honoured on sends and stored on drafts; invalid names fail.
	if err := svc.Store.SetInboxAllowCustomFromName(ctx, u.AccountID, box.ID, true); err != nil {
		t.Fatal(err)
	}
	msg, err = send("Alerts Bot")
	if err != nil {
		t.Fatal(err)
	}
	if msg.From.Name != "Alerts Bot" {
		t.Fatalf("flag on: from name %q, want Alerts Bot", msg.From.Name)
	}
	if _, err := send("Bad\rName"); err == nil {
		t.Fatal("invalid from_name accepted while flag on")
	}
	draft, err = svc.Store.CreateDraft(ctx, p, model.Draft{InboxID: box.ID, FromName: "Draft Bot", To: []string{"friend@example.net"}, Subject: "Hi", Text: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	if draft.FromName != "Draft Bot" {
		t.Fatalf("flag on: draft name %q, want Draft Bot", draft.FromName)
	}

	// Turning the flag off afterwards does not rewrite the frozen draft: its
	// send keeps the name it was saved (and would be reviewed) with.
	if err := svc.Store.SetInboxAllowCustomFromName(ctx, u.AccountID, box.ID, false); err != nil {
		t.Fatal(err)
	}
	res, err := svc.SendDraft(ctx, p, draft.ID, app.SendInput{InboxID: box.ID, To: []string{"friend@example.net"}, Subject: "Hi", Text: "hello"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if res.Message.From.Name != "Draft Bot" {
		t.Fatalf("frozen draft send from name %q, want Draft Bot", res.Message.From.Name)
	}
}
