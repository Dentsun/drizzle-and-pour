package iso8583

import (
	"bytes"
	"fmt"
	"io"

	"github.com/moov-io/iso8583/network"
)

// ReadFrame reads one message: a 2-byte big-endian length, then that many bytes.
// It blocks until the whole frame has arrived, however many reads that takes.
func ReadFrame(r io.Reader) ([]byte, error) {
	h := network.NewBinary2BytesHeader()
	if _, err := h.ReadFrom(r); err != nil {
		return nil, fmt.Errorf("reading frame length: %w", err)
	}
	body := make([]byte, h.Length())
	if _, err := io.ReadFull(r, body); err != nil {
		return nil, fmt.Errorf("reading frame body: %w", err)
	}
	return body, nil
}

// WriteFrame writes the length header and the packed message in one Write, so
// frames from concurrent writers never interleave on a writer that is atomic per call.
func WriteFrame(w io.Writer, packed []byte) error {
	h := network.NewBinary2BytesHeader()
	if err := h.SetLength(len(packed)); err != nil {
		return err
	}
	var buf bytes.Buffer
	if _, err := h.WriteTo(&buf); err != nil {
		return err
	}
	buf.Write(packed)
	_, err := w.Write(buf.Bytes())
	return err
}
