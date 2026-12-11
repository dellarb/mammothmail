package app_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/dellarb/mammothmail/internal/app"
	"github.com/dellarb/mammothmail/internal/model"
)

func setRecipientPolicy(t *testing.T, svc *app.Service, accountID, inboxID string, allowed []string, violation string) {
	t.Helper()
	on := true
	if err := svc.Store.SetInboxRecipientPolicy(context.Background(), accountID, inboxID, &allowed, &on, &violation); err != nil {
		t.Fatal(err)
	}
}

// TestRecipientPolicyBlocksUnlistedSends checks all recipients: listed, domain
// pattern and own addresses go out; any unlisted To, Cc or Bcc refuses the
// whole send and names the unlisted address. An unrestricted inbox is unaffected.
func TestRecipientPolicyBlocksUnlistedSends(t *testing.T) {
	t.Parallel()
	svc, u, _, box := testService(t)
	ctx := context.Background()
	key := model.Principal{AccountID: u.AccountID, MailboxRoles: map[string]string{box.ID: "owner"}}
	send := func(to, cc, bcc []string) (app.SendResult, error) {
		return svc.Send(ctx, key, app.SendInput{InboxID: box.ID, To: to, CC: cc, BCC: bcc, Subject: "Alert", Text: "disk full"}, "")
	}

	if _, err := send([]string{"stranger@outside.test"}, nil, nil); err != nil {
		t.Fatalf("unrestricted inbox refused a send: %v", err)
	}
	setRecipientPolicy(t, svc, u.AccountID, box.ID, []string{"me@outside.test", "*@team.test"}, model.RecipientViolationBlock)

	for name, tc := range map[string][3][]string{
		"listed":         {{"Me <ME@outside.test>"}},
		"domain pattern": {{"ops@team.test"}},
		"own address":    {{box.Address}, {"me@outside.test"}},
	} {
		res, err := send(tc[0], tc[1], tc[2])
		if err != nil || res.Message.ID == "" {
			t.Fatalf("%s: want queued, got message=%q err=%v", name, res.Message.ID, err)
		}
	}
	for name, tc := range map[string][3][]string{
		"to":  {{"stranger@outside.test"}},
		"cc":  {{"me@outside.test"}, {"stranger@outside.test"}},
		"bcc": {{"me@outside.test"}, nil, {"stranger@outside.test"}},
	} {
		_, err := send(tc[0], tc[1], tc[2])
		var notAllowed *app.RecipientsNotAllowedError
		if !errors.As(err, &notAllowed) || len(notAllowed.Recipients) != 1 || notAllowed.Recipients[0] != "stranger@outside.test" {
			t.Fatalf("%s: want recipient_not_allowed naming stranger, got %v", name, err)
		}
	}
	// One field holding a comma list is checked address by address: an allowed
	// address after the comma must not carry an unlisted one through.
	for _, to := range []string{"stranger@outside.test, ops@team.test", "Stranger <stranger@outside.test>; ops@team.test"} {
		_, err := send([]string{to}, nil, nil)
		var notAllowed *app.RecipientsNotAllowedError
		if !errors.As(err, &notAllowed) || len(notAllowed.Recipients) != 1 || notAllowed.Recipients[0] != "stranger@outside.test" {
			t.Fatalf("comma list %q: want recipient_not_allowed naming stranger, got %v", to, err)
		}
	}
	res, err := send([]string{"me@outside.test, ops@team.test"}, nil, nil)
	if err != nil || len(res.Message.To) != 2 {
		t.Fatalf("listed comma list: want two queued recipients, got to=%v err=%v", res.Message.To, err)
	}
	// A browser session is held to the same list.
	session := model.Principal{AccountID: u.AccountID, UserID: u.ID, Admin: true, ViaSession: true}
	if _, err := svc.Send(ctx, session, app.SendInput{InboxID: box.ID, To: []string{"stranger@outside.test"}, Subject: "x", Text: "y"}, ""); err == nil {
		t.Fatal("web UI session bypassed the send allow list")
	}
}

func TestRecipientPolicyLegacySettingAndSendRetry(t *testing.T) {
	t.Parallel()
	svc, u, _, box := testService(t)
	ctx := context.Background()
	setRecipientPolicy(t, svc, u.AccountID, box.ID, nil, model.RecipientViolationBlock)

	// Simulate a database written before the block-only policy.
	db, err := sql.Open("sqlite3", svc.Store.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.ExecContext(ctx, "UPDATE inboxes SET recipient_violation='approve' WHERE id=?", box.ID); err != nil {
		t.Fatal(err)
	}
	box, err = svc.Store.GetInboxInternal(ctx, u.AccountID, box.ID)
	if err != nil || box.RecipientViolation != model.RecipientViolationBlock {
		t.Fatalf("legacy inbox policy = %q, %v", box.RecipientViolation, err)
	}

	key := model.Principal{AccountID: u.AccountID, MailboxRoles: map[string]string{box.ID: "owner"}}
	in := app.SendInput{InboxID: box.ID, To: []string{"stranger@outside.test"}, Subject: "Alert", Text: "disk full"}
	for i := 0; i < 2; i++ {
		var notAllowed *app.RecipientsNotAllowedError
		if _, err := svc.Send(ctx, key, in, "retry-key"); !errors.As(err, &notAllowed) {
			t.Fatalf("attempt %d: want recipient refusal, got %v", i+1, err)
		}
	}
	drafts, err := svc.Store.ListDrafts(ctx, key, box.ID)
	if err != nil || len(drafts) != 0 {
		t.Fatalf("refused send created a draft: %d drafts, err=%v", len(drafts), err)
	}
	msgs, err := svc.Store.ListOutbox(ctx, key, box.ID, 10)
	if err != nil || len(msgs) != 0 {
		t.Fatalf("refused send queued a message: %d messages, err=%v", len(msgs), err)
	}

	setRecipientPolicy(t, svc, u.AccountID, box.ID, in.To, model.RecipientViolationBlock)
	sent, err := svc.Send(ctx, key, in, "retry-key")
	if err != nil || sent.Message.ID == "" {
		t.Fatalf("retry after updating the list: %q, %v", sent.Message.ID, err)
	}
}

func TestUnlistedRecipientsMatching(t *testing.T) {
	t.Parallel()
	box := model.Inbox{Address: "alerts@example.com", Aliases: []string{"ops@example.com"}, RecipientRestricted: true, AllowedRecipients: []string{"me@x.test", "*@*.corp.test"}}
	got := box.UnlistedRecipients([]string{"ALERTS@example.com", "ops@example.com", "me@x.test", "a@eu.corp.test"}, []string{"a@corp.test", "A@corp.test"}, []string{"Bob <bob@y.test>"})
	if len(got) != 2 || got[0] != "a@corp.test" || got[1] != "bob@y.test" {
		t.Fatalf("unlisted = %v", got)
	}
	// A comma list counts each address; an entry that is not an address at all
	// is unlisted rather than matched by its last "@".
	got = box.UnlistedRecipients([]string{"evil@bad.test, me@x.test", "junk, x@a.corp.test"})
	if len(got) != 2 || got[0] != "evil@bad.test" || got[1] != "junk, x@a.corp.test" {
		t.Fatalf("comma lists: unlisted = %v", got)
	}
	box.RecipientRestricted = false
	if got := box.UnlistedRecipients([]string{"bob@y.test"}); got != nil {
		t.Fatalf("unrestricted inbox reported %v", got)
	}
}
