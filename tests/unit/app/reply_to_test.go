package app_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/dellarb/mammothmail/internal/app"
	"github.com/dellarb/mammothmail/internal/mailparse"
	"github.com/dellarb/mammothmail/internal/model"
)

// replyToProvider is a Brevo-shaped API that records the replyTo it was sent.
func replyToProvider(t *testing.T) (*httptest.Server, func() string) {
	t.Helper()
	var mu sync.Mutex
	got := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ReplyTo struct {
				Email string `json:"email"`
			} `json:"replyTo"`
		}
		data, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(data, &body)
		mu.Lock()
		got = body.ReplyTo.Email
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"messageId":"<reply-to-out>"}`)
	}))
	t.Cleanup(srv.Close)
	return srv, func() string { mu.Lock(); defer mu.Unlock(); return got }
}

func storedMIME(t *testing.T, svc *app.Service, rawPath string) mailparse.Parsed {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(svc.Config.DataDir, filepath.FromSlash(rawPath)))
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := mailparse.ParseBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

// TestSendReplyToIsStoredAndDelivered proves a per-message Reply-To is
// normalized, written into the frozen MIME, and handed to a structured (HTTP
// API) provider at delivery, which reads it back from that stored MIME.
func TestSendReplyToIsStoredAndDelivered(t *testing.T) {
	t.Parallel()
	svc, u, d, box := testService(t)
	ctx := context.Background()
	p := model.Principal{AccountID: u.AccountID, Admin: true, MailboxRoles: map[string]string{}}
	api, gotReplyTo := replyToProvider(t)
	seedSending(t, svc, u.AccountID, d.ID, "brevo", map[string]any{"api_key": "k", "api_base": api.URL})

	res, err := svc.Send(ctx, p, app.SendInput{InboxID: box.ID, To: []string{"friend@example.net"}, ReplyTo: []string{" Support Desk <Support@Elsewhere.org> "}, Subject: "Hi", Text: "hello"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := storedMIME(t, svc, res.Message.RawPath).ReplyTo; len(got) != 1 || got[0] != "support@elsewhere.org" {
		t.Fatalf("stored Reply-To %v", got)
	}
	if err := svc.Deliver(ctx, u.AccountID, res.Message.ID, ""); err != nil {
		t.Fatal(err)
	}
	if got := gotReplyTo(); got != "support@elsewhere.org" {
		t.Fatalf("provider replyTo %q", got)
	}
}

// TestSendWithoutReplyToOmitsHeader keeps the default unchanged: no header,
// and Brevo still receives the From address as its replyTo.
func TestSendWithoutReplyToOmitsHeader(t *testing.T) {
	t.Parallel()
	svc, u, d, box := testService(t)
	ctx := context.Background()
	p := model.Principal{AccountID: u.AccountID, Admin: true, MailboxRoles: map[string]string{}}
	api, gotReplyTo := replyToProvider(t)
	seedSending(t, svc, u.AccountID, d.ID, "brevo", map[string]any{"api_key": "k", "api_base": api.URL})

	res, err := svc.Send(ctx, p, app.SendInput{InboxID: box.ID, To: []string{"friend@example.net"}, Subject: "Hi", Text: "hello"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := storedMIME(t, svc, res.Message.RawPath).ReplyTo; len(got) != 0 {
		t.Fatalf("unexpected Reply-To %v", got)
	}
	if err := svc.Deliver(ctx, u.AccountID, res.Message.ID, ""); err != nil {
		t.Fatal(err)
	}
	if got := gotReplyTo(); got != box.Address {
		t.Fatalf("provider replyTo %q, want the From address %q", got, box.Address)
	}
}

// TestSendRejectsInvalidReplyTo covers the strict validation: unparseable
// values, header injection and an oversized list are refused before enqueue.
func TestSendRejectsInvalidReplyTo(t *testing.T) {
	t.Parallel()
	svc, u, _, box := testService(t)
	ctx := context.Background()
	p := model.Principal{AccountID: u.AccountID, Admin: true, MailboxRoles: map[string]string{}}
	tooMany := []string{"a@x.test", "b@x.test", "c@x.test", "d@x.test", "e@x.test", "f@x.test"}
	for name, replyTo := range map[string][]string{
		"unparseable": {"not an address"},
		"injection":   {"ok@x.test\r\nBcc: victim@x.test"},
		"too many":    tooMany,
	} {
		if _, err := svc.Send(ctx, p, app.SendInput{InboxID: box.ID, To: []string{"friend@example.net"}, ReplyTo: replyTo, Subject: "Hi", Text: "hello"}, ""); err == nil {
			t.Errorf("%s: reply-to %q was accepted", name, replyTo)
		}
	}
}

// TestDraftReplyToSurvivesApproval proves a draft's Reply-To is stored,
// frozen with the approval and written on the approved send.
func TestDraftReplyToSurvivesApproval(t *testing.T) {
	t.Parallel()
	svc, u, _, box := testService(t)
	ctx := context.Background()
	p := model.Principal{AccountID: u.AccountID, Admin: true, MailboxRoles: map[string]string{}}

	if _, err := svc.Store.CreateDraft(ctx, p, model.Draft{InboxID: box.ID, To: []string{"friend@example.net"}, ReplyTo: []string{"bogus"}, Subject: "Hi", Text: "hello"}); err == nil {
		t.Fatal("draft with an invalid reply-to was saved")
	}
	draft, err := svc.Store.CreateDraft(ctx, p, model.Draft{InboxID: box.ID, To: []string{"friend@example.net"}, ReplyTo: []string{"Help@Elsewhere.org"}, Subject: "Hi", Text: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	refetched, err := svc.Store.GetDraft(ctx, p, draft.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(refetched.ReplyTo) != 1 || refetched.ReplyTo[0] != "help@elsewhere.org" {
		t.Fatalf("stored draft reply-to %v", refetched.ReplyTo)
	}
	if _, err := svc.RequestSend(ctx, p, draft.ID, false); err != nil {
		t.Fatal(err)
	}
	res, err := svc.ApproveDraft(ctx, p, draft.ID, "", model.DecisionMethodUI, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := storedMIME(t, svc, res.Message.RawPath).ReplyTo; len(got) != 1 || got[0] != "help@elsewhere.org" {
		t.Fatalf("approved send Reply-To %v", got)
	}

	// A draft without Reply-To reads back with none, not an empty header.
	plain, err := svc.Store.CreateDraft(ctx, p, model.Draft{InboxID: box.ID, To: []string{"friend@example.net"}, Subject: "Hi", Text: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(plain)
	if strings.Contains(string(body), "reply_to\"") {
		t.Fatalf("empty reply_to serialized: %s", body)
	}
}
