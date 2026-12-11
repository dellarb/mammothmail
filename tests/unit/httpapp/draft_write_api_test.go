package httpapp_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/dellarb/mammothmail/internal/model"
)

func draftPayload(inboxID string, extra map[string]any) string {
	m := map[string]any{"inbox_id": inboxID, "to": []string{"friend@example.net"}, "subject": "Hi", "text": "body"}
	for k, v := range extra {
		m[k] = v
	}
	b, _ := json.Marshal(m)
	return string(b)
}

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

func TestAPICreateDraftWithInlineAttachments(t *testing.T) {
	t.Parallel()
	svc, h, u, _, box := httpFixture(t)
	ctx := context.Background()
	_, asstKey, err := svc.Store.CreateAPIKey(ctx, u.AccountID, "asst", false, map[string]string{box.ID: "assistant"})
	if err != nil {
		t.Fatal(err)
	}
	payload := draftPayload(box.ID, map[string]any{
		"attachments": []map[string]any{{"filename": "a.txt", "content_type": "text/plain", "content": b64("hello")}},
	})
	rr := apiDo(h, "POST", "/v1/drafts", asstKey, payload)
	if rr.Code != 201 {
		t.Fatalf("create %d %s", rr.Code, rr.Body.String())
	}
	var d model.Draft
	if err := json.Unmarshal(rr.Body.Bytes(), &d); err != nil {
		t.Fatalf("decode %v %s", err, rr.Body.String())
	}
	if len(d.Attachments) != 1 || d.Attachments[0].Filename != "a.txt" {
		t.Fatalf("attachments not in draft response: %s", rr.Body.String())
	}
	// A GET returns the attachment metadata too.
	rr = apiDo(h, "GET", "/v1/drafts/"+d.ID, asstKey, "")
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"filename":"a.txt"`) {
		t.Fatalf("get draft %d %s", rr.Code, rr.Body.String())
	}
	// And the bytes are downloadable.
	rr = apiDo(h, "GET", "/v1/drafts/"+d.ID+"/attachments/"+d.Attachments[0].ID, asstKey, "")
	if rr.Code != 200 || rr.Body.String() != "hello" {
		t.Fatalf("download %d %q", rr.Code, rr.Body.String())
	}
	if cd := rr.Header().Get("Content-Disposition"); !strings.Contains(cd, "attachment") {
		t.Fatalf("disposition %q", cd)
	}
}

func TestAPIPatchDraftIsPartial(t *testing.T) {
	t.Parallel()
	svc, h, u, _, box := httpFixture(t)
	ctx := context.Background()
	_, asstKey, err := svc.Store.CreateAPIKey(ctx, u.AccountID, "asst", false, map[string]string{box.ID: "assistant"})
	if err != nil {
		t.Fatal(err)
	}
	d := createDraft(t, h, asstKey, box.ID)

	// Patch only the subject; to/text must be preserved.
	rr := apiDo(h, "PATCH", "/v1/drafts/"+d.ID, asstKey, `{"subject":"changed"}`)
	if rr.Code != 200 {
		t.Fatalf("patch %d %s", rr.Code, rr.Body.String())
	}
	var got model.Draft
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Subject != "changed" || len(got.To) != 1 || got.To[0] != "friend@example.net" || got.Text != "body" {
		t.Fatalf("partial patch clobbered fields: %+v", got)
	}
}

func TestAPIOneShotRequestSendFromAssistant(t *testing.T) {
	t.Parallel()
	svc, h, u, _, box := httpFixture(t)
	ctx := context.Background()
	_, asstKey, err := svc.Store.CreateAPIKey(ctx, u.AccountID, "asst", false, map[string]string{box.ID: "assistant"})
	if err != nil {
		t.Fatal(err)
	}
	_, ownerKey, err := svc.Store.CreateAPIKey(ctx, u.AccountID, "owner", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Assistant creates, attaches and submits for approval in one request.
	payload := draftPayload(box.ID, map[string]any{
		"action":      "request-send",
		"attachments": []map[string]any{{"filename": "q.pdf", "content_type": "application/pdf", "content": b64("pdf-bytes")}},
	})
	rr := apiDo(h, "POST", "/v1/drafts", asstKey, payload)
	if rr.Code != 201 {
		t.Fatalf("one-shot request-send %d %s", rr.Code, rr.Body.String())
	}
	var d model.Draft
	if err := json.Unmarshal(rr.Body.Bytes(), &d); err != nil {
		t.Fatal(err)
	}
	if d.Status != model.DraftStatusPendingApproval || len(d.Attachments) != 1 {
		t.Fatalf("not frozen with attachment: %s", rr.Body.String())
	}
	// The frozen draft is approved by the owner and queued.
	rr = apiDo(h, "POST", "/v1/drafts/"+d.ID+"/approve", ownerKey, `{}`)
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"queued":true`) {
		t.Fatalf("approve %d %s", rr.Code, rr.Body.String())
	}
}

func TestAPIRequestSendEndpointWithAttachments(t *testing.T) {
	t.Parallel()
	svc, h, u, _, box := httpFixture(t)
	ctx := context.Background()
	_, asstKey, err := svc.Store.CreateAPIKey(ctx, u.AccountID, "asst", false, map[string]string{box.ID: "assistant"})
	if err != nil {
		t.Fatal(err)
	}
	d := createDraft(t, h, asstKey, box.ID)
	payload := `{"subject":"Reviewed","attachments":[{"filename":"r.txt","content_type":"text/plain","content":"` + b64("r") + `"}]}`
	rr := apiDo(h, "POST", "/v1/drafts/"+d.ID+"/request-send", asstKey, payload)
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"status":"pending_approval"`) || !strings.Contains(rr.Body.String(), `"filename":"r.txt"`) {
		t.Fatalf("request-send with attachment %d %s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), `"subject":"Reviewed"`) {
		t.Fatalf("request-send override not applied: %s", rr.Body.String())
	}
}

func TestAPIDraftUnknownAction(t *testing.T) {
	t.Parallel()
	svc, h, u, _, box := httpFixture(t)
	ctx := context.Background()
	_, ownerKey, err := svc.Store.CreateAPIKey(ctx, u.AccountID, "owner", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	rr := apiDo(h, "POST", "/v1/drafts", ownerKey, draftPayload(box.ID, map[string]any{"action": "teleport"}))
	if rr.Code != 400 || !strings.Contains(rr.Body.String(), "unknown action") {
		t.Fatalf("unknown action %d %s", rr.Code, rr.Body.String())
	}
}

func TestAPIOneShotSendFromOwnerWithOverride(t *testing.T) {
	t.Parallel()
	svc, h, u, _, box := httpFixture(t)
	ctx := context.Background()
	_, ownerKey, err := svc.Store.CreateAPIKey(ctx, u.AccountID, "owner", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	d := createDraft(t, h, ownerKey, box.ID)
	payload := `{"subject":"Edited","attachments":[{"filename":"x.txt","content_type":"text/plain","content":"` + b64("x") + `"}]}`
	rr := apiDo(h, "POST", "/v1/drafts/"+d.ID+"/send", ownerKey, payload)
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"queued":true`) {
		t.Fatalf("one-shot send %d %s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), `"provider_message_id"`) {
		t.Fatalf("send response missing provider_message_id: %s", rr.Body.String())
	}
}

func TestAPIDraftSenderAliasAndListPaging(t *testing.T) {
	t.Parallel()
	svc, h, u, _, box := httpFixture(t)
	ctx := context.Background()
	_, ownerKey, err := svc.Store.CreateAPIKey(ctx, u.AccountID, "owner", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	// sender is accepted as an alias for from_address.
	rr := apiDo(h, "POST", "/v1/drafts", ownerKey, `{"inbox_id":"`+box.ID+`","sender":"`+box.Address+`","to":["a@b.c"],"text":"x"}`)
	if rr.Code != 201 {
		t.Fatalf("sender alias %d %s", rr.Code, rr.Body.String())
	}
	// limit caps the list.
	_ = createDraft(t, h, ownerKey, box.ID)
	rr = apiDo(h, "GET", "/v1/drafts?inbox="+box.ID+"&limit=1", ownerKey, "")
	if rr.Code != 200 {
		t.Fatalf("list %d %s", rr.Code, rr.Body.String())
	}
	var list []model.Draft
	if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil || len(list) != 1 {
		t.Fatalf("limit not applied: %v %s", err, rr.Body.String())
	}
}

func TestAPIInboxCreateAcceptsLocalpartSpelling(t *testing.T) {
	t.Parallel()
	svc, h, u, dom, _ := httpFixture(t)
	ctx := context.Background()
	_, adminKey, err := svc.Store.CreateAPIKey(ctx, u.AccountID, "admin", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	rr := apiDo(h, "POST", "/v1/inboxes", adminKey, `{"domain_id":"`+dom.ID+`","localpart":"agentx","display_name":"Agent X"}`)
	if rr.Code != 201 || !strings.Contains(rr.Body.String(), "agentx@") {
		t.Fatalf("localpart alias %d %s", rr.Code, rr.Body.String())
	}
}

// TestAPICustomFromName covers the per-inbox custom From name opt-in over the
// API: ignored while the flag is off, honoured on draft writes and direct
// sends while it is on, clearable by an explicit empty patch, and rejected
// when invalid while on.
func TestAPICustomFromName(t *testing.T) {
	t.Parallel()
	svc, h, u, _, box := httpFixture(t)
	ctx := context.Background()
	_, ownerKey, err := svc.Store.CreateAPIKey(ctx, u.AccountID, "owner", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Flag off: from_name on create is ignored; the resolved inbox name stands.
	rr := apiDo(h, "POST", "/v1/drafts", ownerKey, draftPayload(box.ID, map[string]any{"from_name": "Alerts Bot"}))
	if rr.Code != 201 {
		t.Fatalf("create draft %d %s", rr.Code, rr.Body.String())
	}
	var d model.Draft
	if err := json.Unmarshal(rr.Body.Bytes(), &d); err != nil {
		t.Fatal(err)
	}
	if d.FromName != "Hermes" {
		t.Fatalf("flag off: draft from_name %q, want Hermes", d.FromName)
	}

	// Turning the flag on through the inbox patch.
	rr = apiDo(h, "PATCH", "/v1/inboxes/"+box.ID, ownerKey, `{"allow_custom_from_name":true}`)
	if rr.Code != 200 {
		t.Fatalf("patch inbox %d %s", rr.Code, rr.Body.String())
	}
	var patched model.Inbox
	if err := json.Unmarshal(rr.Body.Bytes(), &patched); err != nil {
		t.Fatal(err)
	}
	if !patched.AllowCustomFromName {
		t.Fatalf("patch inbox did not set allow_custom_from_name: %s", rr.Body.String())
	}

	// Draft patch honours from_name; an explicit empty clears it back.
	rr = apiDo(h, "PATCH", "/v1/drafts/"+d.ID, ownerKey, `{"from_name":"Alerts Bot"}`)
	if rr.Code != 200 {
		t.Fatalf("patch draft %d %s", rr.Code, rr.Body.String())
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &d); err != nil {
		t.Fatal(err)
	}
	if d.FromName != "Alerts Bot" {
		t.Fatalf("flag on: draft from_name %q, want Alerts Bot", d.FromName)
	}
	rr = apiDo(h, "PATCH", "/v1/drafts/"+d.ID, ownerKey, `{"from_name":""}`)
	if rr.Code != 200 {
		t.Fatalf("clear draft name %d %s", rr.Code, rr.Body.String())
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &d); err != nil {
		t.Fatal(err)
	}
	if d.FromName != "Hermes" {
		t.Fatalf("cleared draft from_name %q, want Hermes", d.FromName)
	}
	if rr = apiDo(h, "PATCH", "/v1/drafts/"+d.ID, ownerKey, `{"from_name":"Alerts Bot"}`); rr.Code != 200 {
		t.Fatalf("re-patch draft %d %s", rr.Code, rr.Body.String())
	}

	// Sending the draft carries the custom name onto the wire message.
	rr = apiDo(h, "POST", "/v1/drafts/"+d.ID+"/send", ownerKey, "")
	msg := assertSendResponse(t, rr, true)
	if msg.From.Name != "Alerts Bot" {
		t.Fatalf("draft send from_name %q, want Alerts Bot", msg.From.Name)
	}

	// Direct sends honour from_name while on and reject an invalid one.
	rr = apiDo(h, "POST", "/v1/send", ownerKey, `{"inbox_id":"`+box.ID+`","from_name":"Direct Bot","to":"friend@example.net","subject":"Hi","text":"hello"}`)
	msg = assertSendResponse(t, rr, true)
	if msg.From.Name != "Direct Bot" {
		t.Fatalf("direct send from_name %q, want Direct Bot", msg.From.Name)
	}
	rr = apiDo(h, "POST", "/v1/send", ownerKey, "{\"inbox_id\":\""+box.ID+"\",\"from_name\":\"Bad\\rName\",\"to\":\"friend@example.net\",\"subject\":\"Hi\",\"text\":\"hello\"}")
	if rr.Code != 400 {
		t.Fatalf("invalid from_name %d %s, want 400", rr.Code, rr.Body.String())
	}

	// Flag back off: a supplied name is ignored again, without failing.
	if rr = apiDo(h, "PATCH", "/v1/inboxes/"+box.ID, ownerKey, `{"allow_custom_from_name":false}`); rr.Code != 200 {
		t.Fatalf("patch inbox off %d %s", rr.Code, rr.Body.String())
	}
	rr = apiDo(h, "POST", "/v1/send", ownerKey, `{"inbox_id":"`+box.ID+`","from_name":"Direct Bot","to":"friend@example.net","subject":"Hi","text":"hello"}`)
	msg = assertSendResponse(t, rr, true)
	if msg.From.Name != "Hermes" {
		t.Fatalf("flag off again: from_name %q, want Hermes", msg.From.Name)
	}
}
