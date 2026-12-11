package mxwire_test

import (
	"bytes"
	"testing"

	"github.com/dellarb/mammothmail/internal/mxwire"
)

// FuzzReadFrame drives the session frame reader with untrusted wire bytes.
// Seeds are real frames produced by WriteFrame/JSONFrame; the fuzz body reads
// frames until the stream stops yielding them (bounded by the input length).
func FuzzReadFrame(f *testing.F) {
	var chunk bytes.Buffer
	if err := mxwire.WriteFrame(&chunk, mxwire.ChunkFrame(7, 9, 3, []byte("hello chunk"))); err != nil {
		f.Fatal(err)
	}
	f.Add(chunk.Bytes())
	jf, err := mxwire.JSONFrame(mxwire.FrameHello, 0, 0, mxwire.Hello{Version: mxwire.V1Protocol})
	if err != nil {
		f.Fatal(err)
	}
	var wire bytes.Buffer
	if err := mxwire.WriteFrame(&wire, jf); err != nil {
		f.Fatal(err)
	}
	f.Add(wire.Bytes())
	f.Add([]byte{})
	f.Add([]byte{1, 2, 3})

	f.Fuzz(func(t *testing.T, data []byte) {
		r := bytes.NewReader(data)
		for {
			frame, err := mxwire.ReadFrame(r)
			if err != nil {
				return
			}
			_, _, _ = mxwire.DecodeChunk(frame)
		}
	})
}
