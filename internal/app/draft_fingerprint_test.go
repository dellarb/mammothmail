package app

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"

	"github.com/dellarb/mammothmail/internal/model"
)

// TestDraftFingerprintStableWithoutReplyTo pins the upgrade guarantee: a draft
// with no Reply-To hashes exactly as it did before the field existed, so a
// request pending approval across the upgrade still matches. A Reply-To, when
// present, changes the fingerprint so it is part of what the approver reviewed.
func TestDraftFingerprintStableWithoutReplyTo(t *testing.T) {
	d := model.Draft{InboxID: "in_1", FromAddress: "a@example.com", FromName: "A", ReplyToMessageID: "msg_1", To: []string{"b@example.net"}, Subject: "Hi", Text: "body"}
	atts := []model.DraftAttachment{{ID: "att_1", Filename: "f.txt", ContentType: "text/plain", Size: 3, ContentHash: "abc"}}

	// The payload exactly as it was serialized before Reply-To was added.
	type attFingerprint struct {
		ID          string `json:"id"`
		Filename    string `json:"filename"`
		ContentType string `json:"content_type"`
		Size        int64  `json:"size"`
		ContentHash string `json:"content_hash"`
	}
	legacy := struct {
		InboxID  string           `json:"inbox_id"`
		From     string           `json:"from_address"`
		FromName string           `json:"from_name"`
		ReplyTo  string           `json:"reply_to_message_id"`
		To       []string         `json:"to"`
		CC       []string         `json:"cc"`
		BCC      []string         `json:"bcc"`
		Subject  string           `json:"subject"`
		Text     string           `json:"text"`
		HTML     string           `json:"html"`
		Attach   []attFingerprint `json:"attachments"`
	}{d.InboxID, d.FromAddress, d.FromName, d.ReplyToMessageID, d.To, d.CC, d.BCC, d.Subject, d.Text, d.HTML, []attFingerprint{{"att_1", "f.txt", "text/plain", 3, "abc"}}}
	b, _ := json.Marshal(legacy)
	sum := sha256.Sum256(b)
	if got := draftContentHash(d, atts); got != hex.EncodeToString(sum[:]) {
		t.Fatal("fingerprint of a draft without Reply-To changed")
	}

	withReplyTo := d
	withReplyTo.ReplyTo = []string{"help@elsewhere.org"}
	if draftContentHash(withReplyTo, atts) == draftContentHash(d, atts) {
		t.Fatal("Reply-To is not part of the approval fingerprint")
	}
}
