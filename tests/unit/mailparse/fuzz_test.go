package mailparse_test

import (
	"testing"

	"github.com/dellarb/mammothmail/internal/mailparse"
)

// FuzzParseBytes drives the MIME parser with untrusted input. The seed corpus
// runs as ordinary unit tests; longer fuzzing is manual (see docs/TESTING.md).
// Errors are expected for malformed input — only panics and hangs fail.
func FuzzParseBytes(f *testing.F) {
	f.Add([]byte("From: Sender <b@test>\r\nTo: c@d.test\r\nSubject: hi\r\n\r\nbody text\r\n"))
	f.Add([]byte("From: a@b.test\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=x\r\n\r\n--x\r\nContent-Type: text/plain\r\n\r\npart one\r\n--x--\r\n"))
	f.Add([]byte("From: a@b.test\r\nSubject: =?utf-8?B?4oKs?=\r\n\r\n"))
	f.Add([]byte(""))
	f.Add([]byte("\x00\xff\xfe garbage \r\n\r\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _ = mailparse.ParseBytes(data)
		_ = mailparse.PreviewBytes(data)
	})
}
