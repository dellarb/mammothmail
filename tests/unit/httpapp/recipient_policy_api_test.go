package httpapp_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/dellarb/mammothmail/internal/model"
)

// TestRecipientPolicyAPI covers the HTTP contract of the send allow list: only
// an Admin may set it, an inbox-owner key cannot lift it or re-point the
// approver, a blocked send answers 403 recipient_not_allowed
// naming the address, including with the legacy approve value.
func TestRecipientPolicyAPI(t *testing.T) {
	t.Parallel()
	svc, h, u, _, box := httpFixture(t)
	admin := adminKey(t, svc, u)
	_, owner, err := svc.Store.CreateAPIKey(context.Background(), u.AccountID, "alerts", false, map[string]string{box.ID: "owner"})
	if err != nil {
		t.Fatal(err)
	}
	patch := func(key, body string) int {
		return apiDo(h, "PATCH", "/v1/inboxes/"+box.ID, key, body).Code
	}

	// A mailbox Owner cannot set the approver or the recipient allow list.
	if code := patch(owner, `{"approver_email":"attacker@evil.test"}`); code != 403 {
		t.Fatalf("owner key set the approver on an unrestricted inbox: %d", code)
	}
	if code := patch(owner, `{"recipient_restricted":false}`); code != 403 {
		t.Fatalf("owner key changed the send allow list: %d", code)
	}
	if code := patch(admin, `{"allowed_recipients":["Me@Outside.test"]}`); code != 200 {
		t.Fatalf("admin set allow list: %d", code)
	}
	got, err := svc.Store.GetInboxInternal(context.Background(), u.AccountID, box.ID)
	if err != nil || !got.RecipientRestricted || len(got.AllowedRecipients) != 1 || got.AllowedRecipients[0] != "me@outside.test" || got.RecipientViolation != "block" {
		t.Fatalf("stored policy %+v err=%v", got, err)
	}
	if code := patch(owner, `{"approver_email":"attacker@evil.test"}`); code != 403 {
		t.Fatalf("owner key re-pointed the approver while restricted: %d", code)
	}
	if code := patch(admin, `{"recipient_violation":"maybe"}`); code != 400 {
		t.Fatalf("invalid recipient_violation accepted: %d", code)
	}

	send := `{"inbox_id":"` + box.ID + `","to":["stranger@outside.test"],"subject":"Alert","text":"disk full"}`
	rr := apiDo(h, "POST", "/v1/send", owner, send)
	var refused struct {
		Code       string   `json:"code"`
		Recipients []string `json:"recipients"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &refused)
	if rr.Code != 403 || refused.Code != "recipient_not_allowed" || len(refused.Recipients) != 1 || refused.Recipients[0] != "stranger@outside.test" {
		t.Fatalf("blocked send: %d %s", rr.Code, rr.Body.String())
	}
	assertSendResponse(t, apiDo(h, "POST", "/v1/send", owner, `{"inbox_id":"`+box.ID+`","to":["me@outside.test"],"subject":"Alert","text":"ok"}`), true)

	if code := patch(admin, `{"recipient_violation":"approve"}`); code != 200 {
		t.Fatalf("admin set approve: %d", code)
	}
	rr = apiDo(h, "POST", "/v1/send", owner, send)
	if rr.Code != 403 || !strings.Contains(rr.Body.String(), "recipient_not_allowed") {
		t.Fatalf("legacy approve setting did not block: %d %s", rr.Code, rr.Body.String())
	}

	oneShot := strings.TrimSuffix(send, "}") + `,"action":"request-send"}`
	rr = apiDo(h, "POST", "/v1/drafts", owner, oneShot)
	if rr.Code != 403 || !strings.Contains(rr.Body.String(), "recipient_not_allowed") {
		t.Fatalf("one-shot request: %d %s", rr.Code, rr.Body.String())
	}

	ctx := context.Background()
	p := model.Principal{AccountID: u.AccountID, Admin: true}
	d, err := svc.Store.CreateDraft(ctx, p, model.Draft{InboxID: box.ID, To: []string{"stranger@outside.test"}, Subject: "Approval", Text: "body"})
	if err != nil {
		t.Fatal(err)
	}
	base := "/v1/drafts/" + d.ID
	for _, route := range []struct{ method, path, body string }{
		{"POST", base + "/request-send", "{}"},
		{"PATCH", base, `{"action":"request-send"}`},
	} {
		rr = apiDo(h, route.method, route.path, owner, route.body)
		if rr.Code != 403 || !strings.Contains(rr.Body.String(), "recipient_not_allowed") {
			t.Fatalf("%s %s: %d %s", route.method, route.path, rr.Code, rr.Body.String())
		}
	}

	if code := patch(admin, `{"allowed_recipients":["stranger@outside.test"]}`); code != 200 {
		t.Fatalf("allow pending recipient: %d", code)
	}
	if rr = apiDo(h, "POST", base+"/request-send", admin, "{}"); rr.Code != 200 {
		t.Fatalf("request allowed send: %d %s", rr.Code, rr.Body.String())
	}
	if code := patch(admin, `{"allowed_recipients":[],"recipient_restricted":true}`); code != 200 {
		t.Fatalf("tighten list: %d", code)
	}
	for _, action := range []string{"/approve", "/send"} {
		rr = apiDo(h, "POST", base+action, owner, "{}")
		if rr.Code != 403 || !strings.Contains(rr.Body.String(), "recipient_not_allowed") {
			t.Fatalf("pending draft %s: %d %s", action, rr.Code, rr.Body.String())
		}
	}
	request, err := svc.Store.GetSendRequestByDraft(ctx, p, d.ID)
	if err != nil || request.Status != model.SendRequestPending || request.MessageID != "" {
		t.Fatalf("refused decision changed request: %+v, %v", request, err)
	}
}

func TestInboxPatchRollsBackSettingsAndAliases(t *testing.T) {
	t.Parallel()
	svc, h, user, domain, box := httpFixture(t)
	admin := adminKey(t, svc, user)
	ctx := t.Context()
	path := "/v1/inboxes/" + box.ID
	patch := func(body string) int {
		t.Helper()
		return apiDo(h, "PATCH", path, admin, body).Code
	}
	oldAlias, newAlias := "old@"+domain.Name, "new@"+domain.Name
	if code := patch(`{"recipient_restricted":true,"aliases":["` + oldAlias + `"],"default_sender":"` + oldAlias + `"}`); code != 200 {
		t.Fatalf("initial settings: %d", code)
	}
	if code := patch(`{"recipient_restricted":false,"display_name":"Changed","aliases":["` + newAlias + `"],"default_sender":"` + newAlias + `","reply_to":"invalid"}`); code != 400 {
		t.Fatalf("rejected settings: %d", code)
	}
	got, err := svc.Store.GetInboxInternal(ctx, user.AccountID, box.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.RecipientRestricted || got.DisplayName != box.DisplayName || len(got.Aliases) != 1 || got.Aliases[0] != oldAlias || got.DefaultSender != oldAlias {
		t.Fatalf("rejected settings were persisted: %+v", got)
	}
}
