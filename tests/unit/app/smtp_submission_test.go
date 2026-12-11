package app_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dellarb/mammothmail/internal/app"
	"github.com/dellarb/mammothmail/internal/auth"
	"github.com/dellarb/mammothmail/internal/model"
	"github.com/dellarb/mammothmail/internal/smtpsubmission"
	"github.com/dellarb/mammothmail/internal/store"
	_ "github.com/dellarb/mammothmail/internal/transport/smtp"
	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"
)

func TestSMTPSubmission(t *testing.T) {
	t.Parallel()
	svc, user, domain, box := testService(t)
	ctx := context.Background()
	owner, ownerPassword, err := svc.Store.CreateSMTPClient(ctx, user.AccountID, box.ID, "Alerts", "owner")
	if err != nil {
		t.Fatal(err)
	}
	assistant, assistantPassword, err := svc.Store.CreateSMTPClient(ctx, user.AccountID, box.ID, "Reporter", "assistant")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Store.APIKeyPrincipal(ctx, ownerPassword); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("SMTP password reached API authentication: %v", err)
	}
	if _, err := svc.Store.RotateSMTPClient(ctx, "other-account", owner.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("cross-account credential rotation returned %v", err)
	}

	// Reuse net/http's loopback test certificate without a certificate fixture.
	certFixture := httptest.NewTLSServer(nil)
	certificate := certFixture.TLS.Certificates[0]
	roots := x509.NewCertPool()
	roots.AddCert(certFixture.Certificate())
	certFixture.Close()

	svc.Config.SMTPSubmissionHost = "example.com"
	svc.Config.SMTPSubmissionRequireTLS = true
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := smtpsubmission.New(ctx, svc, &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12})
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	t.Cleanup(func() {
		_ = server.Close()
		if err := <-done; err != nil {
			t.Errorf("SMTP server stopped: %v", err)
		}
	})
	dial := func() net.Conn {
		t.Helper()
		conn, err := net.DialTimeout("tcp", listener.Addr().String(), 3*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if err := conn.SetDeadline(time.Now().Add(15 * time.Second)); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	}
	plain := smtp.NewClient(dial())
	if ok, _ := plain.Extension("AUTH"); ok {
		t.Fatal("AUTH advertised before TLS")
	}
	requireSMTPCode(t, plain.Mail(box.Address, nil), 530)

	startTLS := func() *smtp.Client {
		t.Helper()
		client, err := smtp.NewClientStartTLS(dial(), &tls.Config{ServerName: "example.com", RootCAs: roots, MinVersion: tls.VersionTLS12})
		if err != nil {
			t.Fatal(err)
		}
		return client
	}
	open := func(auth sasl.Client) *smtp.Client {
		t.Helper()
		client := startTLS()
		if err := client.Auth(auth); err != nil {
			t.Fatal(err)
		}
		return client
	}
	c := open(sasl.NewPlainClient("", owner.ID, ownerPassword))
	requireSMTPCode(t, c.Mail("another@example.com", nil), 550)

	raw := func(from string) string {
		return "From: " + from + "\r\nTo: to@outside.test, extra@outside.test\r\nSubject: Alert\r\n\r\nDisk full\r\n"
	}
	submit := func(c *smtp.Client, from, raw string, recipients ...string) error {
		t.Helper()
		if err := c.Mail(from, nil); err != nil {
			return err
		}
		for _, address := range recipients {
			if err := c.Rcpt(address, nil); err != nil {
				return err
			}
		}
		data, err := c.Data()
		if err != nil {
			return err
		}
		if _, err := io.WriteString(data, raw); err != nil {
			return err
		}
		return data.Close()
	}

	requireSMTPCode(t, submit(c, box.Address, raw(box.Address), "to@outside.test"), 451)
	seedSending(t, svc, user.AccountID, domain.ID, "smtp", map[string]any{"host": "smtp.example.test"})
	requireSMTPCode(t, submit(c, box.Address, raw("another@example.com"), "to@outside.test"), 553)
	inline := strings.Replace(raw(box.Address), "\r\n\r\n", "\r\nContent-Id: <inline>\r\n\r\n", 1)
	requireSMTPCode(t, submit(c, box.Address, inline, "to@outside.test"), 554)
	setRecipientPolicy(t, svc, user.AccountID, box.ID, []string{"to@outside.test", "blind@outside.test"}, model.RecipientViolationBlock)
	requireSMTPCode(t, submit(c, box.Address, raw(box.Address), "to@outside.test", "denied@outside.test"), 550)
	admin := model.Principal{AccountID: user.AccountID, Admin: true}
	alias := "alerts@example.com"
	if err := svc.Store.SetInboxAliases(ctx, admin, box.ID, []store.AliasInput{{DomainID: domain.ID, LocalPart: "alerts"}}); err != nil {
		t.Fatal(err)
	}
	if err := submit(c, alias, raw(alias), "to@outside.test", "blind@outside.test"); err != nil {
		t.Fatal(err)
	}
	rows, err := svc.Store.ListOutbox(ctx, admin, box.ID, 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("outbox length = %d, err = %v", len(rows), err)
	}
	if m := rows[0]; !slices.Equal(m.To, []string{"to@outside.test"}) || !slices.Equal(m.BCC, []string{"blind@outside.test"}) || m.Source != "Alerts" || m.From.Address != alias {
		t.Fatalf("unexpected queued message: To=%v Bcc=%v client=%q", m.To, m.BCC, m.Source)
	}

	a := open(sasl.NewLoginClient(assistant.ID, assistantPassword))
	if err := svc.Store.SetInboxAllowCustomFromName(ctx, user.AccountID, box.ID, true); err != nil {
		t.Fatal(err)
	}
	multipart := strings.Replace(raw("Reporter Bot <"+box.Address+">"), "\r\n\r\nDisk full\r\n",
		"\r\nContent-Type: multipart/mixed; boundary=m\r\n\r\n--m\r\nContent-Type: text/plain\r\n\r\nDisk full\r\n--m\r\nContent-Type: text/plain\r\nContent-Disposition: attachment; filename=log.txt\r\n\r\nlog contents\r\n--m--\r\n", 1)
	if err := submit(a, box.Address, multipart, "to@outside.test"); err != nil {
		t.Fatal(err)
	}
	drafts, err := svc.Store.ListDrafts(ctx, admin, box.ID)
	if err != nil || len(drafts) != 1 || drafts[0].Status != model.DraftStatusPendingApproval {
		t.Fatalf("assistant did not request approval: %+v, %v", drafts, err)
	}
	if got := drafts[0].FromName; got != "Reporter Bot" {
		t.Fatalf("assistant draft From name = %q, want Reporter Bot", got)
	}
	atts, err := svc.Store.ListDraftAttachments(ctx, admin, drafts[0].ID)
	if err != nil || len(atts) != 1 || atts[0].Filename != "log.txt" {
		t.Fatalf("draft attachments = %+v, %v", atts, err)
	}
	rows, err = svc.Store.ListOutbox(ctx, admin, box.ID, 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("assistant queued a direct send: %d, %v", len(rows), err)
	}

	connected := standaloneInbox(t, svc, user.AccountID, "connected@remote.test")
	connectedLogin, password, err := svc.Store.CreateSMTPClient(ctx, user.AccountID, connected.ID, "Connected", "assistant")
	if err != nil {
		t.Fatal(err)
	}
	remote := open(sasl.NewPlainClient("", connectedLogin.ID, password))
	requireSMTPCode(t, remote.Mail(alias, nil), 550)
	if err := submit(remote, connected.Address, raw(connected.Address), "to@outside.test"); err != nil {
		t.Fatal(err)
	}
	drafts, err = svc.Store.ListDrafts(ctx, admin, connected.ID)
	if err != nil || len(drafts) != 1 {
		t.Fatalf("connected draft count = %d, err = %v", len(drafts), err)
	}
	handoff, err := svc.Store.LatestAssistantHandlingForDraft(ctx, user.AccountID, drafts[0].ID)
	if err != nil || handoff == nil || handoff.Mode != model.AuthoringRemoteDraft || handoff.Publication != model.HandoffPending {
		t.Fatalf("connected Assistant submission did not queue a remote draft: %+v, %v", handoff, err)
	}

	// The From header's display name passes through only when the inbox
	// allows custom From names: silently replaced by the inbox name while
	// off, kept once on.
	if err := svc.Store.SetInboxAllowCustomFromName(ctx, user.AccountID, box.ID, false); err != nil {
		t.Fatal(err)
	}
	named := raw("Alerts Bot <" + box.Address + ">")
	if err := submit(c, box.Address, named, "to@outside.test"); err != nil {
		t.Fatal(err)
	}
	rows, err = svc.Store.ListOutbox(ctx, admin, box.ID, 10)
	if err != nil || len(rows) != 2 || rows[0].From.Name != "Hermes" {
		t.Fatalf("display name honoured while flag off: %+v, %v", rows, err)
	}
	if err := svc.Store.SetInboxAllowCustomFromName(ctx, user.AccountID, box.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := submit(c, box.Address, named, "to@outside.test"); err != nil {
		t.Fatal(err)
	}
	rows, err = svc.Store.ListOutbox(ctx, admin, box.ID, 10)
	if err != nil || len(rows) != 3 || rows[0].From.Name != "Alerts Bot" {
		t.Fatalf("display name not passed through while flag on: %+v, %v", rows, err)
	}

	nextPassword, err := svc.Store.RotateSMTPClient(ctx, user.AccountID, owner.ID)
	if err != nil {
		t.Fatal(err)
	}
	requireSMTPCode(t, c.Mail(box.Address, nil), 535)
	requireSMTPCode(t, startTLS().Auth(sasl.NewPlainClient("", owner.ID, ownerPassword)), 535)
	c = open(sasl.NewPlainClient("", owner.ID, nextPassword))
	if err := svc.Store.RevokeSMTPClient(ctx, user.AccountID, owner.ID); err != nil {
		t.Fatal(err)
	}
	requireSMTPCode(t, c.Mail(box.Address, nil), 535)
}

func requireSMTPCode(t *testing.T, err error, code int) {
	t.Helper()
	var smtpErr *smtp.SMTPError
	if !errors.As(err, &smtpErr) || smtpErr.Code != code {
		t.Fatalf("want SMTP %d, got %v", code, err)
	}
}

type smtpTestWake func()

func (w smtpTestWake) Wake() { w() }

func TestSMTPAssistantAcknowledgesAlreadyPublishedDraft(t *testing.T) {
	t.Parallel()
	svc, user, _, _ := testService(t)
	ctx := context.Background()
	box := standaloneInbox(t, svc, user.AccountID, "fast@remote.test")
	client, password, err := svc.Store.CreateSMTPClient(ctx, user.AccountID, box.ID, "Publisher", "assistant")
	if err != nil {
		t.Fatal(err)
	}
	p, _, err := svc.Store.SMTPClientPrincipal(ctx, client.ID, auth.HashToken(password))
	if err != nil {
		t.Fatal(err)
	}
	publisher := &fakeHandoff{confirmed: true, remoteUID: 42}
	svc.SetHandoffPublisher(publisher)
	svc.OutboxWaker = smtpTestWake(func() { svc.PublishHandoffs(ctx) })
	if err := svc.SubmitSMTP(ctx, p, app.SendInput{
		InboxID: box.ID, FromAddress: box.Address, To: []string{"to@outside.test"}, Subject: "Fast", Text: "Hello",
	}); err != nil {
		t.Fatalf("unexpected retry after durable draft handoff: %v", err)
	}
	if len(publisher.appends) != 1 {
		t.Fatalf("expected one remote append, got %d", len(publisher.appends))
	}
	drafts, err := svc.Store.ListDrafts(ctx, p, box.ID)
	if err != nil || len(drafts) != 0 {
		t.Fatalf("fixture did not consume the published draft: %d drafts, %v", len(drafts), err)
	}
}

func TestSMTPSubmissionPlaintext(t *testing.T) {
	t.Parallel()
	svc, user, _, box := testService(t)
	ctx := context.Background()
	client, password, err := svc.Store.CreateSMTPClient(ctx, user.AccountID, box.ID, "Printer", "owner")
	if err != nil {
		t.Fatal(err)
	}
	serve := func(svc *app.Service) string {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		server := smtpsubmission.New(ctx, svc, nil)
		go func() { _ = server.Serve(listener) }()
		t.Cleanup(func() { _ = server.Close() })
		return listener.Addr().String()
	}
	login := func(addr string) error {
		conn, err := net.DialTimeout("tcp", addr, 3*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
		c := smtp.NewClient(conn)
		defer c.Close()
		return c.Auth(sasl.NewPlainClient("", client.ID, password))
	}

	// Loopback is a private peer: plaintext auth works without any TLS config.
	if err := login(serve(svc)); err != nil {
		t.Fatalf("plaintext auth from loopback: %v", err)
	}
	// RequireTLS refuses plaintext credentials everywhere.
	svc.Config.SMTPSubmissionRequireTLS = true
	requireSMTPCode(t, login(serve(svc)), 523) // go-smtp refuses plaintext AUTH when TLS is required
}
