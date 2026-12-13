package protocol

import (
	"encoding/binary"
	"errors"
	"io"
)

// MaxMilterFrameLength bounds one Milter frame (command byte plus payload). libmilter negotiates at most 1 MiB, so
// 16 MiB never rejects a legitimate frame while it stops a single length header from forcing a 4 GiB allocation.
const MaxMilterFrameLength = 16 << 20

// ErrMilterFrameTooLong reports a frame header that announces more than MaxMilterFrameLength bytes.
var ErrMilterFrameTooLong = errors.New("milter frame too long")

// MilterFrame contains one decoded Milter frame.
type MilterFrame struct {
	Command byte
	Payload []byte
	Raw     []byte
}

// ReadFrame reads and decodes one Milter frame from reader.
func ReadFrame(reader io.Reader) (MilterFrame, error) {
	return readMilterFrame(reader)
}

// readMilterFrame decodes one length-prefixed frame. A plain io.EOF means a clean close before the frame header;
// any close inside a frame is io.ErrUnexpectedEOF.
func readMilterFrame(reader io.Reader) (MilterFrame, error) {
	var lenBuf [4]byte
	if _, err := io.ReadFull(reader, lenBuf[:]); err != nil {
		return MilterFrame{}, err
	}

	frameLen := binary.BigEndian.Uint32(lenBuf[:])
	if frameLen < 1 {
		return MilterFrame{}, errors.New("milter frame too short")
	}

	if frameLen > MaxMilterFrameLength {
		return MilterFrame{}, ErrMilterFrameTooLong
	}

	payload := make([]byte, frameLen)
	if _, err := io.ReadFull(reader, payload); err != nil {
		// A header without its payload is a truncated frame, never a clean close between frames.
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}

		return MilterFrame{}, err
	}

	frame := MilterFrame{
		Command: payload[0],
		Payload: payload[1:],
	}
	frame.Raw = encodeMilterFrame(frame.Command, frame.Payload)

	return frame, nil
}

// EncodeFrame encodes one Milter frame from a command and its payload.
func EncodeFrame(command byte, payload []byte) []byte {
	return encodeMilterFrame(command, payload)
}

// encodeMilterFrame builds the length-prefixed wire form of one frame.
func encodeMilterFrame(command byte, payload []byte) []byte {
	frameLen := 1 + len(payload)
	buffer := make([]byte, 4+frameLen)
	binary.BigEndian.PutUint32(buffer[:4], uint32(frameLen))
	buffer[4] = command
	copy(buffer[5:], payload)

	return buffer
}
