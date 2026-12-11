// This file intentionally lives in package ws rather than under tests/unit
// because the frame reader is unexported; the black-box tests/unit convention
// cannot reach readMessage. This mirrors the documented in-package exception
// for cmd/server/mxruntime_test.go.
package ws

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"testing"
)

// FuzzReadMessage drives the WebSocket frame/message reader with untrusted
// client bytes. The seed is a masked text frame ("hello", zero mask key);
// the fuzz body needs a live peer end for pong replies, drained to Discard.
func FuzzReadMessage(f *testing.F) {
	f.Add([]byte{0x81, 0x85, 0, 0, 0, 0, 'h', 'e', 'l', 'l', 'o'})
	f.Add([]byte{0x89, 0x82, 0, 0, 0, 0, 'p', 'i'})
	f.Add([]byte{0x01, 0x83, 0, 0, 0, 0, 'a', 'b', 'c', 0x80, 0x81, 0, 0, 0, 0, 'd'})
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, data []byte) {
		server, client := net.Pipe()
		defer server.Close()
		defer client.Close()
		go func() { _, _ = io.Copy(io.Discard, client) }()
		c := &Conn{c: server, r: bufio.NewReader(bytes.NewReader(data))}
		for i := 0; i < 16; i++ {
			if _, _, err := c.readMessage(); err != nil {
				return
			}
		}
	})
}
