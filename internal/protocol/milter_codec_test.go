package protocol

import (
	"bytes"
	"errors"
	"io"
	"testing"
)

func TestMilterFrameRoundTrip(t *testing.T) {
	payload := []byte("payload")
	frame := encodeMilterFrame('c', payload)

	parsed, err := readMilterFrame(bytes.NewReader(frame))
	if err != nil {
		t.Fatalf("expected frame to parse, got error: %v", err)
	}

	if parsed.Command != 'c' {
		t.Fatalf("expected command 'c', got %q", parsed.Command)
	}

	if !bytes.Equal(parsed.Payload, payload) {
		t.Fatalf("expected payload %q, got %q", payload, parsed.Payload)
	}

	if !bytes.Equal(parsed.Raw, frame) {
		t.Fatalf("expected raw frame to match")
	}
}

// TestMilterFrameReadEnds pins the codec contract callers rely on: plain io.EOF only for a close before a frame header.
func TestMilterFrameReadEnds(t *testing.T) {
	cases := []struct {
		want  error
		name  string
		input []byte
	}{
		{name: "close before header", input: nil, want: io.EOF},
		{name: "close inside header", input: []byte{0, 0}, want: io.ErrUnexpectedEOF},
		{name: "close after header", input: []byte{0, 0, 0, 5}, want: io.ErrUnexpectedEOF},
		{name: "close inside payload", input: []byte{0, 0, 0, 5, 'Q'}, want: io.ErrUnexpectedEOF},
		{name: "oversized frame", input: []byte{0x01, 0x00, 0x00, 0x01}, want: ErrMilterFrameTooLong},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := readMilterFrame(bytes.NewReader(tc.input))
			if !errors.Is(err, tc.want) {
				t.Fatalf("expected %v, got %v", tc.want, err)
			}

			if tc.want != io.EOF && errors.Is(err, io.EOF) {
				t.Fatalf("a close inside a frame must not look like a clean close: %v", err)
			}
		})
	}
}

// TestMilterFrameAtLengthLimit accepts a frame of exactly MaxMilterFrameLength bytes.
func TestMilterFrameAtLengthLimit(t *testing.T) {
	frame := encodeMilterFrame('B', make([]byte, MaxMilterFrameLength-1))

	parsed, err := readMilterFrame(bytes.NewReader(frame))
	if err != nil {
		t.Fatalf("expected frame at the length limit to parse, got %v", err)
	}

	if len(parsed.Payload) != MaxMilterFrameLength-1 {
		t.Fatalf("expected payload of %d bytes, got %d", MaxMilterFrameLength-1, len(parsed.Payload))
	}
}
