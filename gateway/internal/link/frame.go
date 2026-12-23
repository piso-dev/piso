// Package link carries the worker control channel: one long-lived, multiplexed
// connection per worker, replacing the connection-per-request relay hop and the
// fixed tunnel pool.
//
// A frame is a fixed 12-byte header followed by its payload:
//
//	magic(2) | version:type(1) | flags(1) | stream(4) | length(4) | payload
//
// Control frames (HELLO, WORK, ACK, RESULT, ...) carry JSON. File bytes travel
// as STREAM_* frames on a stream id, in either direction. Every multi-byte
// field is big-endian.
package link

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

const (
	magic0 = 0x50 // 'P'
	magic1 = 0x4C // 'L'

	// Version is the wire version. It travels in the high nibble of the type
	// byte, so a peer can reject a future format before it parses a payload.
	Version = 1

	// HeaderSize is the fixed frame header length.
	HeaderSize = 12

	// MaxFrame bounds one frame payload. Control frames are small; a stream
	// chunk stays well under this. A larger length is a protocol error, not an
	// allocation.
	MaxFrame = 1 << 20

	// StreamChunk is the largest payload a STREAM_DATA frame should carry.
	StreamChunk = 64 << 10
)

// Type identifies a frame. The low nibble of the version:type byte.
type Type uint8

const (
	TypeHello       Type = 0x1
	TypeWelcome     Type = 0x2
	TypeWork        Type = 0x3
	TypeAck         Type = 0x4
	TypeResult      Type = 0x5
	TypeStreamBegin Type = 0x6
	TypeStreamData  Type = 0x7
	TypeStreamEnd   Type = 0x8
	TypeStreamReset Type = 0x9
	TypePing        Type = 0xA
	TypePong        Type = 0xB
	TypeGoAway      Type = 0xC
	TypeError       Type = 0xD
)

func (t Type) String() string {
	switch t {
	case TypeHello:
		return "HELLO"
	case TypeWelcome:
		return "WELCOME"
	case TypeWork:
		return "WORK"
	case TypeAck:
		return "ACK"
	case TypeResult:
		return "RESULT"
	case TypeStreamBegin:
		return "STREAM_BEGIN"
	case TypeStreamData:
		return "STREAM_DATA"
	case TypeStreamEnd:
		return "STREAM_END"
	case TypeStreamReset:
		return "STREAM_RESET"
	case TypePing:
		return "PING"
	case TypePong:
		return "PONG"
	case TypeGoAway:
		return "GOAWAY"
	case TypeError:
		return "ERROR"
	default:
		return fmt.Sprintf("TYPE(%#x)", uint8(t))
	}
}

// Frame flags. STREAM_* frames use direction to say which side sends the bytes.
const (
	// FlagFromGateway marks a stream whose bytes flow gateway -> worker.
	FlagFromGateway uint8 = 1 << 0
	// FlagFinal marks the last frame of a control exchange.
	FlagFinal uint8 = 1 << 1
)

// Frame is one decoded link frame.
type Frame struct {
	Type    Type
	Flags   uint8
	Stream  uint32
	Payload []byte
}

var (
	// ErrBadMagic means the stream is not a link connection.
	ErrBadMagic = errors.New("link: bad magic")
	// ErrBadVersion means the peer speaks a version this build does not.
	ErrBadVersion = errors.New("link: unsupported version")
	// ErrFrameTooLarge means the declared payload exceeds MaxFrame.
	ErrFrameTooLarge = errors.New("link: frame too large")
)

// ReadFrame reads one frame. The payload is freshly allocated, so the caller
// owns it.
func ReadFrame(r io.Reader) (Frame, error) {
	var h [HeaderSize]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return Frame{}, err
	}
	if h[0] != magic0 || h[1] != magic1 {
		return Frame{}, ErrBadMagic
	}
	if h[2]>>4 != Version {
		return Frame{}, fmt.Errorf("%w: %d", ErrBadVersion, h[2]>>4)
	}
	f := Frame{
		Type:   Type(h[2] & 0x0F),
		Flags:  h[3],
		Stream: binary.BigEndian.Uint32(h[4:8]),
	}
	n := binary.BigEndian.Uint32(h[8:12])
	if n > MaxFrame {
		return Frame{}, fmt.Errorf("%w: %d", ErrFrameTooLarge, n)
	}
	if n > 0 {
		f.Payload = make([]byte, n)
		if _, err := io.ReadFull(r, f.Payload); err != nil {
			return Frame{}, err
		}
	}
	return f, nil
}

// WriteFrame writes one frame. A caller that writes from several goroutines
// must serialize them, because the header and payload are two writes.
func WriteFrame(w io.Writer, f Frame) error {
	if len(f.Payload) > MaxFrame {
		return fmt.Errorf("%w: %d", ErrFrameTooLarge, len(f.Payload))
	}
	var h [HeaderSize]byte
	h[0], h[1] = magic0, magic1
	h[2] = Version<<4 | byte(f.Type)&0x0F
	h[3] = f.Flags
	binary.BigEndian.PutUint32(h[4:8], f.Stream)
	binary.BigEndian.PutUint32(h[8:12], uint32(len(f.Payload)))
	if _, err := w.Write(h[:]); err != nil {
		return err
	}
	if len(f.Payload) > 0 {
		if _, err := w.Write(f.Payload); err != nil {
			return err
		}
	}
	return nil
}

// JSONFrame builds a control frame whose payload is v encoded as JSON.
func JSONFrame(t Type, flags uint8, stream uint32, v any) (Frame, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return Frame{}, err
	}
	return Frame{Type: t, Flags: flags, Stream: stream, Payload: raw}, nil
}

// Decode unmarshals a control frame's payload into v.
func (f Frame) Decode(v any) error {
	if len(f.Payload) == 0 {
		return nil
	}
	return json.Unmarshal(f.Payload, v)
}
