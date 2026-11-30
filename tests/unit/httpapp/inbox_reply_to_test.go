package httpapp_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dellarb/mammothmail/internal/mailparse"
	"github.com/dellarb/mammothmail/internal/model"
)

// TestInboxDefaultReplyTo covers the persistent per-inbox Reply-To: set, read
// back, applied to sends and drafts that name none, replaced by an explicit one,
// frozen into a draft at save time, validated, and cleared.
func TestInboxDefaultReplyTo(t *testing.T) {
	t.Parallel()
	svc, h, u, _, box := httpFixture(t)
	key := adminKey(t, svc, u)
	replyToOf := func(id string) string {
		t.Helper()
		m, err := svc.Store.GetMessageByID(context.Background(), u.AccountID, id)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(filepath.Join(svc.Config.DataDir, filepath.FromSlash(m.RawPath)))
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := mailparse.ParseBytes(raw)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(parsed.ReplyTo, ",")
	}
	send := func(extra string) string {
		t.Helper()
		return replyToOf(assertSendResponse(t, apiDo(h, "POST", "/v1/send", key, `{"inbox_id":"`+box.ID+`","to":"friend@example.net",`+extra+`"subject":"Hello","text":"body"}`), true).ID)
	}
	newDraft := func(extra string) model.Draft {
		t.Helper()
		rr := apiDo(h, "POST", "/v1/drafts", key, `{"inbox_id":"`+box.ID+`","to":["friend@example.net"],`+extra+`"subject":"D","text":"body"}`)
		var d model.Draft
		if err := json.Unmarshal(rr.Body.Bytes(), &d); err != nil || rr.Code >= 300 {
			t.Fatalf("draft create: %d %s", rr.Code, rr.Body.String())
		}
		return d
	}

	if got := send(""); got != "" {
		t.Fatalf("no default set but Reply-To %q", got)
	}
	if rr := apiDo(h, "PATCH", "/v1/inboxes/"+box.ID, key, `{"reply_to":"not an address"}`); rr.Code != 400 {
		t.Fatalf("invalid default accepted: %d %s", rr.Code, rr.Body.String())
	}
	if rr := apiDo(h, "PATCH", "/v1/inboxes/"+box.ID, key, `{"reply_to":" Team@Elsewhere.org "}`); rr.Code >= 300 {
		t.Fatalf("set default: %d %s", rr.Code, rr.Body.String())
	}
	rr := apiDo(h, "GET", "/v1/inboxes/"+box.ID, key, "")
	var got model.Inbox
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil || len(got.ReplyTo) != 1 || got.ReplyTo[0] != "team@elsewhere.org" {
		t.Fatalf("inbox reply_to %v (%v) %s", got.ReplyTo, err, rr.Body.String())
	}

	if got := send(""); got != "team@elsewhere.org" {
		t.Fatalf("default not applied to send: %q", got)
	}
	if got := send(`"reply_to":[],`); got != "team@elsewhere.org" {
		t.Fatalf("empty reply_to must use the default: %q", got)
	}
	if got := send(`"reply_to":"me@elsewhere.org",`); got != "me@elsewhere.org" {
		t.Fatalf("explicit reply_to must replace the default: %q", got)
	}

	// A draft takes the default when saved; later changes do not alter it.
	d := newDraft("")
	if len(d.ReplyTo) != 1 || d.ReplyTo[0] != "team@elsewhere.org" {
		t.Fatalf("draft did not take the default: %v", d.ReplyTo)
	}
	if rr := apiDo(h, "PATCH", "/v1/inboxes/"+box.ID, key, `{"reply_to":["a@elsewhere.org","b@elsewhere.org"]}`); rr.Code >= 300 {
		t.Fatalf("change default: %d %s", rr.Code, rr.Body.String())
	}
	rr = apiDo(h, "GET", "/v1/drafts/"+d.ID, key, "")
	var again model.Draft
	if err := json.Unmarshal(rr.Body.Bytes(), &again); err != nil || strings.Join(again.ReplyTo, ",") != "team@elsewhere.org" {
		t.Fatalf("saved draft changed with the default: %v %s", again.ReplyTo, rr.Body.String())
	}
	if d2 := newDraft(`"reply_to":["own@elsewhere.org"],`); len(d2.ReplyTo) != 1 || d2.ReplyTo[0] != "own@elsewhere.org" {
		t.Fatalf("explicit draft Reply-To replaced: %v", d2.ReplyTo)
	}

	// Omitted leaves it unchanged; empty clears it.
	if rr := apiDo(h, "PATCH", "/v1/inboxes/"+box.ID, key, `{"display_name":"Renamed"}`); rr.Code >= 300 {
		t.Fatalf("patch: %d", rr.Code)
	}
	if got := send(""); got != "a@elsewhere.org,b@elsewhere.org" {
		t.Fatalf("omitted reply_to changed the default: %q", got)
	}
	if rr := apiDo(h, "PATCH", "/v1/inboxes/"+box.ID, key, `{"reply_to":""}`); rr.Code >= 300 {
		t.Fatalf("clear: %d %s", rr.Code, rr.Body.String())
	}
	if got := send(""); got != "" {
		t.Fatalf("cleared default still applied: %q", got)
	}
}
