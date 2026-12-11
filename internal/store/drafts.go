package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/dellarb/mammothmail/internal/idgen"
	"github.com/dellarb/mammothmail/internal/limits"
	"github.com/dellarb/mammothmail/internal/mailparse"
	"github.com/dellarb/mammothmail/internal/model"
)

// draftFromName resolves the display name a draft stores for its chosen
// sender. A caller-supplied name (from_name) is honoured only when the inbox
// allows custom From names; otherwise the resolved alias/inbox name stands
// and the supplied value is ignored (never an error: ignoring matches the
// behaviour before custom names existed). When allowed, the supplied name
// is validated so a stored draft can never carry a header-breaking value
// into the approval fingerprint or the eventual send.
func draftFromName(ctx context.Context, q senderQueryer, accountID, inboxID, supplied, fallback string) (string, error) {
	if strings.TrimSpace(supplied) == "" {
		return fallback, nil
	}
	var allow int
	if err := q.QueryRowContext(ctx, `SELECT allow_custom_from_name FROM inboxes WHERE id=? AND account_id=?`, inboxID, accountID).Scan(&allow); err != nil {
		return "", err
	}
	if allow == 0 {
		return fallback, nil
	}
	name, err := NormalizeCustomFromName(supplied)
	if err != nil {
		return "", err
	}
	if name == "" {
		return fallback, nil
	}
	return name, nil
}

func (s *Store) CreateDraft(ctx context.Context, p model.Principal, d model.Draft) (model.Draft, error) {
	if !p.CanAssist(d.InboxID) {
		return model.Draft{}, ErrForbidden
	}
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return model.Draft{}, err
	}
	defer tx.Rollback()
	if err := adjustStorageTx(ctx, tx, p.AccountID, d.InboxID, draftBodyBytes(d)); err != nil {
		return model.Draft{}, err
	}
	from, _, err := resolveSendingTargetQuery(ctx, tx, p.AccountID, d.InboxID, p.APIKeyID, d.FromAddress)
	if err != nil {
		return model.Draft{}, err
	}
	fromName, err := draftFromName(ctx, tx, p.AccountID, d.InboxID, d.FromName, from.Name)
	if err != nil {
		return model.Draft{}, err
	}
	if d.ReplyTo, err = mailparse.CleanReplyTo(d.ReplyTo); err != nil {
		return model.Draft{}, err
	}
	// A draft that names no Reply-To takes the inbox default now, so the review
	// page, approval email and fingerprint show what will actually be sent and
	// a later change to the default never alters a draft already awaiting approval.
	if len(d.ReplyTo) == 0 {
		if d.ReplyTo, err = inboxDefaultReplyTo(ctx, tx, p.AccountID, d.InboxID); err != nil {
			return model.Draft{}, err
		}
	}
	id := idgen.New("drf")
	now := nowText()
	if _, err := tx.ExecContext(ctx, `INSERT INTO drafts(id,account_id,inbox_id,reply_to_message_id,from_address,from_name,to_json,cc_json,bcc_json,reply_to_json,subject,text_body,html_body,status,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, id, p.AccountID, d.InboxID, d.ReplyToMessageID, from.Address, fromName, jsonString(d.To), jsonString(d.CC), jsonString(d.BCC), jsonString(d.ReplyTo), d.Subject, d.Text, d.HTML, model.DraftStatusDraft, now, now); err != nil {
		return model.Draft{}, err
	}
	d.FromAddress = from.Address
	d.FromName = fromName
	if err := tx.Commit(); err != nil {
		return model.Draft{}, err
	}
	d.ID = id
	d.Status = model.DraftStatusDraft
	d.CreatedAt = parseTime(now)
	d.UpdatedAt = d.CreatedAt
	return d, nil
}
func scanDraft(row interface{ Scan(...any) error }) (model.Draft, error) {
	var d model.Draft
	var to, cc, bcc, replyTo, created, updated string
	err := row.Scan(&d.ID, &d.InboxID, &d.ReplyToMessageID, &d.FromAddress, &d.FromName, &to, &cc, &bcc, &replyTo, &d.Subject, &d.Text, &d.HTML, &d.Status, &created, &updated)
	if err != nil {
		return d, err
	}
	d.To = decodeStrings(to)
	d.CC = decodeStrings(cc)
	d.BCC = decodeStrings(bcc)
	if list := decodeStrings(replyTo); len(list) > 0 {
		d.ReplyTo = list
	}
	d.CreatedAt = parseTime(created)
	d.UpdatedAt = parseTime(updated)
	return d, nil
}
func (s *Store) GetDraft(ctx context.Context, p model.Principal, id string) (model.Draft, error) {
	d, err := scanDraft(s.read.QueryRowContext(ctx, `SELECT id,inbox_id,reply_to_message_id,from_address,from_name,to_json,cc_json,bcc_json,reply_to_json,subject,text_body,html_body,status,created_at,updated_at FROM drafts WHERE id=? AND account_id=?`, id, p.AccountID))
	if err == sql.ErrNoRows {
		return d, ErrNotFound
	}
	if err != nil {
		return d, err
	}
	if !p.CanAssist(d.InboxID) {
		return model.Draft{}, ErrForbidden
	}
	d.SendRequest, _ = s.latestSendRequestForDraft(ctx, p.AccountID, id)
	d.Handoff, _ = s.LatestAssistantHandlingForDraft(ctx, p.AccountID, id)
	d.Attachments, _ = s.ListDraftAttachmentsInternal(ctx, p.AccountID, id)
	return d, nil
}

// attachDraftAttachments populates Attachments on each draft. Callers must
// already have filtered the drafts by permission.
func (s *Store) attachDraftAttachments(ctx context.Context, accountID string, drafts []model.Draft) {
	for i := range drafts {
		atts, err := s.ListDraftAttachmentsInternal(ctx, accountID, drafts[i].ID)
		if err != nil {
			continue
		}
		drafts[i].Attachments = atts
	}
}

// GetDraftInternal loads a draft without a principal. It is used by the
// external email approval path, which has already proved the decision.
func (s *Store) GetDraftInternal(ctx context.Context, accountID, id string) (model.Draft, error) {
	d, err := scanDraft(s.read.QueryRowContext(ctx, `SELECT id,inbox_id,reply_to_message_id,from_address,from_name,to_json,cc_json,bcc_json,reply_to_json,subject,text_body,html_body,status,created_at,updated_at FROM drafts WHERE id=? AND account_id=?`, id, accountID))
	if err == sql.ErrNoRows {
		return d, ErrNotFound
	}
	return d, err
}
func (s *Store) ListDrafts(ctx context.Context, p model.Principal, inboxID string) ([]model.Draft, error) {
	return s.ListDraftsPaged(ctx, p, inboxID, "", 0)
}

// ListDraftsPaged lists drafts newest-first with an optional keyset cursor
// (before: a draft id) and limit, mirroring the message and search endpoints.
func (s *Store) ListDraftsPaged(ctx context.Context, p model.Principal, inboxID, before string, limit int) ([]model.Draft, error) {
	if inboxID != "" && !p.CanAssist(inboxID) {
		return nil, ErrForbidden
	}
	q := `SELECT id,inbox_id,reply_to_message_id,from_address,from_name,to_json,cc_json,bcc_json,reply_to_json,subject,text_body,html_body,status,created_at,updated_at FROM drafts WHERE account_id=?`
	args := []any{p.AccountID}
	if before != "" {
		var beforeUpdated string
		if err := s.read.QueryRowContext(ctx, `SELECT updated_at FROM drafts WHERE id=? AND account_id=?`, before, p.AccountID).Scan(&beforeUpdated); err == nil {
			q += ` AND (updated_at < ? OR (updated_at = ? AND id < ?))`
			args = append(args, beforeUpdated, beforeUpdated, before)
		}
	}
	if inboxID != "" {
		q += ` AND inbox_id=?`
		args = append(args, inboxID)
	} else if !p.Admin {
		ids := []string{}
		for id, role := range p.MailboxRoles {
			if role == "assistant" || role == "owner" {
				ids = append(ids, id)
			}
		}
		if len(ids) == 0 {
			return []model.Draft{}, nil
		}
		q += ` AND inbox_id IN (` + placeholders(len(ids)) + `)`
		for _, id := range ids {
			args = append(args, id)
		}
	}
	q += ` ORDER BY updated_at DESC, id DESC`
	if limit <= 0 {
		limit = limits.PageSizeDefault
	}
	if limit > limits.PageSizeMaxEvents {
		limit = limits.PageSizeMaxEvents
	}
	q += ` LIMIT ?`
	args = append(args, limit)
	rows, err := s.read.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.Draft{}
	for rows.Next() {
		d, err := scanDraft(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	s.attachLatestSendRequests(ctx, p.AccountID, out)
	s.attachDraftAttachments(ctx, p.AccountID, out)
	return out, nil
}

// AllDraftIDs returns the id of every draft in an inbox (or across all
// accessible inboxes when inboxID is empty), newest first and deliberately
// uncapped. It backs the drafts bulk action scoped to "all N": ListDraftsPaged
// clamps to a page size, so using it to enumerate a bulk delete would silently
// skip drafts beyond the cap. Callers enforce the write role themselves.
func (s *Store) AllDraftIDs(ctx context.Context, p model.Principal, inboxID string) ([]string, error) {
	if inboxID != "" && !p.CanAssist(inboxID) {
		return nil, ErrForbidden
	}
	q := `SELECT id FROM drafts WHERE account_id=?`
	args := []any{p.AccountID}
	if inboxID != "" {
		q += ` AND inbox_id=?`
		args = append(args, inboxID)
	} else if !p.Admin {
		ids := []string{}
		for id, role := range p.MailboxRoles {
			if role == "assistant" || role == "owner" {
				ids = append(ids, id)
			}
		}
		if len(ids) == 0 {
			return []string{}, nil
		}
		q += ` AND inbox_id IN (` + placeholders(len(ids)) + `)`
		for _, id := range ids {
			args = append(args, id)
		}
	}
	q += ` ORDER BY updated_at DESC, id DESC`
	rows, err := s.read.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// CountDrafts returns the number of drafts in an inbox (or across all
// accessible inboxes when inboxID is empty).
func (s *Store) CountDrafts(ctx context.Context, p model.Principal, inboxID string) (int, error) {
	if inboxID != "" && !p.CanAssist(inboxID) {
		return 0, ErrForbidden
	}
	q := `SELECT count(*) FROM drafts WHERE account_id=?`
	args := []any{p.AccountID}
	if inboxID != "" {
		q += ` AND inbox_id=?`
		args = append(args, inboxID)
	} else if !p.Admin {
		ids := []string{}
		for id, role := range p.MailboxRoles {
			if role == "assistant" || role == "owner" {
				ids = append(ids, id)
			}
		}
		if len(ids) == 0 {
			return 0, nil
		}
		q += ` AND inbox_id IN (` + placeholders(len(ids)) + `)`
		for _, id := range ids {
			args = append(args, id)
		}
	}
	var n int
	if err := s.read.QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

func (s *Store) UpdateDraft(ctx context.Context, p model.Principal, d model.Draft) (model.Draft, error) {
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return model.Draft{}, err
	}
	defer tx.Rollback()
	old, err := getDraftTx(ctx, tx, p.AccountID, d.ID)
	if err != nil {
		return model.Draft{}, err
	}
	if !p.CanAssist(old.InboxID) {
		return model.Draft{}, ErrForbidden
	}
	if d.InboxID == "" {
		d.InboxID = old.InboxID
	}
	if d.InboxID != old.InboxID && !p.CanAssist(d.InboxID) {
		return model.Draft{}, ErrForbidden
	}
	// A pending draft is frozen: the approval must apply to the exact version
	// reviewed, so the caller must cancel the send request before editing.
	// Editing a rejected draft is the documented way to revise and resubmit.
	if old.Status == model.DraftStatusPendingApproval {
		return model.Draft{}, ErrConflict
	}
	from, _, err := resolveSendingTargetQuery(ctx, tx, p.AccountID, d.InboxID, p.APIKeyID, d.FromAddress)
	if err != nil {
		return model.Draft{}, err
	}
	fromName, err := draftFromName(ctx, tx, p.AccountID, d.InboxID, d.FromName, from.Name)
	if err != nil {
		return model.Draft{}, err
	}
	if d.ReplyTo, err = mailparse.CleanReplyTo(d.ReplyTo); err != nil {
		return model.Draft{}, err
	}
	// A draft that names no Reply-To takes the inbox default now, so the review
	// page, approval email and fingerprint show what will actually be sent and
	// a later change to the default never alters a draft already awaiting approval.
	if len(d.ReplyTo) == 0 {
		if d.ReplyTo, err = inboxDefaultReplyTo(ctx, tx, p.AccountID, d.InboxID); err != nil {
			return model.Draft{}, err
		}
	}
	status := model.DraftStatusDraft
	// Attachments follow the draft when its inbox changes; the account total
	// changes only by the body edit.
	oldBytes := draftBodyBytes(old)
	newBytes := draftBodyBytes(d)
	if d.InboxID == old.InboxID {
		if err := adjustStorageTx(ctx, tx, p.AccountID, d.InboxID, newBytes-oldBytes); err != nil {
			return model.Draft{}, err
		}
	} else {
		_, attachmentBytes, err := draftAttachmentPathsTx(ctx, tx, d.ID)
		if err != nil {
			return model.Draft{}, err
		}
		if err := adjustStorageTx(ctx, tx, p.AccountID, old.InboxID, -oldBytes-attachmentBytes); err != nil {
			return model.Draft{}, err
		}
		if err := adjustStorageTx(ctx, tx, p.AccountID, d.InboxID, newBytes+attachmentBytes); err != nil {
			return model.Draft{}, err
		}
	}
	now := nowText()
	if _, err := tx.ExecContext(ctx, `UPDATE drafts SET inbox_id=?,reply_to_message_id=?,from_address=?,from_name=?,to_json=?,cc_json=?,bcc_json=?,reply_to_json=?,subject=?,text_body=?,html_body=?,status=?,updated_at=? WHERE id=? AND account_id=?`, d.InboxID, d.ReplyToMessageID, from.Address, fromName, jsonString(d.To), jsonString(d.CC), jsonString(d.BCC), jsonString(d.ReplyTo), d.Subject, d.Text, d.HTML, status, now, d.ID, p.AccountID); err != nil {
		return model.Draft{}, err
	}
	d.FromAddress = from.Address
	d.FromName = fromName
	if err := tx.Commit(); err != nil {
		return model.Draft{}, err
	}
	d.Status = status
	d.CreatedAt = old.CreatedAt
	d.UpdatedAt = parseTime(now)
	return d, nil
}

// DeleteDraftCascade removes a draft and its attachment rows and returns the
// attachment file paths so the caller can remove them from disk.
func (s *Store) DeleteDraftCascade(ctx context.Context, p model.Principal, id string) ([]string, error) {
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	d, err := getDraftTx(ctx, tx, p.AccountID, id)
	if err != nil {
		return nil, err
	}
	if !p.CanAssist(d.InboxID) {
		return nil, ErrForbidden
	}
	// Deleting a draft invalidates any outstanding send request; the request row
	// itself is retained as history.
	if _, err := tx.ExecContext(ctx, `UPDATE draft_send_requests SET status=?,updated_at=? WHERE draft_id=? AND account_id=? AND status=?`, model.SendRequestCancelled, nowText(), id, p.AccountID, model.SendRequestPending); err != nil {
		return nil, err
	}
	paths, attTotal, err := draftAttachmentPathsTx(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM drafts WHERE id=? AND account_id=?`, id, p.AccountID); err != nil {
		return nil, err
	}
	if err := adjustStorageTx(ctx, tx, p.AccountID, d.InboxID, -(draftBodyBytes(d) + attTotal)); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return paths, nil
}

// inboxDefaultReplyTo reads an inbox's default Reply-To list (never nil).
func inboxDefaultReplyTo(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, accountID, inboxID string) ([]string, error) {
	var raw string
	if err := q.QueryRowContext(ctx, `SELECT reply_to_json FROM inboxes WHERE id=? AND account_id=?`, inboxID, accountID).Scan(&raw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	list := decodeStrings(raw)
	if list == nil {
		list = []string{}
	}
	return list, nil
}
