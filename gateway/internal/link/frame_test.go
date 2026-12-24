package link

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"testing"
)

func TestFrameRoundTrip(t *testing.T) {
	in := Frame{Type: TypeWork, Flags: FlagFromGateway, Stream: 7, Payload: []byte(`{"id":"m1"}`)}
	var buf bytes.Buffer
	if err := WriteFrame(&buf, in); err != nil {
		t.Fatal(err)
	}
	out, err := ReadFrame(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if out.Type != in.Type || out.Flags != in.Flags || out.Stream != in.Stream || !bytes.Equal(out.Payload, in.Payload) {
		t.Fatalf("got %+v want %+v", out, in)
	}
}

func TestJSONFrameRoundTrip(t *testing.T) {
	f, err := JSONFrame(TypeHello, 0, 0, map[string]string{"worker": "w"})
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]string
	if err := f.Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got["worker"] != "w" {
		t.Fatalf("got %v", got)
	}
}

func TestReadFrameRejectsBadMagic(t *testing.T) {
	var buf bytes.Buffer
	_ = WriteFrame(&buf, Frame{Type: TypePing})
	raw := buf.Bytes()
	raw[0] = 'X'
	if _, err := ReadFrame(bytes.NewReader(raw)); !errors.Is(err, ErrBadMagic) {
		t.Fatalf("got %v", err)
	}
}

func TestReadFrameRejectsFutureVersion(t *testing.T) {
	var h [HeaderSize]byte
	h[0], h[1] = magic0, magic1
	h[2] = (Version + 1) << 4
	if _, err := ReadFrame(bytes.NewReader(h[:])); !errors.Is(err, ErrBadVersion) {
		t.Fatalf("got %v", err)
	}
}

func TestReadFrameRejectsOversizedLength(t *testing.T) {
	var h [HeaderSize]byte
	h[0], h[1] = magic0, magic1
	h[2] = Version << 4
	binary.BigEndian.PutUint32(h[8:12], MaxFrame+1)
	if _, err := ReadFrame(bytes.NewReader(h[:])); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("got %v", err)
	}
}

func TestReadFrameShortPayload(t *testing.T) {
	var h [HeaderSize]byte
	h[0], h[1] = magic0, magic1
	h[2] = Version << 4
	binary.BigEndian.PutUint32(h[8:12], 8)
	if _, err := ReadFrame(bytes.NewReader(h[:])); err == nil || !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("got %v", err)
	}
}
