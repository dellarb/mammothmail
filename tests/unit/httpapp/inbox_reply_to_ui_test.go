package httpapp_test

import (
	"context"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// TestInboxReplyToUIRoundTrip saves the Identity tab's Reply-To field, checks
// the dashboard renders it for the editor and the compose form shows it as the
// default, that a form without the field leaves it alone, and that an invalid
// value is rejected without changing anything.
func TestInboxReplyToUIRoundTrip(t *testing.T) {
	t.Parallel()
	svc, h, u, _, box := httpFixture(t)
	cookie, csrf := uiSession(t, svc, u.ID)
	post := func(f url.Values) int {
		f.Set("_csrf", csrf)
		rr := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/ui/inboxes/"+box.ID+"/edit", strings.NewReader(f.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(cookie)
		h.ServeHTTP(rr, req)
		return rr.Code
	}
	current := func() string {
		got, err := svc.Store.GetInboxInternal(context.Background(), u.AccountID, box.ID)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(got.ReplyTo, ",")
	}
	get := func(path string) string {
		rr := httptest.NewRecorder()
		req := httptest.NewRequest("GET", path, nil)
		req.AddCookie(cookie)
		h.ServeHTTP(rr, req)
		if rr.Code != 200 {
			t.Fatalf("GET %s: %d", path, rr.Code)
		}
		return rr.Body.String()
	}

	if code := post(url.Values{"display": {"Hermes"}, "reply_to": {"Team@Elsewhere.org, help@elsewhere.org"}}); code != 303 {
		t.Fatalf("save %d", code)
	}
	if got := current(); got != "team@elsewhere.org,help@elsewhere.org" {
		t.Fatalf("saved reply_to %q", got)
	}
	if body := get("/"); !strings.Contains(body, `id="inbox-edit-reply-to"`) || !strings.Contains(body, `data-reply-to="team@elsewhere.org, help@elsewhere.org"`) {
		t.Fatal("dashboard missing the Reply-To field or its current value")
	}
	if body := get("/ui/inboxes/" + box.ID + "/compose"); !strings.Contains(body, "Default: team@elsewhere.org, help@elsewhere.org") {
		t.Fatal("compose form does not show the inbox default")
	}

	if code := post(url.Values{"display": {"Hermes"}}); code != 303 || current() != "team@elsewhere.org,help@elsewhere.org" {
		t.Fatalf("form without reply_to changed it: %d %q", code, current())
	}
	if code := post(url.Values{"display": {"Hermes"}, "reply_to": {"not an address"}}); code == 303 && current() != "team@elsewhere.org,help@elsewhere.org" {
		t.Fatalf("invalid value changed the setting: %q", current())
	} else if current() != "team@elsewhere.org,help@elsewhere.org" {
		t.Fatalf("invalid value changed the setting: %q", current())
	}
	if code := post(url.Values{"display": {"Hermes"}, "reply_to": {""}}); code != 303 || current() != "" {
		t.Fatalf("clear: %d %q", code, current())
	}
}
