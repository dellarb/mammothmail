package app_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/dellarb/mammothmail/internal/app"
	"github.com/dellarb/mammothmail/internal/model"
	"github.com/dellarb/mammothmail/internal/store"
	"github.com/dellarb/mammothmail/internal/transport"
)

const approverAddress = "ben@approver.test"

var requestTokenRe = regexp.MustCompile(`\[GH-REQUEST:([A-Za-z0-9_-]{16,})\]`)

// mgControlRequest builds a Mailgun multipart webhook with a chosen sender,
// subject and body so the approval control path can be exercised end to end.
func mgControlRequest(t *testing.T, key, deliveryID, recipient, sender, subject, body string) *http.Request {
	t.Helper()
	return mgControlRequestFrom(t, key, deliveryID, recipient, sender, sender, subject, body)
}

// mgControlRequestFrom builds a Mailgun control webhook where the
// provider-attested envelope sender (the `sender` form field) and the MIME
// From header can be set independently. An empty envelopeFrom omits the field.
func mgControlRequestFrom(t *testing.T, key, deliveryID, recipient, envelopeFrom, headerFrom, subject, body string) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	ts := fmt.Sprintf("%d", time.Now().Unix())
	raw := "From: " + headerFrom + "\r\nTo: " + recipient + "\r\nSubject: " + subject + "\r\nMessage-ID: <ctl@test>\r\nDate: " + time.Now().Format(time.RFC1123Z) + "\r\n\r\n" + body
	fields := map[string]string{"timestamp": ts, "token": deliveryID, "signature": mgSig(key, ts, deliveryID), "recipient": recipient, "Message-Id": "<ctl@test>"}
	if envelopeFrom != "" {
		fields["sender"] = envelopeFrom
	}
	for k, v := range fields {
		_ = mw.WriteField(k, v)
	}
	p, _ := mw.CreateFormField("body-mime")
	_, _ = io.WriteString(p, raw)
	_ = mw.Close()
	r := httptest.NewRequest("POST", "/internal/ingest/mailgun/raw-mime", &buf)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	return r
}

// mgControlHTMLRequest builds a Mailgun control webhook whose MIME body is a
// single text/html part, exercising the HTML-only reply path used by webmail.
func mgControlHTMLRequest(t *testing.T, key, deliveryID, recipient, sender, subject, htmlBody string) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	ts := fmt.Sprintf("%d", time.Now().Unix())
	raw := "From: " + sender + "\r\nTo: " + recipient + "\r\nSubject: " + subject +
		"\r\nMessage-ID: <ctl-html@test>\r\nDate: " + time.Now().Format(time.RFC1123Z) +
		"\r\nContent-Type: text/html; charset=utf-8\r\n\r\n" + htmlBody
	fields := map[string]string{"timestamp": ts, "token": deliveryID, "signature": mgSig(key, ts, deliveryID), "recipient": recipient, "Message-Id": "<ctl-html@test>", "sender": sender}
	for k, v := range fields {
		_ = mw.WriteField(k, v)
	}
	p, _ := mw.CreateFormField("body-mime")
	_, _ = io.WriteString(p, raw)
	_ = mw.Close()
	r := httptest.NewRequest("POST", "/internal/ingest/mailgun/raw-mime", &buf)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	return r
}

// approvalToken reads the latest queued approval-request workflow job and
// extracts the neutral [GH-REQUEST:<token>] reference token that a plain reply
// quotes back.
func approvalToken(t *testing.T, svc *app.Service, accountID, inboxID string) string {
	t.Helper()
	// A token is only live once the notification has been handed off, so tests
	// that go on to decide by email first run the outbound handoff.
	handOffWorkflow(t, svc, accountID, inboxID)
	text, _ := approvalEmailParts(t, svc, accountID, inboxID)
	if match := requestTokenRe.FindStringSubmatch(text); len(match) == 2 {
		return match[1]
	}
	t.Fatal("no approval reference token found in queued approval email")
	return ""
}

// approvalEmailParts returns the plain-text and HTML bodies of the latest queued
// approval-request workflow job.
func approvalEmailParts(t *testing.T, svc *app.Service, accountID, inboxID string) (string, string) {
	t.Helper()
	w := queuedApprovalWorkflow(t, svc, context.Background(), accountID, inboxID)
	return w.Text, w.HTML
}

// queuedApprovalWorkflow returns the queued approval-request workflow job.
// Approval mail is workflow mail: it is not a mailbox message and is located
// through the send request that queued it.
func queuedApprovalWorkflow(t *testing.T, svc *app.Service, ctx context.Context, accountID, inboxID string) store.Workflow {
	t.Helper()
	srs, err := svc.Store.ListSendRequests(ctx, model.Principal{AccountID: accountID, Admin: true}, inboxID, true, 50)
	if err != nil {
		t.Fatal(err)
	}
	for _, sr := range srs {
		if sr.ApprovalWorkflowID == "" {
			continue
		}
		w, err := svc.Store.GetWorkflowInternal(ctx, accountID, sr.ApprovalWorkflowID)
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	t.Fatal("no queued approval workflow found")
	return store.Workflow{}
}

// approvalEmailText returns the plain-text body of the latest queued
// approval-request workflow job.
func approvalEmailText(t *testing.T, svc *app.Service, accountID, inboxID string) string {
	t.Helper()
	return queuedApprovalWorkflow(t, svc, context.Background(), accountID, inboxID).Text
}

// handOffWorkflow delivers the queued approval-request workflow job through the
// outbound path, as the background worker would, so the notification is marked
// sent and the token expiry clock starts. Tests that then present a decision
// token must call this first.
func handOffWorkflow(t *testing.T, svc *app.Service, accountID, inboxID string) {
	t.Helper()
	w := queuedApprovalWorkflow(t, svc, context.Background(), accountID, inboxID)
	if err := svc.DeliverWorkflow(context.Background(), accountID, w.ID, ""); err != nil {
		t.Fatalf("deliver workflow: %v", err)
	}
}

func TestApproverImpliesExternalRequest(t *testing.T) {
	t.Parallel()
	svc, u, _, box := testService(t)
	svc.Config.ApprovalExpiryHours = 48
	ctx := context.Background()
	if err := svc.Store.SetInboxDisplayName(ctx, u.AccountID, box.ID, "Hermes Team"); err != nil {
		t.Fatal(err)
	}
	if err := svc.Store.SetInboxApprover(ctx, u.AccountID, box.ID, approverAddress); err != nil {
		t.Fatal(err)
	}
	asst := assistantPrincipal(u.AccountID, box.ID)
	d, err := svc.Store.CreateDraft(ctx, asst, model.Draft{InboxID: box.ID, To: []string{"x@y.test"}, Subject: "auto", Text: "body"})
	if err != nil {
		t.Fatal(err)
	}
	// No explicit external flag: the configured approver makes it external.
	got, err := svc.RequestSend(ctx, asst, d.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if got.SendRequest == nil || got.SendRequest.ApproverEmail != approverAddress || got.SendRequest.ApprovalWorkflowID == "" {
		t.Fatalf("request not external: %+v", got.SendRequest)
	}
	// The notification is queued but not yet delivered, so the request is not
	// presented as successfully awaiting approval and the expiry clock has not
	// started.
	if got.SendRequest.NotificationStatus != model.NotificationQueued || got.SendRequest.TokenExpiresAt != nil {
		t.Fatalf("request notification state = %q expiry=%v, want queued and nil", got.SendRequest.NotificationStatus, got.SendRequest.TokenExpiresAt)
	}
	// The approval email is queued and carries the control token.
	token := approvalToken(t, svc, u.AccountID, box.ID)
	if token == "" {
		t.Fatal("no approval token in queued email")
	}
	if len(token) != 22 {
		t.Fatalf("token length = %d, want 22 (base64url of 16 random bytes)", len(token))
	}
	text := approvalEmailText(t, svc, u.AccountID, box.ID)
	if want := "Hermes Team <" + box.Address + "> has asked you to approve"; !strings.Contains(text, want) {
		t.Fatalf("approval email missing inbox name %q:\n%s", want, text)
	}
	// It must tell the approver that feedback does not alter the draft.
	if !strings.Contains(text, "does not change the email being sent") {
		t.Fatalf("approval email missing feedback clarification:\n%s", text)
	}
	// The body carries the reference line a plain reply quotes back.
	if want := "[GH-REQUEST:" + token + "]"; !strings.Contains(text, want) {
		t.Fatalf("approval email missing reference line %q:\n%s", want, text)
	}
	_, htmlBody := approvalEmailParts(t, svc, u.AccountID, box.ID)
	if want := "Hermes Team &lt;" + box.Address + "&gt;</strong> has asked you to approve"; !strings.Contains(htmlBody, want) {
		t.Fatalf("approval email HTML missing inbox name %q:\n%s", want, htmlBody)
	}
	if want := "[GH-REQUEST:" + token + "]"; !strings.Contains(htmlBody, want) {
		t.Fatalf("approval email HTML missing reference line %q:\n%s", want, htmlBody)
	}
}

func TestExternalRequestRequiresConfiguredApprover(t *testing.T) {
	t.Parallel()
	svc, u, _, box := testService(t)
	ctx := context.Background()
	asst := assistantPrincipal(u.AccountID, box.ID)
	d, err := svc.Store.CreateDraft(ctx, asst, model.Draft{InboxID: box.ID, To: []string{"x@y.test"}, Subject: "s", Text: "b"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = svc.RequestSend(ctx, asst, d.ID, true); err == nil {
		t.Fatal("external request accepted without a configured approver")
	}
}

func TestExternalApprovalApproveByEmail(t *testing.T) {
	t.Parallel()
	svc, u, dom, box := testService(t)
	svc.Config.ApprovalExpiryHours = 48
	seedInbound(t, svc, u.AccountID, dom.ID, "mailgun", map[string]any{"signing_key": testMailgunKey})
	if err := svc.Store.SetInboxApprover(context.Background(), u.AccountID, box.ID, approverAddress); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	asst := assistantPrincipal(u.AccountID, box.ID)

	d, err := svc.Store.CreateDraft(ctx, asst, model.Draft{InboxID: box.ID, To: []string{"x@y.test"}, Subject: "proposal", Text: "body"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := svc.RequestSend(ctx, asst, d.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	if got.SendRequest == nil || got.SendRequest.ApproverEmail != approverAddress || got.SendRequest.ApprovalWorkflowID == "" {
		t.Fatalf("request %+v", got.SendRequest)
	}
	// The approval email must be handed off before the token is live.
	handOffWorkflow(t, svc, u.AccountID, box.ID)
	token := approvalToken(t, svc, u.AccountID, box.ID)

	body := "[GH-FEEDBACK-BEGIN]\r\n\r\n\r\n[GH-FEEDBACK-END]\r\n"
	setRecipientPolicy(t, svc, u.AccountID, box.ID, nil, model.RecipientViolationBlock)
	req := mgControlRequest(t, testMailgunKey, "ctl-blocked", box.Address, "Ben <"+approverAddress+">", "[GH-APPROVE:"+token+"]", body)
	if _, _, err := svc.IngestInbound(ctx, "mailgun", req); !errors.Is(err, transport.ErrInboundIgnored) {
		t.Fatalf("blocked approval should be acknowledged: %v", err)
	}
	pending, err := svc.Store.GetSendRequestByDraft(ctx, asst, d.ID)
	if err != nil || pending.Status != model.SendRequestPending || pending.MessageID != "" {
		t.Fatalf("off-list email decision changed request: %+v, %v", pending, err)
	}

	setRecipientPolicy(t, svc, u.AccountID, box.ID, d.To, model.RecipientViolationBlock)
	req = mgControlRequest(t, testMailgunKey, "ctl-1", box.Address, "Ben <"+approverAddress+">", "[GH-APPROVE:"+token+"]", body)
	msg, dup, err := svc.IngestInbound(ctx, "mailgun", req)
	if !errors.Is(err, transport.ErrInboundIgnored) {
		t.Fatalf("control ingest err=%v msg=%+v dup=%v", err, msg, dup)
	}

	// The frozen draft was approved and consumed, and the original message is
	// queued to the draft's recipient.
	if _, err = svc.Store.GetDraftInternal(ctx, u.AccountID, d.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("draft not consumed: %v", err)
	}
	sr, err := svc.Store.GetSendRequestByDraft(context.Background(), asst, d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if sr.Status != model.SendRequestApproved || sr.DecisionMethod != model.DecisionMethodEmail || sr.DecisionActor != approverAddress {
		t.Fatalf("request after email approve %+v", sr)
	}
	p := model.Principal{AccountID: u.AccountID, Admin: true}
	msgs, err := svc.Store.ListOutbox(ctx, p, box.ID, 20)
	if err != nil {
		t.Fatal(err)
	}
	foundDraft := false
	for _, m := range msgs {
		if len(m.To) == 1 && m.To[0] == "x@y.test" && m.Subject == "proposal" {
			foundDraft = true
		}
	}
	if !foundDraft {
		t.Fatalf("approved draft was not queued: %+v", msgs)
	}
	// The control email is not stored as mailbox content.
	inbound, err := svc.Store.ListMessages(ctx, p, store.MessageFilter{InboxID: box.ID, Direction: "inbound", Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	if len(inbound) != 0 {
		t.Fatalf("control mail became inbox content: %+v", inbound)
	}
	controls, err := svc.Store.ListControlMessages(ctx, u.AccountID, box.ID, 10)
	if err != nil || len(controls) != 2 {
		t.Fatalf("control records %+v err=%v", controls, err)
	}
	outcomes := make(map[string]string)
	for _, control := range controls {
		outcomes[control.Outcome] = control.Reason
	}
	if _, approved := outcomes["approved"]; !approved || !strings.Contains(outcomes["error"], "recipient not allowed") {
		t.Fatalf("unexpected control outcomes: %v", outcomes)
	}
}

func TestExternalApprovalApproveByWindows1252Subject(t *testing.T) {
	t.Parallel()
	svc, u, dom, box := testService(t)
	svc.Config.ApprovalExpiryHours = 48
	seedInbound(t, svc, u.AccountID, dom.ID, "mailgun", map[string]any{"signing_key": testMailgunKey})
	if err := svc.Store.SetInboxApprover(context.Background(), u.AccountID, box.ID, approverAddress); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	asst := assistantPrincipal(u.AccountID, box.ID)
	d, err := svc.Store.CreateDraft(ctx, asst, model.Draft{InboxID: box.ID, To: []string{"x@y.test"}, Subject: "proposal", Text: "body"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = svc.RequestSend(ctx, asst, d.ID, true); err != nil {
		t.Fatal(err)
	}
	token := approvalToken(t, svc, u.AccountID, box.ID)

	// Reproduce an Outlook/Exchange reply: the control subject is RFC 2047
	// encoded as Windows-1252 (0x97 is an em dash). Before the header decoder
	// learned Windows-1252, this decoded to an empty subject and the control
	// reply was stored as ordinary inbound mail.
	encodedSubject := "=?Windows-1252?Q?[GH-APPROVE:" + token + "]_proposal_=97_review?="
	body := "[GH-FEEDBACK-BEGIN]\r\n\r\n\r\n[GH-FEEDBACK-END]\r\n"
	req := mgControlRequest(t, testMailgunKey, "ctl-win", box.Address, "Ben <"+approverAddress+">", encodedSubject, body)
	msg, dup, err := svc.IngestInbound(ctx, "mailgun", req)
	if !errors.Is(err, transport.ErrInboundIgnored) {
		t.Fatalf("control ingest err=%v msg=%+v dup=%v", err, msg, dup)
	}
	sr, err := svc.Store.GetSendRequestByDraft(ctx, asst, d.ID)
	if err != nil || sr.Status != model.SendRequestApproved || sr.DecisionMethod != model.DecisionMethodEmail {
		t.Fatalf("request after Windows-1252 email approve %+v err=%v", sr, err)
	}
	// The control email, token and all, must never become mailbox content.
	p := model.Principal{AccountID: u.AccountID, Admin: true}
	inbound, err := svc.Store.ListMessages(ctx, p, store.MessageFilter{InboxID: box.ID, Direction: "inbound", Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	if len(inbound) != 0 {
		t.Fatalf("Windows-1252 control mail became inbox content: %+v", inbound)
	}
	controls, err := svc.Store.ListControlMessages(ctx, u.AccountID, box.ID, 10)
	if err != nil || len(controls) != 1 || controls[0].Outcome != "approved" {
		t.Fatalf("control records %+v err=%v", controls, err)
	}
}

func TestExternalApprovalRejectByEmailCarriesFeedback(t *testing.T) {
	t.Parallel()
	svc, u, dom, box := testService(t)
	svc.Config.ApprovalExpiryHours = 48
	seedInbound(t, svc, u.AccountID, dom.ID, "mailgun", map[string]any{"signing_key": testMailgunKey})
	if err := svc.Store.SetInboxApprover(context.Background(), u.AccountID, box.ID, approverAddress); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	asst := assistantPrincipal(u.AccountID, box.ID)
	d, err := svc.Store.CreateDraft(ctx, asst, model.Draft{InboxID: box.ID, To: []string{"x@y.test"}, Subject: "proposal", Text: "body"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = svc.RequestSend(ctx, asst, d.ID, true); err != nil {
		t.Fatal(err)
	}
	token := approvalToken(t, svc, u.AccountID, box.ID)
	body := "[GH-FEEDBACK-BEGIN]\r\n\r\nPlease use the FY27 figures.\r\n\r\n[GH-FEEDBACK-END]\r\n-- \r\nsignature that must be ignored"
	req := mgControlRequest(t, testMailgunKey, "ctl-rej", box.Address, "Ben <"+approverAddress+">", "[GH-REJECT:"+token+"]", body)
	if _, _, err := svc.IngestInbound(ctx, "mailgun", req); !errors.Is(err, transport.ErrInboundIgnored) {
		t.Fatalf("control ingest err=%v", err)
	}
	sr, err := svc.Store.GetSendRequestByDraft(ctx, asst, d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if sr.Status != model.SendRequestRejected || sr.Feedback != "Please use the FY27 figures." || sr.DecisionActor != approverAddress {
		t.Fatalf("reject %+v", sr)
	}
	got, err := svc.Store.GetDraft(ctx, asst, d.ID)
	if err != nil || got.Status != model.DraftStatusRejected {
		t.Fatalf("draft after reject %+v err=%v", got, err)
	}
}

func TestExternalApprovalSenderMismatchIsConsumedButIgnored(t *testing.T) {
	t.Parallel()
	svc, u, dom, box := testService(t)
	svc.Config.ApprovalExpiryHours = 48
	seedInbound(t, svc, u.AccountID, dom.ID, "mailgun", map[string]any{"signing_key": testMailgunKey})
	if err := svc.Store.SetInboxApprover(context.Background(), u.AccountID, box.ID, approverAddress); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	asst := assistantPrincipal(u.AccountID, box.ID)
	d, err := svc.Store.CreateDraft(ctx, asst, model.Draft{InboxID: box.ID, To: []string{"x@y.test"}, Subject: "proposal", Text: "body"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = svc.RequestSend(ctx, asst, d.ID, true); err != nil {
		t.Fatal(err)
	}
	token := approvalToken(t, svc, u.AccountID, box.ID)
	req := mgControlRequest(t, testMailgunKey, "ctl-bad", box.Address, "Mallory <mallory@evil.test>", "[GH-APPROVE:"+token+"]", "[GH-FEEDBACK-BEGIN]\r\n\r\n[GH-FEEDBACK-END]")
	if _, _, err := svc.IngestInbound(ctx, "mailgun", req); !errors.Is(err, transport.ErrInboundIgnored) {
		t.Fatalf("control ingest err=%v", err)
	}
	sr, err := svc.Store.GetSendRequestByDraft(ctx, asst, d.ID)
	if err != nil || sr.Status != model.SendRequestPending {
		t.Fatalf("mismatched sender changed state: %+v err=%v", sr, err)
	}
	controls, err := svc.Store.ListControlMessages(ctx, u.AccountID, box.ID, 10)
	if err != nil || len(controls) != 1 || controls[0].Outcome != "invalid" {
		t.Fatalf("control records %+v err=%v", controls, err)
	}
}

func TestExternalApprovalSurvivesInboxApproverChange(t *testing.T) {
	t.Parallel()
	svc, u, dom, box := testService(t)
	svc.Config.ApprovalExpiryHours = 48
	seedInbound(t, svc, u.AccountID, dom.ID, "mailgun", map[string]any{"signing_key": testMailgunKey})
	ctx := context.Background()
	if err := svc.Store.SetInboxApprover(ctx, u.AccountID, box.ID, approverAddress); err != nil {
		t.Fatal(err)
	}
	asst := assistantPrincipal(u.AccountID, box.ID)
	d, err := svc.Store.CreateDraft(ctx, asst, model.Draft{InboxID: box.ID, To: []string{"x@y.test"}, Subject: "proposal", Text: "body"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = svc.RequestSend(ctx, asst, d.ID, true); err != nil {
		t.Fatal(err)
	}
	token := approvalToken(t, svc, u.AccountID, box.ID)
	// The inbox approver changes after the request was created.
	if err = svc.Store.SetInboxApprover(ctx, u.AccountID, box.ID, "replacement@approver.test"); err != nil {
		t.Fatal(err)
	}
	// The original approver's reply still authorizes the frozen request.
	req := mgControlRequest(t, testMailgunKey, "ctl-old", box.Address, "Ben <"+approverAddress+">", "[GH-APPROVE:"+token+"]", "[GH-FEEDBACK-BEGIN]\r\n\r\n[GH-FEEDBACK-END]")
	if _, _, err := svc.IngestInbound(ctx, "mailgun", req); !errors.Is(err, transport.ErrInboundIgnored) {
		t.Fatalf("control ingest err=%v", err)
	}
	sr, err := svc.Store.GetSendRequestByDraft(ctx, asst, d.ID)
	if err != nil || sr.Status != model.SendRequestApproved || sr.DecisionActor != approverAddress {
		t.Fatalf("request after approver change %+v err=%v", sr, err)
	}
}

func TestFrozenFingerprintCoversAttachmentBytes(t *testing.T) {
	t.Parallel()
	svc, u, _, box := testService(t)
	ctx := context.Background()
	asst := assistantPrincipal(u.AccountID, box.ID)
	admin := model.Principal{AccountID: u.AccountID, Admin: true}
	d, err := svc.Store.CreateDraft(ctx, asst, model.Draft{InboxID: box.ID, To: []string{"x@y.test"}, Subject: "s", Text: "b"})
	if err != nil {
		t.Fatal(err)
	}
	rel := "drafts/tamper.bin"
	path := filepath.Join(svc.Config.DataDir, filepath.FromSlash(rel))
	if err = os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, []byte("AAAA"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = svc.Store.AddDraftAttachment(ctx, asst, d.ID, model.DraftAttachment{Filename: "a.bin", ContentType: "application/octet-stream", Size: 4, RawPath: rel}); err != nil {
		t.Fatal(err)
	}
	if _, err = svc.RequestSend(ctx, asst, d.ID, false); err != nil {
		t.Fatal(err)
	}
	// Swap the bytes with the same length; the metadata fingerprint would not
	// notice, but the byte hash must.
	if err = os.WriteFile(path, []byte("BBBB"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = svc.ApproveDraft(ctx, admin, d.ID, "", model.DecisionMethodUI, ""); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("approve after byte swap err=%v", err)
	}
}

// controlRequestFor builds a pending external request and returns its live token.
func controlRequestFor(t *testing.T, svc *app.Service, u model.User, box model.Inbox) string {
	t.Helper()
	if err := svc.Store.SetInboxApprover(context.Background(), u.AccountID, box.ID, approverAddress); err != nil {
		t.Fatal(err)
	}
	asst := assistantPrincipal(u.AccountID, box.ID)
	d, err := svc.Store.CreateDraft(context.Background(), asst, model.Draft{InboxID: box.ID, To: []string{"x@y.test"}, Subject: "proposal", Text: "body"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = svc.RequestSend(context.Background(), asst, d.ID, true); err != nil {
		t.Fatal(err)
	}
	return approvalToken(t, svc, u.AccountID, box.ID)
}

// TestExternalApprovalSenderBinding proves the approval decision is bound to
// the message From address and the one-time token; the provider envelope sender
// is untrusted relay metadata, not an approval input (D140).
func TestExternalApprovalSenderBinding(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("spoofed header with approver envelope is rejected", func(t *testing.T) {
		svc, u, dom, box := testService(t)
		svc.Config.ApprovalExpiryHours = 48
		seedInbound(t, svc, u.AccountID, dom.ID, "mailgun", map[string]any{"signing_key": testMailgunKey})
		token := controlRequestFor(t, svc, u, box)
		body := "[GH-FEEDBACK-BEGIN]\r\n\r\n[GH-FEEDBACK-END]"
		req := mgControlRequestFrom(t, testMailgunKey, "ctl-hdr", box.Address, approverAddress, "Mallory <mallory@evil.test>", "[GH-APPROVE:"+token+"]", body)
		if _, _, err := svc.IngestInbound(ctx, "mailgun", req); !errors.Is(err, transport.ErrInboundIgnored) {
			t.Fatalf("ingest err=%v", err)
		}
		if !pendingRequestStillOpen(t, svc, u, box) {
			t.Fatal("spoofed header authorized the request")
		}
	})

	t.Run("missing envelope with approver header approves", func(t *testing.T) {
		svc, u, dom, box := testService(t)
		svc.Config.ApprovalExpiryHours = 48
		seedInbound(t, svc, u.AccountID, dom.ID, "mailgun", map[string]any{"signing_key": testMailgunKey})
		token := controlRequestFor(t, svc, u, box)
		body := "[GH-FEEDBACK-BEGIN]\r\n\r\n[GH-FEEDBACK-END]"
		req := mgControlRequestFrom(t, testMailgunKey, "ctl-none", box.Address, "", "Ben <"+approverAddress+">", "[GH-APPROVE:"+token+"]", body)
		if _, _, err := svc.IngestInbound(ctx, "mailgun", req); !errors.Is(err, transport.ErrInboundIgnored) {
			t.Fatalf("ingest err=%v", err)
		}
		if pendingRequestStillOpen(t, svc, u, box) {
			t.Fatal("missing envelope blocked a valid From approval")
		}
	})

	t.Run("ESP-rewritten envelope with approver header approves", func(t *testing.T) {
		svc, u, dom, box := testService(t)
		svc.Config.ApprovalExpiryHours = 48
		seedInbound(t, svc, u.AccountID, dom.ID, "mailgun", map[string]any{"signing_key": testMailgunKey})
		token := controlRequestFor(t, svc, u, box)
		body := "[GH-FEEDBACK-BEGIN]\r\n\r\n[GH-FEEDBACK-END]"
		// Brevo and similar ESPs rewrite MAIL FROM to their own bounce address
		// while the message From stays the approver.
		req := mgControlRequestFrom(t, testMailgunKey, "ctl-esp", box.Address, "bounce@esp.test", "Ben <"+approverAddress+">", "[GH-APPROVE:"+token+"]", body)
		if _, _, err := svc.IngestInbound(ctx, "mailgun", req); !errors.Is(err, transport.ErrInboundIgnored) {
			t.Fatalf("ingest err=%v", err)
		}
		if pendingRequestStillOpen(t, svc, u, box) {
			t.Fatal("ESP-rewritten envelope blocked a valid From approval")
		}
	})

	t.Run("matching envelope and header approves", func(t *testing.T) {
		svc, u, dom, box := testService(t)
		svc.Config.ApprovalExpiryHours = 48
		seedInbound(t, svc, u.AccountID, dom.ID, "mailgun", map[string]any{"signing_key": testMailgunKey})
		token := controlRequestFor(t, svc, u, box)
		body := "[GH-FEEDBACK-BEGIN]\r\n\r\n[GH-FEEDBACK-END]"
		req := mgControlRequestFrom(t, testMailgunKey, "ctl-ok", box.Address, approverAddress, "Ben <"+approverAddress+">", "[GH-APPROVE:"+token+"]", body)
		if _, _, err := svc.IngestInbound(ctx, "mailgun", req); !errors.Is(err, transport.ErrInboundIgnored) {
			t.Fatalf("ingest err=%v", err)
		}
		if pendingRequestStillOpen(t, svc, u, box) {
			t.Fatal("valid envelope did not authorize the request")
		}
	})
}

// pendingRequestStillOpen reports whether the most recent send request for the
// inbox is still awaiting a decision.
func pendingRequestStillOpen(t *testing.T, svc *app.Service, u model.User, box model.Inbox) bool {
	t.Helper()
	srs, err := svc.Store.ListSendRequests(context.Background(), model.Principal{AccountID: u.AccountID, Admin: true}, box.ID, false, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(srs) == 0 {
		t.Fatal("no send request found")
	}
	for _, sr := range srs {
		if sr.Status == model.SendRequestPending {
			return true
		}
	}
	return false
}

// TestWorkflowMailIsNotMailboxContent proves the approval email is not a
// mailbox message: it cannot be read, listed or used as a forward/reply source,
// so the token cannot be exfiltrated through the mailbox surface.
func TestWorkflowMailIsNotMailboxContent(t *testing.T) {
	t.Parallel()
	svc, u, _, box := testService(t)
	ctx := context.Background()
	if err := svc.Store.SetInboxApprover(ctx, u.AccountID, box.ID, approverAddress); err != nil {
		t.Fatal(err)
	}
	asst := assistantPrincipal(u.AccountID, box.ID)
	d, err := svc.Store.CreateDraft(ctx, asst, model.Draft{InboxID: box.ID, To: []string{"x@y.test"}, Subject: "proposal", Text: "body"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = svc.RequestSend(ctx, asst, d.ID, true); err != nil {
		t.Fatal(err)
	}
	w := queuedApprovalWorkflow(t, svc, ctx, u.AccountID, box.ID)
	// The workflow id is not a message id.
	if _, err := svc.Store.GetMessageByID(ctx, u.AccountID, w.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("workflow id resolved as a message: %v", err)
	}
	owner := ownerPrincipal(u.AccountID, box.ID)
	if _, err = svc.Send(ctx, owner, app.SendInput{InboxID: box.ID, ForwardOfMessageID: w.ID, To: []string{"leak@outside.test"}, Text: "x"}, ""); err == nil {
		t.Fatal("forward of workflow mail unexpectedly succeeded")
	}
	if _, err = svc.Send(ctx, owner, app.SendInput{InboxID: box.ID, ReplyToMessageID: w.ID, To: []string{"leak@outside.test"}, Text: "x"}, ""); err == nil {
		t.Fatal("reply to workflow mail unexpectedly succeeded")
	}
	msgs, err := svc.Store.ListMessages(ctx, model.Principal{AccountID: u.AccountID, Admin: true}, store.MessageFilter{InboxID: box.ID, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 0 {
		t.Fatalf("workflow mail leaked into mailbox: %+v", msgs)
	}
}

// seedExternalRequest configures the approver, creates a draft and requests the
// send. It returns the draft id and the neutral reference token quoted by a
// plain reply.
func seedExternalRequest(t *testing.T, svc *app.Service, u model.User, box model.Inbox) (string, string) {
	t.Helper()
	if err := svc.Store.SetInboxApprover(context.Background(), u.AccountID, box.ID, approverAddress); err != nil {
		t.Fatal(err)
	}
	asst := assistantPrincipal(u.AccountID, box.ID)
	d, err := svc.Store.CreateDraft(context.Background(), asst, model.Draft{InboxID: box.ID, To: []string{"x@y.test"}, Subject: "proposal", Text: "body"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = svc.RequestSend(context.Background(), asst, d.ID, true); err != nil {
		t.Fatal(err)
	}
	return d.ID, approvalToken(t, svc, u.AccountID, box.ID)
}

// replyBody quotes the approval email's reference line as a webmail client
// would when the approver replies.
func replyBody(firstLine, token string) string {
	return firstLine + "\r\n\r\nOn Mon, Sep 7 2026, Mammoth Mail wrote:\r\n> Reference: [GH-REQUEST:" + token + "]\r\n> --- Draft to send ---\r\n"
}

func TestExternalApprovalApproveByReplyFirstLine(t *testing.T) {
	t.Parallel()
	svc, u, dom, box := testService(t)
	svc.Config.ApprovalExpiryHours = 48
	seedInbound(t, svc, u.AccountID, dom.ID, "mailgun", map[string]any{"signing_key": testMailgunKey})
	ctx := context.Background()
	asst := assistantPrincipal(u.AccountID, box.ID)
	draftID, token := seedExternalRequest(t, svc, u, box)

	req := mgControlRequest(t, testMailgunKey, "ctl-reply-ok", box.Address, "Ben <"+approverAddress+">", "Re: Approval required: proposal", replyBody("Approve", token))
	if _, _, err := svc.IngestInbound(ctx, "mailgun", req); !errors.Is(err, transport.ErrInboundIgnored) {
		t.Fatalf("control ingest err=%v", err)
	}
	sr, err := svc.Store.GetSendRequestByDraft(ctx, asst, draftID)
	if err != nil || sr.Status != model.SendRequestApproved || sr.DecisionMethod != model.DecisionMethodEmail {
		t.Fatalf("request after reply approve %+v err=%v", sr, err)
	}
	// The reply is consumed, never stored as mailbox content.
	inbound, err := svc.Store.ListMessages(ctx, model.Principal{AccountID: u.AccountID, Admin: true}, store.MessageFilter{InboxID: box.ID, Direction: "inbound", Limit: 50})
	if err != nil || len(inbound) != 0 {
		t.Fatalf("reply control mail became inbox content: %+v err=%v", inbound, err)
	}
}

func TestExternalApprovalRejectByReplyFirstLine(t *testing.T) {
	t.Parallel()
	svc, u, dom, box := testService(t)
	svc.Config.ApprovalExpiryHours = 48
	seedInbound(t, svc, u.AccountID, dom.ID, "mailgun", map[string]any{"signing_key": testMailgunKey})
	ctx := context.Background()
	asst := assistantPrincipal(u.AccountID, box.ID)
	draftID, token := seedExternalRequest(t, svc, u, box)

	req := mgControlRequest(t, testMailgunKey, "ctl-reply-rej", box.Address, "Ben <"+approverAddress+">", "Re: Approval required: proposal", replyBody("Please hold until Friday.", token))
	if _, _, err := svc.IngestInbound(ctx, "mailgun", req); !errors.Is(err, transport.ErrInboundIgnored) {
		t.Fatalf("control ingest err=%v", err)
	}
	sr, err := svc.Store.GetSendRequestByDraft(ctx, asst, draftID)
	if err != nil || sr.Status != model.SendRequestRejected || sr.Feedback != "Please hold until Friday." || sr.DecisionActor != approverAddress {
		t.Fatalf("request after reply reject %+v err=%v", sr, err)
	}
}

// TestExternalApprovalReplyQuoteCannotApprove proves the quoted original, which
// always contains the word "Approve" and the control tokens, cannot select the
// action when the approver's own first line is a rejection.
func TestExternalApprovalReplyQuoteCannotApprove(t *testing.T) {
	t.Parallel()
	svc, u, dom, box := testService(t)
	svc.Config.ApprovalExpiryHours = 48
	seedInbound(t, svc, u.AccountID, dom.ID, "mailgun", map[string]any{"signing_key": testMailgunKey})
	ctx := context.Background()
	asst := assistantPrincipal(u.AccountID, box.ID)
	draftID, token := seedExternalRequest(t, svc, u, box)

	body := "Reject\r\n\r\nOn Mon, Sep 7 2026, Mammoth Mail wrote:\r\n> Approve & Send\r\n> Reference: [GH-REQUEST:" + token + "]\r\n> [GH-APPROVE:" + token + "]\r\n"
	req := mgControlRequest(t, testMailgunKey, "ctl-reply-quote", box.Address, "Ben <"+approverAddress+">", "Re: Approval required: proposal", body)
	if _, _, err := svc.IngestInbound(ctx, "mailgun", req); !errors.Is(err, transport.ErrInboundIgnored) {
		t.Fatalf("control ingest err=%v", err)
	}
	sr, err := svc.Store.GetSendRequestByDraft(ctx, asst, draftID)
	if err != nil || sr.Status != model.SendRequestRejected {
		t.Fatalf("quoted approve selected the action: %+v err=%v", sr, err)
	}
}

func TestExternalApprovalApproveByHTMLReply(t *testing.T) {
	t.Parallel()
	svc, u, dom, box := testService(t)
	svc.Config.ApprovalExpiryHours = 48
	seedInbound(t, svc, u.AccountID, dom.ID, "mailgun", map[string]any{"signing_key": testMailgunKey})
	ctx := context.Background()
	asst := assistantPrincipal(u.AccountID, box.ID)
	draftID, token := seedExternalRequest(t, svc, u, box)

	htmlBody := "<p>Approve</p><p>Reference: [GH-REQUEST:" + token + "]</p>"
	req := mgControlHTMLRequest(t, testMailgunKey, "ctl-reply-html", box.Address, "Ben <"+approverAddress+">", "Re: Approval required: proposal", htmlBody)
	if _, _, err := svc.IngestInbound(ctx, "mailgun", req); !errors.Is(err, transport.ErrInboundIgnored) {
		t.Fatalf("control ingest err=%v", err)
	}
	sr, err := svc.Store.GetSendRequestByDraft(ctx, asst, draftID)
	if err != nil || sr.Status != model.SendRequestApproved {
		t.Fatalf("html-only reply not approved: %+v err=%v", sr, err)
	}
}

func TestExternalApprovalReplyFirstLineVariants(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		first   string
		approve bool
	}{
		{"lowercase", "approve", true},
		{"uppercase", "APPROVE", true},
		{"past-tense", "Approved", true},
		{"punctuated", "Approve.", true},
		{"combined", "Approve - looks good", true},
		{"yes", "Yes", true},
		{"yep", "yep", true},
		{"yeah", "yeah", true},
		{"ok", "OK", true},
		{"okay", "okay", true},
		{"accept", "Accept", true},
		{"accepted", "Accepted", true},
		{"confirm", "Confirm", true},
		{"confirmed", "Confirmed", true},
		{"authorize", "Authorize", true},
		{"authorized", "Authorized", true},
		{"authorised", "Authorised", true},
		{"lgtm", "LGTM", true},
		{"y", "Y", true},
		{"affirmative-plus-text", "Yes, ship it", true},
		{"approval-word", "approval requested", false},
		{"unapproved", "unapproved", false},
		{"disapprove", "disapprove", false},
		{"reject", "Reject", false},
		{"no", "no", false},
		{"not-approved", "not approved", false},
		{"empty", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, u, dom, box := testService(t)
			svc.Config.ApprovalExpiryHours = 48
			seedInbound(t, svc, u.AccountID, dom.ID, "mailgun", map[string]any{"signing_key": testMailgunKey})
			ctx := context.Background()
			asst := assistantPrincipal(u.AccountID, box.ID)
			draftID, token := seedExternalRequest(t, svc, u, box)

			req := mgControlRequest(t, testMailgunKey, "ctl-variant-"+tc.name, box.Address, "Ben <"+approverAddress+">", "Re: Approval required: proposal", replyBody(tc.first, token))
			if _, _, err := svc.IngestInbound(ctx, "mailgun", req); !errors.Is(err, transport.ErrInboundIgnored) {
				t.Fatalf("control ingest err=%v", err)
			}
			sr, err := svc.Store.GetSendRequestByDraft(ctx, asst, draftID)
			if err != nil {
				t.Fatal(err)
			}
			want := model.SendRequestRejected
			if tc.approve {
				want = model.SendRequestApproved
			}
			if sr.Status != want {
				t.Fatalf("first line %q: status=%s want=%s", tc.first, sr.Status, want)
			}
		})
	}
}

func TestExternalApprovalReplySenderMismatchIsConsumed(t *testing.T) {
	t.Parallel()
	svc, u, dom, box := testService(t)
	svc.Config.ApprovalExpiryHours = 48
	seedInbound(t, svc, u.AccountID, dom.ID, "mailgun", map[string]any{"signing_key": testMailgunKey})
	ctx := context.Background()
	asst := assistantPrincipal(u.AccountID, box.ID)
	draftID, token := seedExternalRequest(t, svc, u, box)

	req := mgControlRequest(t, testMailgunKey, "ctl-reply-bad", box.Address, "Mallory <mallory@evil.test>", "Re: Approval required: proposal", replyBody("Approve", token))
	if _, _, err := svc.IngestInbound(ctx, "mailgun", req); !errors.Is(err, transport.ErrInboundIgnored) {
		t.Fatalf("control ingest err=%v", err)
	}
	sr, err := svc.Store.GetSendRequestByDraft(ctx, asst, draftID)
	if err != nil || sr.Status != model.SendRequestPending {
		t.Fatalf("mismatched reply changed state: %+v err=%v", sr, err)
	}
	controls, err := svc.Store.ListControlMessages(ctx, u.AccountID, box.ID, 10)
	if err != nil || len(controls) != 1 || controls[0].Outcome != "invalid" {
		t.Fatalf("control records %+v err=%v", controls, err)
	}
}

// TestExternalApprovalReplySurvivesApproverChange proves a reply is bound to the
// request's stored approver, not the inbox's current setting.
func TestExternalApprovalReplySurvivesApproverChange(t *testing.T) {
	t.Parallel()
	svc, u, dom, box := testService(t)
	svc.Config.ApprovalExpiryHours = 48
	seedInbound(t, svc, u.AccountID, dom.ID, "mailgun", map[string]any{"signing_key": testMailgunKey})
	ctx := context.Background()
	asst := assistantPrincipal(u.AccountID, box.ID)
	draftID, token := seedExternalRequest(t, svc, u, box)
	if err := svc.Store.SetInboxApprover(ctx, u.AccountID, box.ID, "replacement@approver.test"); err != nil {
		t.Fatal(err)
	}
	req := mgControlRequest(t, testMailgunKey, "ctl-reply-old", box.Address, "Ben <"+approverAddress+">", "Re: Approval required: proposal", replyBody("Approve", token))
	if _, _, err := svc.IngestInbound(ctx, "mailgun", req); !errors.Is(err, transport.ErrInboundIgnored) {
		t.Fatalf("control ingest err=%v", err)
	}
	sr, err := svc.Store.GetSendRequestByDraft(ctx, asst, draftID)
	if err != nil || sr.Status != model.SendRequestApproved || sr.DecisionActor != approverAddress {
		t.Fatalf("reply after approver change %+v err=%v", sr, err)
	}
}

// TestApprovalEmailShowsBccAndHTMLAlternative proves the approval preview is the
// exact sendable message: the hidden Bcc recipients and the HTML alternative
// (shown as source, never rendered) are present, alongside the text body.
func TestApprovalEmailShowsBccAndHTMLAlternative(t *testing.T) {
	t.Parallel()
	svc, u, _, box := testService(t)
	svc.Config.ApprovalExpiryHours = 48
	ctx := context.Background()
	if err := svc.Store.SetInboxApprover(ctx, u.AccountID, box.ID, approverAddress); err != nil {
		t.Fatal(err)
	}
	asst := assistantPrincipal(u.AccountID, box.ID)
	_, err := svc.Store.CreateDraft(ctx, asst, model.Draft{
		InboxID: box.ID,
		To:      []string{"to@outside.test"},
		CC:      []string{"cc@outside.test"},
		BCC:     []string{"hidden@outside.test"},
		Subject: "preview",
		Text:    "plain body",
		HTML:    "<p>html <b>body</b></p>",
	})
	if err != nil {
		t.Fatal(err)
	}
	// CreateDraft returns the resolved draft; request the send.
	drafts, err := svc.Store.ListDrafts(ctx, asst, box.ID)
	if err != nil || len(drafts) != 1 {
		t.Fatalf("drafts %d err=%v", len(drafts), err)
	}
	if _, err := svc.RequestSend(ctx, asst, drafts[0].ID, false); err != nil {
		t.Fatal(err)
	}
	text, html := approvalEmailParts(t, svc, u.AccountID, box.ID)
	if !strings.Contains(text, "Bcc: hidden@outside.test") {
		t.Fatalf("approval text omits Bcc:\n%s", text)
	}
	if !strings.Contains(text, "plain body") || !strings.Contains(text, "HTML alternative (source)") || !strings.Contains(text, "<p>html <b>body</b></p>") {
		t.Fatalf("approval text does not show both bodies:\n%s", text)
	}
	if !strings.Contains(html, "hidden@outside.test") {
		t.Fatalf("approval html omits Bcc")
	}
	// The HTML alternative must be escaped, not rendered as live markup.
	if strings.Contains(html, "<b>body</b>") || !strings.Contains(html, "&lt;p&gt;html") {
		t.Fatalf("approval html rendered the draft HTML instead of escaping it")
	}
}
