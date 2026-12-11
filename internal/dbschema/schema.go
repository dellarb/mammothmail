// Package dbschema owns the public database lineage and its versioned schema.
package dbschema

import (
	"context"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"fmt"
	"io"
	"strings"
	"time"
)

// Baseline creates the complete public schema, without historical migrations.
//
//go:embed baseline.sql
var Baseline string

// Format identifies the supported public database lineage.
const Format = 1

// BaselineHash pins all application DDL, including FTS5 shadow structures.
const BaselineHash = "9873715c69e1355ddc1c005075051e23db30be7feaae5522fd21538dd157ab37"

// FolderLabelMapping is the public migration that records which additive label
// a converted custom folder became. A domain mailbox organises mail with
// labels, but the folder record and the filed mail's folder membership are
// preserved: the mapping keeps the conversion reversible and idempotent, so a
// rerun reuses the same label instead of deriving a new one.
const FolderLabelMapping = `CREATE TABLE inbox_folder_labels (
  inbox_id TEXT NOT NULL REFERENCES inboxes(id) ON DELETE CASCADE,
  folder_id TEXT NOT NULL REFERENCES inbox_folders(id) ON DELETE CASCADE,
  label TEXT NOT NULL COLLATE NOCASE,
  created_at TEXT NOT NULL,
  PRIMARY KEY(folder_id)
);`

// FolderLabelMappingHash pins the schema after the folder-label mapping.
const FolderLabelMappingHash = "b78427c46676da829537b76c9a54845b2deaf8882b822603a98535728c4dfbc5"

// SentPlacementBackfill files completed outbound mail that predates explicit
// Sent filing in its inbox's Sent folder, the placement every new send records
// (see MarkSent's filing clause, which picks the same folder of either inbox
// kind). Only mail in an inbox that already holds a Sent folder is touched; an
// inbox whose folder tree was never listed keeps its NULL placements, which the
// Sent-folder reads still widen to the role. Re-applying it is safe: it changes
// data only, so the pinned schema hash never moves.
const SentPlacementBackfill = `UPDATE messages
SET mailbox_id = (SELECT f.id FROM inbox_folders f
                  WHERE f.inbox_id = messages.inbox_id
                    AND f.role = 'sent'
                  ORDER BY f.path LIMIT 1)
WHERE direction = 'outbound'
  AND status = 'sent'
  AND mailbox_id IS NULL
  AND EXISTS (SELECT 1 FROM inbox_folders f
              WHERE f.inbox_id = messages.inbox_id
                AND f.role = 'sent');`

// SentPlacementBackfillHash pins the schema after the Sent placement backfill.
// The backfill is data-only, so the pinned schema stays the previous lineage's.
const SentPlacementBackfillHash = FolderLabelMappingHash

// AuthoringLocalApprovalRename rewrites the stored approval mode to its renamed
// value (formerly mailmoose_approval). Data-only, so the pinned schema hash
// does not move.
const AuthoringLocalApprovalRename = `UPDATE inboxes SET authoring_mode='local_approval'
WHERE authoring_mode='mailmoose_approval';
UPDATE assistant_handling_requests SET mode='local_approval'
WHERE mode='mailmoose_approval';`

// AuthoringLocalApprovalRenameHash pins the schema after the approval-mode rename.
const AuthoringLocalApprovalRenameHash = SentPlacementBackfillHash

// UnreadCountIndexes covers the two unread-badge counts a render runs: the
// local messages count and the per-standalone-inbox remote count. Neither
// index existed before, so each count walked every row of its table and, since
// no index carried is_read, read the table page of every candidate row to test
// it. That is invisible once the pages are warm but costs seconds on the first
// render after a restart, when the whole index range is cold — the reason the
// first dashboard load after a boot was slow and every later one fast.
//
// Both indexes are partial on is_read=0, and the count queries spell that
// predicate literally, which is what lets SQLite use them: a partial index is
// only considered when the query's WHERE implies the index's WHERE verbatim.
// Adding them changes no data and no API. A replay that re-applies this
// migration must drop both indexes first (CREATE INDEX has no IF NOT EXISTS
// form on this lineage), which is what the lineage-replay tests do alongside
// deleting the marker.
const UnreadCountIndexes = `CREATE INDEX idx_inbox_remote_messages_unread ON inbox_remote_messages(account_id,inbox_id,folder_path) WHERE is_read=0;
CREATE INDEX idx_messages_unread ON messages(account_id,inbox_id) WHERE is_read=0;`

// UnreadCountIndexesHash pins the schema after the unread-count indexes.
const UnreadCountIndexesHash = "29f98d9978af5a65a8cbdf46d1195d77d198124c09bb07202e621cfd9f5dbefc"

// DraftReplyTo stores a draft's optional Reply-To list, so it survives saving,
// is frozen into the approval fingerprint and is written on the approved send.
// Queued messages need no column: their Reply-To travels in the stored raw
// MIME, the artifact every delivery attempt replays. The column is additive and
// defaults to an empty list, so existing drafts are unchanged. A replay that
// re-applies this migration must drop the column first (ADD COLUMN has no IF NOT
// EXISTS form), which the lineage-replay tests do alongside deleting the marker.
const DraftReplyTo = `ALTER TABLE drafts ADD COLUMN reply_to_json TEXT NOT NULL DEFAULT '[]';`

// DraftReplyToHash pins the schema after the draft Reply-To column.
const DraftReplyToHash = "ee475219f9b337345b122ae2a9cacdefb0a296bd35a35995713357627af34df0"

// InboxReplyTo stores an inbox's default Reply-To list (JSON array). It is
// applied to a send, reply, forward or new draft that names no Reply-To of its
// own, and is frozen into the message at that point, so changing it later never
// alters mail already queued or drafted. The column is additive and defaults to
// an empty list. A replay must drop the column first (ADD COLUMN has no IF NOT
// EXISTS form), as the lineage-replay tests do alongside deleting the marker.
const InboxReplyTo = `ALTER TABLE inboxes ADD COLUMN reply_to_json TEXT NOT NULL DEFAULT '[]';`

// InboxReplyToHash pins the schema after the inbox Reply-To column.
const InboxReplyToHash = "8b2b217c34d7520e05744a3d830563c17043d29340f72448f6a1c5ead71e7917"

// InboxRecipientPolicy adds an inbox's outbound recipient allow list: the list
// itself (JSON array of the same patterns allowed senders use), whether it is
// enforced, and what a send to an unlisted address does ("block" or "approve").
// The columns are additive with permissive defaults, so existing inboxes keep
// sending to anyone. A replay must drop the columns first (ADD COLUMN has no IF
// NOT EXISTS form), as the lineage-replay tests do alongside deleting the marker.
const InboxRecipientPolicy = `ALTER TABLE inboxes ADD COLUMN allowed_recipients_json TEXT NOT NULL DEFAULT '[]';
ALTER TABLE inboxes ADD COLUMN recipient_restricted INTEGER NOT NULL DEFAULT 0;
ALTER TABLE inboxes ADD COLUMN recipient_violation TEXT NOT NULL DEFAULT 'block';`

// InboxRecipientPolicyHash pins the schema after the recipient policy columns.
const InboxRecipientPolicyHash = "ac4bca2f86bea6e26700014b9886fe6d972b1e8e48489b66987c68ce063b2aaf"

// Queryer is the read surface shared by a pinned connection and a transaction.
type Queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// SMTPClients stores a dedicated, mailbox-scoped submission login.
const SMTPClients = `CREATE TABLE smtp_clients (
  id TEXT PRIMARY KEY,
  inbox_id TEXT NOT NULL REFERENCES inboxes(id) ON DELETE CASCADE,
  name TEXT NOT NULL,
  role TEXT NOT NULL CHECK(role IN ('assistant','owner')),
  password_hash TEXT NOT NULL
);`

const SMTPClientsHash = "d70d4419306b0e08b41beb624974b1b0ff8f1853e81268474587d658e5377abf"

// AllowCustomFromName lets an inbox opt in to per-message From display names:
// a send, draft or SMTP submission may supply from_name, which then replaces
// the alias/inbox display name for that message only. It defaults to 0 (off),
// so existing inboxes keep the resolved-name-only behaviour and a supplied
// name is ignored. The column is additive; a replay must drop it first (ADD
// COLUMN has no IF NOT EXISTS form), as the lineage-replay tests do alongside
// deleting the marker.
const AllowCustomFromName = `ALTER TABLE inboxes ADD COLUMN allow_custom_from_name INTEGER NOT NULL DEFAULT 0;`

// AllowCustomFromNameHash pins the schema after the custom-from-name column.
const AllowCustomFromNameHash = "f0b8024af7ae0eace74ec1189f65e1c19e26daeb8d9e4e4e82edcd7e11cb6863"

type migration struct {
	version string
	sql     string
	hash    string
}

func migrations() []migration {
	return []migration{
		{"001", Baseline, BaselineHash},
		{"002", FolderLabelMapping, FolderLabelMappingHash},
		{"003", SentPlacementBackfill, SentPlacementBackfillHash},
		{"004", AuthoringLocalApprovalRename, AuthoringLocalApprovalRenameHash},
		{"005", UnreadCountIndexes, UnreadCountIndexesHash},
		{"006", DraftReplyTo, DraftReplyToHash},
		{"007", InboxReplyTo, InboxReplyToHash},
		{"008", InboxRecipientPolicy, InboxRecipientPolicyHash},
		{"009", SMTPClients, SMTPClientsHash},
		{"010", AllowCustomFromName, AllowCustomFromNameHash},
	}
}

// Migrate accepts only an empty database or an exact supported public schema.
func Migrate(ctx context.Context, conn *sql.Conn) error {
	return migrate(ctx, conn, migrations())
}

func migrate(ctx context.Context, conn *sql.Conn, migrations []migration) error {
	if len(migrations) == 0 {
		return fmt.Errorf("no public baseline registered")
	}
	for i, m := range migrations {
		if m.version != fmt.Sprintf("%03d", i+1) || len(m.hash) != 64 {
			return fmt.Errorf("invalid registered migration %q", m.version)
		}
	}
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var format, objects int
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&format); err != nil {
		return err
	}
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema`).Scan(&objects); err != nil {
		return err
	}
	applied := 0
	if objects != 0 || format != 0 {
		if format != Format {
			return fmt.Errorf("unsupported database lineage %d: use a matching application release and a consistent backup; no automatic conversion is supported", format)
		}
		applied, err = checkMarkers(ctx, tx, migrations)
		if err != nil {
			return err
		}
		if err := CheckHash(ctx, tx, migrations[applied-1].hash); err != nil {
			return err
		}
	}
	for _, m := range migrations[applied:] {
		if _, err := tx.ExecContext(ctx, m.sql); err != nil {
			return fmt.Errorf("migration %s: %w", m.version, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(version,applied_at) VALUES(?,?)`, m.version, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			return err
		}
		if err := CheckHash(ctx, tx, m.hash); err != nil {
			return fmt.Errorf("migration %s: %w", m.version, err)
		}
	}
	if applied != len(migrations) {
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version=%d", Format)); err != nil {
			return err
		}
		if err := ForeignKeyCheck(ctx, tx); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func checkMarkers(ctx context.Context, q Queryer, migrations []migration) (int, error) {
	rows, err := q.QueryContext(ctx, `SELECT version FROM schema_migrations ORDER BY CAST(version AS INTEGER),version`)
	if err != nil {
		return 0, fmt.Errorf("invalid migration metadata: %w", err)
	}
	defer rows.Close()
	i := 0
	for rows.Next() {
		var version string
		if err := rows.Scan(&version); err != nil {
			return 0, err
		}
		if i == len(migrations) || version != migrations[i].version {
			return 0, fmt.Errorf("unsupported or incomplete migration sequence at %q", version)
		}
		i++
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if i == 0 {
		return 0, fmt.Errorf("public database has no baseline marker")
	}
	return i, nil
}

// Validate checks the current public schema without changing it.
func Validate(ctx context.Context, q Queryer) error {
	var format int
	if err := q.QueryRowContext(ctx, "PRAGMA user_version").Scan(&format); err != nil {
		return err
	}
	if format != Format {
		return fmt.Errorf("unsupported database lineage %d", format)
	}
	current := migrations()
	applied, err := checkMarkers(ctx, q, current)
	if err != nil {
		return err
	}
	if applied != len(current) {
		return fmt.Errorf("database requires a supported public migration")
	}
	return CheckHash(ctx, q, current[len(current)-1].hash)
}

// CheckHash rejects schema drift, including changed constraints or index predicates.
func CheckHash(ctx context.Context, q Queryer, expected string) error {
	got, err := Fingerprint(ctx, q)
	if err != nil {
		return err
	}
	if got != expected {
		return fmt.Errorf("database schema differs from the supported schema (got %s, expected %s); no automatic repair is permitted", got, expected)
	}
	return nil
}

// Fingerprint covers object kinds, names, owners and complete DDL, not data.
func Fingerprint(ctx context.Context, q Queryer) (string, error) {
	rows, err := q.QueryContext(ctx, `SELECT type,name,tbl_name,sql FROM sqlite_schema WHERE substr(name,1,7)<>'sqlite_' ORDER BY type,name`)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	h := sha256.New()
	for rows.Next() {
		var kind, name, table, ddl string
		if err := rows.Scan(&kind, &name, &table, &ddl); err != nil {
			return "", err
		}
		for _, value := range []string{kind, name, table, sqlTokens(ddl)} {
			fmt.Fprintf(h, "%d:", len(value))
			io.WriteString(h, value)
		}
	}
	return fmt.Sprintf("%x", h.Sum(nil)), rows.Err()
}

// sqlTokens ignores formatting/comments but preserves quoted values and token boundaries.
func sqlTokens(s string) string {
	var out strings.Builder
	for i := 0; i < len(s); {
		start := i
		switch {
		case strings.ContainsRune(" \t\r\n\f", rune(s[i])):
			i++
			continue
		case strings.HasPrefix(s[i:], "--"):
			for i < len(s) && s[i] != '\n' {
				i++
			}
			continue
		case strings.HasPrefix(s[i:], "/*"):
			end := strings.Index(s[i+2:], "*/")
			if end < 0 {
				return s
			}
			i += end + 4
			continue
		case strings.ContainsRune("'\"`[", rune(s[i])):
			end := s[i]
			if end == '[' {
				end = ']'
			}
			i++
			for i < len(s) {
				if s[i] != end {
					i++
					continue
				}
				i++
				if i < len(s) && s[i] == end && end != ']' {
					i++
					continue
				}
				break
			}
		default:
			i++
			if word(s[start]) {
				for i < len(s) && word(s[i]) {
					i++
				}
			}
		}
		fmt.Fprintf(&out, "%d:%s", i-start, s[start:i])
	}
	return out.String()
}

func word(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '$' || c >= 128
}

// ForeignKeyCheck must run before committing schema changes.
func ForeignKeyCheck(ctx context.Context, q Queryer) error {
	rows, err := q.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return err
	}
	defer rows.Close()
	if rows.Next() {
		return fmt.Errorf("database foreign key check failed")
	}
	return rows.Err()
}
