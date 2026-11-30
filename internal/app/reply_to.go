package app

import (
	"bufio"
	"net/mail"
	"os"
)

// storedReplyTo reads the Reply-To header of a queued message's stored MIME.
// The stored file is the frozen artifact every retry replays, so structured
// (HTTP API) adapters take Reply-To from it rather than from a second copy in
// the database. Only the header block is read.
func storedReplyTo(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	msg, err := mail.ReadMessage(bufio.NewReader(f))
	if err != nil {
		return nil, err
	}
	if msg.Header.Get("Reply-To") == "" {
		return nil, nil
	}
	list, err := msg.Header.AddressList("Reply-To")
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(list))
	for _, a := range list {
		out = append(out, a.Address)
	}
	return out, nil
}
