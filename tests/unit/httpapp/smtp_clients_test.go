package httpapp_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/dellarb/mammothmail/internal/auth"
)

func TestSMTPClientUI(t *testing.T) {
	t.Parallel()
	svc, handler, user, _, inbox := httpFixture(t)
	cookie, csrf := uiSession(t, svc, user.ID)
	postJSON := func(path string, values url.Values) *httptest.ResponseRecorder {
		values.Set("_csrf", csrf)
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(values.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Accept", "application/json")
		req.AddCookie(cookie)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		return response
	}
	create := func() *httptest.ResponseRecorder {
		return postJSON("/ui/keys", url.Values{"type": {"smtp"}, "name": {"Example application"}, "inbox": {inbox.ID}, "role": {"assistant"}})
	}
	if res := create(); res.Code != http.StatusBadRequest {
		t.Fatalf("create with listener disabled: %d", res.Code)
	}
	svc.Config.SMTPSubmissionAddr = ":587"
	svc.Config.SMTPSubmissionHost = "submit.example.com"
	svc.Config.SMTPSubmissionCertFile, svc.Config.SMTPSubmissionKeyFile = "cert.pem", "key.pem"
	svc.Config.SMTPSubmissionRequireTLS = true
	response := create()
	if response.Code != http.StatusCreated || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("create SMTP client: %d, cache policy %q", response.Code, response.Header().Get("Cache-Control"))
	}
	var result map[string]string
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	clients, err := svc.Store.ListSMTPClients(context.Background(), user.AccountID)
	if err != nil || len(clients) != 1 || clients[0].InboxID != inbox.ID || clients[0].Role != "assistant" {
		t.Fatalf("unexpected SMTP clients: %+v, %v", clients, err)
	}
	details := result["secret"]
	_, password, ok := strings.Cut(details, "Password: ")
	if !ok || password == "" || !strings.Contains(details, "Username: "+clients[0].ID) || !strings.Contains(details, "Encryption: STARTTLS") {
		t.Fatal("creation omitted SMTP setup details")
	}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(cookie)
	dashboard := httptest.NewRecorder()
	handler.ServeHTTP(dashboard, req)
	body := dashboard.Body.String()
	if dashboard.Code != http.StatusOK || !strings.Contains(body, `<option value="smtp">SMTP</option>`) ||
		!strings.Contains(body, `<td>Example application</td><td>SMTP</td>`) ||
		!strings.Contains(body, `data-id="`+clients[0].ID+`" data-kind="smtp"`) ||
		!strings.Contains(body, `data-inbox="`+inbox.ID+`" data-role="assistant"`) ||
		!strings.Contains(body, `<option value="`+inbox.ID+`">`+inbox.Address+`</option>`) ||
		strings.Contains(body, password) {
		t.Fatalf("dashboard omitted SMTP controls or revealed a password, status %d", dashboard.Code)
	}
	id := clients[0].ID
	path := "/ui/smtp-clients/" + id
	ctx := context.Background()
	member := accessMember(t, svc, user.AccountID, user.ID, "smtp-member@example.com", inbox.ID)
	memberCookie, memberCSRF := uiSession(t, svc, member.ID)
	foreignAdmin, err := svc.Store.CreateAccountAndAdmin(ctx, "Other", "smtp-other@example.com", "correct horse battery staple", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	foreignCookie, foreignCSRF := uiSession(t, svc, foreignAdmin.ID)
	for _, tc := range []struct {
		name       string
		cookie     *http.Cookie
		csrf, role string
		want       int
	}{
		{"missing CSRF", cookie, "", "owner", http.StatusForbidden},
		{"mailbox owner", memberCookie, memberCSRF, "owner", http.StatusForbidden},
		{"foreign admin", foreignCookie, foreignCSRF, "owner", http.StatusBadRequest},
		{"invalid role", cookie, csrf, "read", http.StatusBadRequest},
		{"account admin", cookie, csrf, "owner", http.StatusSeeOther},
	} {
		res := domainPost(t, handler, tc.cookie, path+"/edit", url.Values{"_csrf": {tc.csrf}, "role": {tc.role}})
		if res.Code != tc.want {
			t.Fatalf("%s role edit status = %d, want %d", tc.name, res.Code, tc.want)
		}
	}
	hash := auth.HashToken(password)
	p, inboxID, err := svc.Store.SMTPClientPrincipal(ctx, id, hash)
	if err != nil || inboxID != inbox.ID || p.MailboxRoles[inboxID] != "owner" {
		t.Fatalf("role edit did not preserve the credential and inbox: %v", err)
	}
	rotated := postJSON(path+"/rotate", url.Values{})
	if rotated.Code != http.StatusOK || rotated.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("rotate status %d, cache policy %q", rotated.Code, rotated.Header().Get("Cache-Control"))
	}
	if err := json.Unmarshal(rotated.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	_, replacement, ok := strings.Cut(result["secret"], "Password: ")
	if !ok || replacement == "" || password == replacement {
		t.Fatal("rotation omitted a replacement password")
	}
	if _, _, err := svc.Store.SMTPClientPrincipal(ctx, id, hash); err == nil {
		t.Fatal("old password still works after rotation")
	}
	p, inboxID, err = svc.Store.SMTPClientPrincipal(ctx, id, auth.HashToken(replacement))
	if err != nil || inboxID != inbox.ID || p.MailboxRoles[inboxID] != "owner" {
		t.Fatalf("rotation did not preserve the inbox and role: %v", err)
	}
	res := domainPost(t, handler, cookie, path+"/delete", url.Values{"_csrf": {csrf}, "confirm": {clients[0].Name}})
	if res.Code != http.StatusSeeOther {
		t.Fatalf("revoke status %d", res.Code)
	}
}
