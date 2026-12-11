// Package smtpsubmission adapts authenticated SMTP to application sends and drafts.
package smtpsubmission

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/mail"
	"os"
	"strings"
	"time"

	"github.com/dellarb/mammothmail/internal/app"
	"github.com/dellarb/mammothmail/internal/auth"
	"github.com/dellarb/mammothmail/internal/mailparse"
	"github.com/dellarb/mammothmail/internal/store"
	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"
)

// New builds the submission server. A nil tlsConfig runs plaintext-only.
// Plaintext password auth is accepted only from private source addresses (or
// SMTPPlaintextCIDRs) and never when SMTPSubmissionRequireTLS is set.
func New(ctx context.Context, svc *app.Service, tlsConfig *tls.Config) *smtp.Server {
	transfers := make(chan struct{}, 2)
	srv := smtp.NewServer(smtp.BackendFunc(func(c *smtp.Conn) (smtp.Session, error) {
		return &session{ctx: ctx, svc: svc, conn: c, transfers: transfers}, nil
	}))
	srv.Domain = svc.Config.SMTPSubmissionHost
	srv.TLSConfig = tlsConfig
	srv.AllowInsecureAuth = !svc.Config.SMTPSubmissionRequireTLS // session.Auth enforces the peer policy
	srv.ReadTimeout = time.Minute
	srv.WriteTimeout = 30 * time.Second
	srv.MaxMessageBytes = svc.Config.MaxMessageBytes
	srv.MaxRecipients = 100
	return srv
}

type session struct {
	ctx                    context.Context
	svc                    *app.Service
	conn                   *smtp.Conn
	transfers              chan struct{}
	username, passwordHash string
	from                   string
	recipients             []string
}

func (s *session) AuthMechanisms() []string { return []string{sasl.Plain, sasl.Login} }

func (s *session) Auth(mechanism string) (sasl.Server, error) {
	if err := s.transportAllowed(); err != nil {
		return nil, err
	}
	switch mechanism {
	case sasl.Plain:
		return sasl.NewPlainServer(func(identity, username, password string) error {
			if identity != "" && identity != username {
				return smtp.ErrAuthFailed
			}
			return s.authenticate(username, password)
		}), nil
	case sasl.Login:
		return &login{authenticate: s.authenticate}, nil
	default:
		return nil, smtp.ErrAuthUnknownMechanism
	}
}

// transportAllowed reports whether credentials may be sent on this connection.
func (s *session) transportAllowed() error {
	if _, ok := s.conn.TLSConnectionState(); ok {
		return nil
	}
	if !s.svc.Config.SMTPSubmissionRequireTLS && plaintextPeer(s.conn.Conn().RemoteAddr(), s.svc.Config.SMTPPlaintextCIDRs) {
		return nil
	}
	return status(538, smtp.EnhancedCode{5, 7, 11}, "STARTTLS required")
}

func plaintextPeer(addr net.Addr, cidrs []*net.IPNet) bool {
	tcp, ok := addr.(*net.TCPAddr)
	if !ok {
		return false
	}
	ip := tcp.IP
	if ip.IsLoopback() || ip.IsPrivate() {
		return true
	}
	for _, n := range cidrs {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

func (s *session) authenticate(username, password string) error {
	ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
	defer cancel()
	hash := auth.HashToken(password)
	if _, _, err := s.svc.Store.SMTPClientPrincipal(ctx, username, hash); err != nil {
		return authError(err)
	}
	s.username, s.passwordHash = username, hash
	return nil
}

func (s *session) Mail(from string, _ *smtp.MailOptions) error {
	s.Reset()
	if s.username == "" {
		if err := s.transportAllowed(); err != nil {
			return status(530, smtp.EnhancedCode{5, 7, 0}, "STARTTLS required")
		}
		return status(530, smtp.EnhancedCode{5, 7, 0}, "Authentication required")
	}
	addr, err := address(from)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
	defer cancel()
	p, inboxID, err := s.svc.Store.SMTPClientPrincipal(ctx, s.username, s.passwordHash)
	if err != nil {
		return authError(err)
	}
	if _, _, err := s.svc.Store.ResolveSendingTarget(ctx, p.AccountID, inboxID, "", addr); err != nil {
		return submissionError(err)
	}
	s.from = addr
	return nil
}

func (s *session) Rcpt(to string, _ *smtp.RcptOptions) error {
	addr, err := address(to)
	if err == nil {
		s.recipients = append(s.recipients, addr)
	}
	return err
}

func (s *session) Data(r io.Reader) error {
	select {
	case s.transfers <- struct{}{}:
		defer func() { <-s.transfers }()
	default:
		return status(452, smtp.EnhancedCode{4, 3, 2}, "Submission is busy, try again later")
	}

	staged, err := os.CreateTemp("", "mammothmail-submission-*")
	if err != nil {
		return submissionError(err)
	}
	defer os.Remove(staged.Name())
	defer staged.Close()
	if _, err := io.Copy(staged, r); err != nil {
		if errors.Is(err, smtp.ErrDataTooLarge) {
			return smtp.ErrDataTooLarge
		}
		return submissionError(err)
	}
	if _, err := staged.Seek(0, io.SeekStart); err != nil {
		return submissionError(err)
	}
	msg, err := mailparse.ParseSubmission(staged)
	if err != nil {
		return status(554, smtp.EnhancedCode{5, 6, 0}, "Malformed or unsupported message content")
	}
	if msg.From.Address != s.from {
		return status(553, smtp.EnhancedCode{5, 7, 1}, "From must match MAIL FROM")
	}
	ctx, cancel := context.WithTimeout(s.ctx, 30*time.Second)
	defer cancel()
	p, inboxID, err := s.svc.Store.SMTPClientPrincipal(ctx, s.username, s.passwordHash)
	if err != nil {
		return authError(err)
	}
	to, cc, bcc := recipients(s.recipients, msg.To, msg.CC)
	// FromName carries the submitted header's display name through; the send
	// and draft gates honour it only when the inbox allows custom From
	// names, and SubmitSMTP validates it in that case.
	in := app.SendInput{InboxID: inboxID, FromAddress: s.from, FromName: msg.From.Name, To: to, CC: cc, BCC: bcc,
		ReplyTo: msg.ReplyTo, Subject: msg.Subject, Text: msg.Text, HTML: msg.HTML}
	for _, att := range msg.Attachments {
		in.Attachments = append(in.Attachments, app.SendAttachment{Filename: att.Filename, ContentType: att.ContentType, Content: att.Content})
	}
	return submissionError(s.svc.SubmitSMTP(ctx, p, in))
}

func (s *session) Reset() {
	s.from = ""
	s.recipients = nil
}

func (s *session) Logout() error { return nil }

type login struct {
	authenticate func(username, password string) error
	username     string
	requested    bool
}

func (a *login) Next(response []byte) ([]byte, bool, error) {
	if a.requested {
		err := a.authenticate(a.username, string(response))
		return nil, err == nil, err
	}
	if response == nil {
		return []byte("Username:"), false, nil
	}
	a.username, a.requested = string(response), true
	return []byte("Password:"), false, nil
}

func address(raw string) (string, error) {
	a, err := mail.ParseAddress(raw)
	if err != nil || a.Address != raw || !strings.Contains(raw, "@") || mailparse.HasControlChars(raw) {
		return "", status(553, smtp.EnhancedCode{5, 1, 3}, "Invalid envelope address")
	}
	return strings.ToLower(a.Address), nil
}

// Visible recipients must also be in the envelope. Unlisted envelope
// recipients are Bcc, even when the sender omitted the Bcc header.
func recipients(envelope, headerTo, headerCC []string) (to, cc, bcc []string) {
	remaining := make(map[string]bool, len(envelope))
	for _, address := range envelope {
		remaining[address] = true
	}
	for _, group := range []struct {
		addresses []string
		out       *[]string
	}{{headerTo, &to}, {headerCC, &cc}, {envelope, &bcc}} {
		for _, address := range group.addresses {
			if remaining[address] {
				*group.out = append(*group.out, address)
				delete(remaining, address)
			}
		}
	}
	return
}

func status(code int, enhanced smtp.EnhancedCode, message string) error {
	return &smtp.SMTPError{Code: code, EnhancedCode: enhanced, Message: message}
}

func authError(err error) error {
	if errors.Is(err, store.ErrForbidden) {
		return smtp.ErrAuthFailed
	}
	return status(454, smtp.EnhancedCode{4, 7, 0}, "Authentication temporarily unavailable")
}

func submissionError(err error) error {
	var policy *app.RecipientsNotAllowedError
	switch {
	case err == nil:
		return nil
	case errors.Is(err, app.ErrSMTPUnsupported):
		return status(554, smtp.EnhancedCode{5, 6, 0}, err.Error())
	case errors.Is(err, store.ErrForbidden), errors.As(err, &policy):
		return status(550, smtp.EnhancedCode{5, 7, 1}, "Sender or recipient is not authorized")
	case errors.Is(err, store.ErrNoProvider):
		return status(451, smtp.EnhancedCode{4, 3, 0}, "No outbound provider configured")
	case errors.Is(err, app.ErrOutboundMessageTooLarge):
		return smtp.ErrDataTooLarge
	case errors.Is(err, store.ErrQuota):
		return status(452, smtp.EnhancedCode{4, 2, 2}, "Mailbox storage quota exceeded")
	default:
		return status(451, smtp.EnhancedCode{4, 3, 0}, "Submission temporarily unavailable")
	}
}
