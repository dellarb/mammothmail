package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/dellarb/mammothmail/internal/auth"
	"github.com/dellarb/mammothmail/internal/idgen"
	"github.com/dellarb/mammothmail/internal/model"
)

type SMTPClient struct {
	ID, InboxID, Name, Role string
}

func (s *Store) CreateSMTPClient(ctx context.Context, accountID, inboxID, name, role string) (SMTPClient, string, error) {
	c := SMTPClient{ID: idgen.New("smtp"), InboxID: inboxID, Name: strings.TrimSpace(name), Role: role}
	if c.Name == "" || (role != "owner" && role != "assistant") {
		return SMTPClient{}, "", errors.New("SMTP client requires a name and an Owner or Assistant role")
	}
	password, err := auth.RandomToken(32)
	if err != nil {
		return SMTPClient{}, "", err
	}
	res, err := s.write.ExecContext(ctx, `INSERT INTO smtp_clients(id,inbox_id,name,role,password_hash)
		SELECT ?,id,?,?,? FROM inboxes WHERE id=? AND account_id=?`, c.ID, c.Name, c.Role, auth.HashToken(password), inboxID, accountID)
	if err := requireSMTPClient(res, err); err != nil {
		return SMTPClient{}, "", err
	}
	return c, password, nil
}

func (s *Store) ListSMTPClients(ctx context.Context, accountID string) ([]SMTPClient, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT c.id,c.inbox_id,c.name,c.role FROM smtp_clients c
		JOIN inboxes i ON i.id=c.inbox_id WHERE i.account_id=? ORDER BY c.name,c.id`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var clients []SMTPClient
	for rows.Next() {
		var c SMTPClient
		if err := rows.Scan(&c.ID, &c.InboxID, &c.Name, &c.Role); err != nil {
			return nil, err
		}
		clients = append(clients, c)
	}
	return clients, rows.Err()
}

func (s *Store) UpdateSMTPClientRole(ctx context.Context, accountID, id, role string) error {
	if role != "owner" && role != "assistant" {
		return errors.New("SMTP client role must be Owner or Assistant")
	}
	res, err := s.write.ExecContext(ctx, `UPDATE smtp_clients SET role=? WHERE id=?
		AND inbox_id IN (SELECT id FROM inboxes WHERE account_id=?)`, role, id, accountID)
	return requireSMTPClient(res, err)
}

func (s *Store) RotateSMTPClient(ctx context.Context, accountID, id string) (string, error) {
	password, err := auth.RandomToken(32)
	if err != nil {
		return "", err
	}
	res, err := s.write.ExecContext(ctx, `UPDATE smtp_clients SET password_hash=? WHERE id=?
		AND inbox_id IN (SELECT id FROM inboxes WHERE account_id=?)`, auth.HashToken(password), id, accountID)
	if err := requireSMTPClient(res, err); err != nil {
		return "", err
	}
	return password, nil
}

func (s *Store) RevokeSMTPClient(ctx context.Context, accountID, id string) error {
	res, err := s.write.ExecContext(ctx, `DELETE FROM smtp_clients WHERE id=?
		AND inbox_id IN (SELECT id FROM inboxes WHERE account_id=?)`, id, accountID)
	return requireSMTPClient(res, err)
}

// SMTPClientPrincipal accepts the password hash so an authenticated SMTP
// session can recheck its credential without retaining the plaintext.
func (s *Store) SMTPClientPrincipal(ctx context.Context, username, passwordHash string) (model.Principal, string, error) {
	var p model.Principal
	var inboxID, role string
	err := s.read.QueryRowContext(ctx, `SELECT i.account_id,c.inbox_id,c.role FROM smtp_clients c
		JOIN inboxes i ON i.id=c.inbox_id WHERE c.id=? AND c.password_hash=?`, username, passwordHash).Scan(&p.AccountID, &inboxID, &role)
	if err == sql.ErrNoRows {
		err = ErrForbidden
	}
	if err != nil {
		return model.Principal{}, "", err
	}
	p.SMTPClientID = username
	p.MailboxRoles = map[string]string{inboxID: role}
	return p, inboxID, nil
}

func requireSMTPClient(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		return ErrNotFound
	}
	return err
}
