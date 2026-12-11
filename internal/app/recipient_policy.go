package app

import (
	"strings"

	"github.com/dellarb/mammothmail/internal/model"
)

// RecipientsNotAllowedError refuses a send because the inbox's recipient allow
// list does not permit some of its addresses.
type RecipientsNotAllowedError struct {
	Recipients []string
}

func (e *RecipientsNotAllowedError) Error() string {
	return "recipient not allowed: " + strings.Join(e.Recipients, ", ") + " is not on this inbox's send allow list"
}

// checkRecipientPolicy checks all final recipients before the message is queued.
func checkRecipientPolicy(inbox model.Inbox, to, cc, bcc []string) error {
	if unlisted := inbox.UnlistedRecipients(to, cc, bcc); len(unlisted) > 0 {
		return &RecipientsNotAllowedError{Recipients: unlisted}
	}
	return nil
}
