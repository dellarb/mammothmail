package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/dellarb/mammothmail/internal/model"
	"github.com/dellarb/mammothmail/internal/store"
)

// outboundForFailure enqueues a normal outbound message From the inbox's own
// address, so a terminal failure has a well-defined sender.
func outboundForFailure(t *testing.T, s *store.Store, box model.Inbox) model.Message {
	t.Helper()
	rec := store.OutboundRecord{
		Inbox:        box,
		Provider:     "mx",
		RFCMessageID: "<fail@example.com>",
		From:         model.Address{Name: "Owner", Address: box.Address},
		To:           []string{"recipient@microsoft.test"},
		Subject:      "Quarterly numbers",
		Text:         "body",
		RawPath:      "messages/o.eml",
		SizeBytes:    100,
	}
	m, _, err := s.CommitOutbound(context.Background(), rec)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// TestTerminalFailureStaysInOutbox proves the core behaviour: a terminal
// outbound failure leaves the message queued in the outbox carrying the failed
// status, its error text and its attempt count, so the outbox renders it with an
// error marker. The message is not trashed, and no bounce is synthesised into
// the mailbox.
func TestTerminalFailureStaysInOutbox(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, u, _, b := testStore(t)
	box := b[0]
	m := outboundForFailure(t, s, box)
	p := model.Principal{AccountID: u.AccountID, Admin: true}

	// maxAttempts 1 makes the first failure terminal, exactly as a permanent MX
	// 5xx does on the send path.
	failed, _, err := s.MarkFailed(ctx, u.AccountID, m.ID, "Direct MX returned SMTP 550: recipient rejected", time.Time{}, 1, "mx", "")
	if err != nil {
		t.Fatal(err)
	}
	if failed.Status != "failed" {
		t.Fatalf("status = %q, want failed", failed.Status)
	}
	if failed.LastError != "Direct MX returned SMTP 550: recipient rejected" {
		t.Fatalf("last_error = %q, want the terminal diagnostic", failed.LastError)
	}
	if failed.Attempts != 1 {
		t.Fatalf("attempts = %d, want 1", failed.Attempts)
	}
	if failed.DeletedAt != nil {
		t.Fatalf("failed message is trashed: deleted_at = %v", failed.DeletedAt)
	}

	// The original is still in the outbox queue, where it can be retried.
	out, err := s.ListOutbox(ctx, p, box.ID, 50)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, o := range out {
		if o.ID == m.ID {
			found = true
			if o.Status != "failed" {
				t.Fatalf("outbox status = %q, want failed", o.Status)
			}
			if o.LastError == "" {
				t.Fatal("outbox row carries no error text for the failure marker")
			}
		}
	}
	if !found {
		t.Fatalf("failed message missing from outbox; got %d rows", len(out))
	}

	// No delivery-failure notice was synthesised into the mailbox.
	msgs, err := s.ListMessages(ctx, p, store.MessageFilter{InboxID: box.ID, Direction: "inbound"})
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 0 {
		t.Fatalf("terminal failure wrote %d inbound messages, want 0", len(msgs))
	}
}

// TestRetryableFailureStaysQueued proves a retryable failure is unaffected: the
// message returns to pending with a next attempt, still in the outbox.
func TestRetryableFailureStaysQueued(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, u, _, b := testStore(t)
	box := b[0]
	m := outboundForFailure(t, s, box)

	// Attempt 1 of 6 -> rescheduled, not terminal.
	failed, events, err := s.MarkFailed(ctx, u.AccountID, m.ID, "temporary MX failure", time.Now().UTC().Add(time.Minute), 6, "mx", "")
	if err != nil {
		t.Fatal(err)
	}
	if failed.Status != "pending" {
		t.Fatalf("status = %q, want pending", failed.Status)
	}
	out, err := s.ListOutbox(ctx, model.Principal{AccountID: u.AccountID, Admin: true}, box.ID, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 || out[0].ID != m.ID {
		t.Fatalf("outbox = %+v, want the single pending message", out)
	}
	if len(events) != 0 {
		t.Fatalf("retryable failure emitted %d events, want 0", len(events))
	}
}

// TestFailedMessageIsRetryable proves a terminally failed message still leaves
// the outbox through the retry path, rather than being reachable only via Trash.
func TestFailedMessageIsRetryable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, u, _, b := testStore(t)
	box := b[0]
	m := outboundForFailure(t, s, box)
	p := model.Principal{AccountID: u.AccountID, Admin: true}

	if _, _, err := s.MarkFailed(ctx, u.AccountID, m.ID, "550 rejected", time.Time{}, 1, "mx", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.RequeueFailed(ctx, p, m.ID); err != nil {
		t.Fatalf("requeue: %v", err)
	}
	requeued, err := s.GetMessage(ctx, p, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if requeued.Status != "pending" {
		t.Fatalf("status after requeue = %q, want pending", requeued.Status)
	}
	if requeued.LastError != "" {
		t.Fatalf("last_error after requeue = %q, want cleared", requeued.LastError)
	}
}
