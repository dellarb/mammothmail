package app_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/dellarb/mammothmail/internal/app"
	"github.com/dellarb/mammothmail/internal/model"
)

// TestOutboundSentLogsProviderLabel pins the "outbound sent" log attribute to
// the human provider name (the transport's description) rather than the raw
// registry id, mirroring the inbound "provider" attribute.
func TestOutboundSentLogsProviderLabel(t *testing.T) {
	t.Parallel()
	svc, u, d, box := testService(t)
	ctx := context.Background()
	p := model.Principal{AccountID: u.AccountID, Admin: true, MailboxRoles: map[string]string{}}

	var calls atomic.Int32
	api := providerServer(t, "<brevo>", &calls)
	seedSending(t, svc, u.AccountID, d.ID, "brevo", map[string]any{"api_key": "k", "api_base": api.URL})

	res, err := svc.Send(ctx, p, app.SendInput{InboxID: box.ID, To: []string{"friend@example.net"}, Subject: "Hi", Text: "hello"}, "")
	if err != nil {
		t.Fatal(err)
	}
	sink := newLogSink()
	svc.Log = slog.New(sink)
	if err = svc.Deliver(ctx, u.AccountID, res.Message.ID, ""); err != nil {
		t.Fatal(err)
	}
	got := sink.values("provider")
	if len(got) != 1 || got[0] != "Brevo API" {
		t.Fatalf("provider log attrs = %q, want [Brevo API]", got)
	}
}

func providerServer(t *testing.T, id string, calls *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"messageId":"`+id+`"}`)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestSendQueuesWithoutProviderThenDelivers verifies that a domain with no
// provider still accepts mail into the outbox, holds it without consuming a
// retry, and delivers it once a provider is assigned.
func TestSendQueuesWithoutProviderThenDelivers(t *testing.T) {
	t.Parallel()
	svc, u, d, box := testService(t)
	ctx := context.Background()
	p := model.Principal{AccountID: u.AccountID, Admin: true, MailboxRoles: map[string]string{}}

	res, err := svc.Send(ctx, p, app.SendInput{InboxID: box.ID, To: []string{"friend@example.net"}, Subject: "Hi", Text: "hello"}, "queue-key")
	if err != nil {
		t.Fatalf("send without provider should queue, got %v", err)
	}
	if res.Message.Status != "pending" || res.Message.LastError == "" {
		t.Fatalf("queued message: status=%q err=%q", res.Message.Status, res.Message.LastError)
	}
	if err = svc.Deliver(ctx, u.AccountID, res.Message.ID, ""); err != nil {
		t.Fatalf("deliver while held: %v", err)
	}
	held, err := svc.Store.GetMessageByID(ctx, u.AccountID, res.Message.ID)
	if err != nil {
		t.Fatal(err)
	}
	if held.Status != "pending" || held.Attempts != 0 {
		t.Fatalf("held message: status=%q attempts=%d", held.Status, held.Attempts)
	}

	var calls atomic.Int32
	api := providerServer(t, "<brevo-queued>", &calls)
	seedSending(t, svc, u.AccountID, d.ID, "brevo", map[string]any{"api_key": "k", "api_base": api.URL})
	if err = svc.Deliver(ctx, u.AccountID, res.Message.ID, ""); err != nil {
		t.Fatalf("deliver after provider assigned: %v", err)
	}
	sent, err := svc.Store.GetMessageByID(ctx, u.AccountID, res.Message.ID)
	if err != nil {
		t.Fatal(err)
	}
	if sent.Status != "sent" || sent.Provider != "brevo" || calls.Load() != 1 {
		t.Fatalf("sent: status=%q provider=%q calls=%d", sent.Status, sent.Provider, calls.Load())
	}
}

// TestSendUsesDomainCredential verifies that a domain sends through the
// provider configured for it, not a provider configured on another domain.
func TestSendUsesDomainCredential(t *testing.T) {
	t.Parallel()
	svc, u, d, box := testService(t)
	ctx := context.Background()
	p := model.Principal{AccountID: u.AccountID, Admin: true, MailboxRoles: map[string]string{}}

	var chosenCalls, otherCalls atomic.Int32
	chosen := providerServer(t, "<mailgun>", &chosenCalls)
	other := providerServer(t, "<brevo>", &otherCalls)

	otherDomain, err := svc.Store.CreateDomain(ctx, u.AccountID, "other.example")
	if err != nil {
		t.Fatal(err)
	}
	seedSending(t, svc, u.AccountID, otherDomain.ID, "brevo", map[string]any{"api_key": "k", "api_base": other.URL})
	seedSending(t, svc, u.AccountID, d.ID, "mailgun", map[string]any{"api_key": "k", "domain": "mg.example.com", "api_base": chosen.URL})

	res, err := svc.Send(ctx, p, app.SendInput{InboxID: box.ID, To: []string{"friend@example.net"}, Subject: "Hi", Text: "hello"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if err = svc.Deliver(ctx, u.AccountID, res.Message.ID, ""); err != nil {
		t.Fatal(err)
	}
	sent, err := svc.Store.GetMessageByID(ctx, u.AccountID, res.Message.ID)
	if err != nil {
		t.Fatal(err)
	}
	if sent.Status != "sent" || sent.Provider != "mailgun" || chosenCalls.Load() != 1 || otherCalls.Load() != 0 {
		t.Fatalf("domain provider: status=%q provider=%q chosen=%d other=%d", sent.Status, sent.Provider, chosenCalls.Load(), otherCalls.Load())
	}
}

// TestSendDoesNotUseOtherDomainCredential verifies the core isolation rule: a
// domain with no credential must never send through another domain's provider.
func TestSendDoesNotUseOtherDomainCredential(t *testing.T) {
	t.Parallel()
	svc, u, _, box := testService(t)
	ctx := context.Background()
	p := model.Principal{AccountID: u.AccountID, Admin: true, MailboxRoles: map[string]string{}}

	otherDomain, err := svc.Store.CreateDomain(ctx, u.AccountID, "other.example")
	if err != nil {
		t.Fatal(err)
	}
	otherBox, err := svc.Store.CreateInbox(ctx, u.AccountID, otherDomain.ID, "agent", "Agent")
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	api := providerServer(t, "<brevo-other>", &calls)
	seedSending(t, svc, u.AccountID, otherDomain.ID, "brevo", map[string]any{"api_key": "k", "api_base": api.URL})

	// box is on a different domain with no provider: it must queue, not send.
	res, err := svc.Send(ctx, p, app.SendInput{InboxID: box.ID, To: []string{"friend@example.net"}, Subject: "Hi", Text: "hello"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if err = svc.Deliver(ctx, u.AccountID, res.Message.ID, ""); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 0 {
		t.Fatalf("unassigned domain must not send through another domain's provider, calls=%d", calls.Load())
	}

	// The other domain's inbox does send through its assigned credential.
	res2, err := svc.Send(ctx, p, app.SendInput{InboxID: otherBox.ID, To: []string{"friend@example.net"}, Subject: "Hi", Text: "hello"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if err = svc.Deliver(ctx, u.AccountID, res2.Message.ID, ""); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatalf("assigned domain should send, calls=%d", calls.Load())
	}
}

func TestGmailRejectsBCCAtEnqueueApprovalAndDelivery(t *testing.T) {
	t.Parallel()
	svc, box, remote, _ := googleLogEnv(t)
	ctx := t.Context()
	owner := model.Principal{AccountID: box.AccountID, Admin: true}
	assistant := model.Principal{AccountID: box.AccountID, MailboxRoles: map[string]string{box.ID: "assistant"}}
	in := app.SendInput{InboxID: box.ID, To: []string{"to@example.net"}, BCC: []string{"blind@example.net"}, Subject: "Report", Text: "Body"}

	// A message queued before Gmail became available still has its own Bcc envelope.
	queued, err := svc.Send(ctx, owner, in, "")
	if err != nil {
		t.Fatal(err)
	}
	svc.Store.SetStandaloneSenderResolver(&app.RemoteStandaloneSender{Service: svc, Remote: remote})
	if _, err := svc.Send(ctx, owner, in, ""); err == nil || !strings.Contains(err.Error(), "Bcc") {
		t.Fatalf("direct send with Bcc: %v", err)
	}

	if err := svc.Store.SetInboxAuthoringMode(ctx, owner, box.ID, model.AuthoringLocalApproval); err != nil {
		t.Fatal(err)
	}
	draft, err := svc.Store.CreateDraft(ctx, assistant, model.Draft{
		InboxID: box.ID, To: in.To, BCC: in.BCC, Subject: in.Subject, Text: in.Text,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RequestSend(ctx, assistant, draft.ID, false); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ApproveDraft(ctx, owner, draft.ID, "", model.DecisionMethodAPI, ""); err == nil || !strings.Contains(err.Error(), "Bcc") {
		t.Fatalf("approval with Bcc: %v", err)
	}
	pending, err := svc.Store.GetDraft(ctx, owner, draft.ID)
	if err != nil || pending.Status != model.DraftStatusPendingApproval {
		t.Fatalf("approval should leave the draft pending: %s, %v", pending.Status, err)
	}

	if err := svc.Deliver(ctx, box.AccountID, queued.Message.ID, ""); err == nil || !strings.Contains(err.Error(), "Bcc") {
		t.Fatalf("delivery with Bcc: %v", err)
	}
	failed, err := svc.Store.GetMessageByID(ctx, box.AccountID, queued.Message.ID)
	if err != nil || failed.Status != "failed" || !strings.Contains(failed.LastError, "Bcc") {
		t.Fatalf("failed message: status=%q last_error=%q err=%v", failed.Status, failed.LastError, err)
	}
	// A terminally failed message stays queued in the outbox carrying its error,
	// so it is visible and retryable where it was sent from.
	outbox, err := svc.Store.ListOutbox(ctx, owner, box.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(outbox) != 1 || outbox[0].ID != queued.Message.ID {
		t.Fatalf("outbox = %+v, want the failed message", outbox)
	}
	if outbox[0].Status != "failed" || !strings.Contains(outbox[0].LastError, "Bcc") {
		t.Fatalf("outbox row: status=%q last_error=%q", outbox[0].Status, outbox[0].LastError)
	}
}
