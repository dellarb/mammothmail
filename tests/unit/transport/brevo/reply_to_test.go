package brevo_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dellarb/mammothmail/internal/transport"
	"github.com/dellarb/mammothmail/internal/transport/brevo"
)

// TestSendMapsReplyTo uses the message's Reply-To as Brevo's single replyTo
// contact, and refuses a multi-address list rather than dropping addresses.
func TestSendMapsReplyTo(t *testing.T) {
	var body struct {
		ReplyTo struct {
			Name  string `json:"name"`
			Email string `json:"email"`
		} `json:"replyTo"`
	}
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		data, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(data, &body)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"messageId":"<brevo-rt@relay>"}`)
	}))
	defer srv.Close()
	cfg := brevo.Config{APIKey: "xkeysib-test", APIBase: srv.URL}
	msg := transport.OutboundMessage{FromName: "Hermes", FromAddress: "hermes@example.com", To: []string{"friend@example.net"}, ReplyTo: []string{"support@elsewhere.org"}, Subject: "Hi", Text: "body"}

	if _, err := brevo.Send(context.Background(), cfg, msg); err != nil {
		t.Fatal(err)
	}
	if body.ReplyTo.Email != "support@elsewhere.org" || body.ReplyTo.Name != "" {
		t.Fatalf("replyTo %+v", body.ReplyTo)
	}

	msg.ReplyTo = []string{"a@elsewhere.org", "b@elsewhere.org"}
	_, err := brevo.Send(context.Background(), cfg, msg)
	if err == nil || !transport.IsPermanent(err) {
		t.Fatalf("multi-address reply-to: err %v, want permanent", err)
	}
	if calls != 1 {
		t.Fatalf("provider called %d times; a refused message must not be posted", calls)
	}
}
