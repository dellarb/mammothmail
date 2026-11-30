package httpapp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dellarb/mammothmail/internal/mailparse"
	"github.com/dellarb/mammothmail/internal/model"
)

// TestAPIReplyToOnSendReplyAndDraft covers the reply_to field on every API
// write that can produce mail: send (single-string form), reply (list form),
// rejection of an invalid address, and a draft round-trip.
func TestAPIReplyToOnSendReplyAndDraft(t *testing.T) {
	t.Parallel()
	svc, h, u, _, box := httpFixture(t)
	key := adminKey(t, svc, u)
	replyToOf := func(m model.Message) []string {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(svc.Config.DataDir, filepath.FromSlash(m.RawPath)))
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := mailparse.ParseBytes(raw)
		if err != nil {
			t.Fatal(err)
		}
		return parsed.ReplyTo
	}
	stored := func(id string) model.Message {
		t.Helper()
		m, err := svc.Store.GetMessageByID(context.Background(), u.AccountID, id)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}

	sent := assertSendResponse(t, apiDo(h, "POST", "/v1/send", key, `{"inbox_id":"`+box.ID+`","to":"friend@example.net","reply_to":"Support@Elsewhere.org","subject":"Hello","text":"body"}`), true)
	if got := replyToOf(stored(sent.ID)); len(got) != 1 || got[0] != "support@elsewhere.org" {
		t.Fatalf("send Reply-To %v", got)
	}

	original := seedInbound(t, svc, box, "rt", "<rt@test>", "Original", "original body")
	replied := assertSendResponse(t, apiDo(h, "POST", "/v1/messages/"+original.ID+"/reply", key, `{"text":"thanks","reply_to":["a@elsewhere.org","b@elsewhere.org"]}`), true)
	if got := replyToOf(stored(replied.ID)); strings.Join(got, ",") != "a@elsewhere.org,b@elsewhere.org" {
		t.Fatalf("reply Reply-To %v", got)
	}

	if rr := apiDo(h, "POST", "/v1/send", key, `{"inbox_id":"`+box.ID+`","to":"friend@example.net","reply_to":"not an address","subject":"Hello","text":"body"}`); rr.Code != 400 {
		t.Fatalf("invalid reply_to: %d %s", rr.Code, rr.Body.String())
	}

	rr := apiDo(h, "POST", "/v1/drafts", key, `{"inbox_id":"`+box.ID+`","to":["friend@example.net"],"reply_to":["help@elsewhere.org"],"subject":"Draft","text":"body"}`)
	var draft model.Draft
	if err := json.Unmarshal(rr.Body.Bytes(), &draft); err != nil || rr.Code >= 300 {
		t.Fatalf("draft create: %d %s", rr.Code, rr.Body.String())
	}
	if len(draft.ReplyTo) != 1 || draft.ReplyTo[0] != "help@elsewhere.org" {
		t.Fatalf("draft reply_to %v", draft.ReplyTo)
	}
	// PATCH with an explicit empty list clears it; omitting it leaves it alone.
	if rr := apiDo(h, "PATCH", "/v1/drafts/"+draft.ID, key, `{"subject":"Renamed"}`); rr.Code >= 300 {
		t.Fatalf("patch: %d %s", rr.Code, rr.Body.String())
	}
	got, err := svc.Store.GetDraft(context.Background(), model.Principal{AccountID: u.AccountID, Admin: true}, draft.ID)
	if err != nil || len(got.ReplyTo) != 1 {
		t.Fatalf("reply_to lost on unrelated patch: %v %v", got.ReplyTo, err)
	}
	if rr := apiDo(h, "PATCH", "/v1/drafts/"+draft.ID, key, `{"reply_to":[]}`); rr.Code >= 300 {
		t.Fatalf("patch clear: %d %s", rr.Code, rr.Body.String())
	}
	got, _ = svc.Store.GetDraft(context.Background(), model.Principal{AccountID: u.AccountID, Admin: true}, draft.ID)
	if len(got.ReplyTo) != 0 {
		t.Fatalf("reply_to not cleared: %v", got.ReplyTo)
	}
}

// TestComposeFormReplyTo proves the compose form offers a Reply-To field and
// that saving it as a draft stores it and shows it again on edit.
func TestComposeFormReplyTo(t *testing.T) {
	t.Parallel()
	svc, h, u, _, box := httpFixture(t)
	cookie, csrf := uiSession(t, svc, u.ID)

	getRR := httptest.NewRecorder()
	getReq := httptest.NewRequest("GET", "/ui/inboxes/"+box.ID+"/compose", nil)
	getReq.AddCookie(cookie)
	h.ServeHTTP(getRR, getReq)
	if getRR.Code != 200 || !strings.Contains(getRR.Body.String(), `name="reply_to"`) {
		t.Fatalf("compose form lacks a reply_to field: %d", getRR.Code)
	}

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("_csrf", csrf)
	_ = mw.WriteField("to", "friend@example.net")
	_ = mw.WriteField("reply_to", "help@elsewhere.org")
	_ = mw.WriteField("subject", "hi")
	_ = mw.WriteField("text", "body")
	_ = mw.WriteField("action", "draft")
	_ = mw.Close()
	req := httptest.NewRequest("POST", "/ui/inboxes/"+box.ID+"/send", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.AddCookie(cookie)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != 303 {
		t.Fatalf("draft save: %d %s", rr.Code, rr.Body.String())
	}
	p := model.Principal{AccountID: u.AccountID, Admin: true}
	drafts, err := svc.Store.ListDraftsPaged(context.Background(), p, box.ID, "", 10)
	if err != nil || len(drafts) != 1 {
		t.Fatalf("drafts %v %v", drafts, err)
	}
	if len(drafts[0].ReplyTo) != 1 || drafts[0].ReplyTo[0] != "help@elsewhere.org" {
		t.Fatalf("draft reply-to %v", drafts[0].ReplyTo)
	}

	editRR := httptest.NewRecorder()
	editReq := httptest.NewRequest("GET", "/ui/inboxes/"+box.ID+"/drafts/"+drafts[0].ID+"/edit", nil)
	editReq.AddCookie(cookie)
	h.ServeHTTP(editRR, editReq)
	if !strings.Contains(editRR.Body.String(), `name="reply_to" value="help@elsewhere.org"`) {
		t.Fatalf("draft edit does not show the saved reply-to: %d", editRR.Code)
	}
}
