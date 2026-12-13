package milterproxy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"slices"
	"strings"
	"testing"

	"doppelgaenger/internal/logging"
	"doppelgaenger/internal/protocol"
)

func TestFrameResultWarningSeverity(t *testing.T) {
	var output bytes.Buffer

	handler := &Handler{logger: slog.New(logging.NewHandler(&output, false, "warn"))}
	handler.logFrameResult(context.Background(), 1, "", "body", true, protocol.RunResult{ShadowErr: "transport failed"})

	if !strings.Contains(output.String(), "level=WARN") {
		t.Fatalf("shadow error missing: %s", output.String())
	}
}

const (
	testLevelDebug      = "DEBUG"
	testLevelError      = "ERROR"
	testMsgClientClosed = "milter_client_closed"
	testMsgReadFailed   = "milter_read_failed"
)

// TestMilterReadEndSeverity pins how each way a Milter connection ends is logged: routine closes at debug, a close in
// the middle of a session as a warning, a locally closed connection silently and read failures as errors.
func TestMilterReadEndSeverity(t *testing.T) {
	cases := []struct {
		reader      io.Reader
		name        string
		wantLevel   string
		wantMsg     string
		lastCommand byte
	}{
		{name: "clean close after quit", reader: bytes.NewReader(nil), lastCommand: 'Q', wantLevel: testLevelDebug, wantMsg: testMsgClientClosed},
		{name: "clean close after quit with new connection", reader: bytes.NewReader(nil), lastCommand: 'K', wantLevel: testLevelDebug, wantMsg: testMsgClientClosed},
		{name: "clean close before any frame", reader: bytes.NewReader(nil), wantLevel: testLevelDebug, wantMsg: testMsgClientClosed},
		{name: "clean close inside a session", reader: bytes.NewReader(nil), lastCommand: 'B', wantLevel: "WARN", wantMsg: "milter_client_closed_early"},
		{name: "locally closed connection", reader: failingReader{err: net.ErrClosed}, lastCommand: 'B'},
		{name: "truncated frame header", reader: bytes.NewReader([]byte{0, 0}), wantLevel: testLevelError, wantMsg: testMsgReadFailed},
		{name: "frame header without payload", reader: bytes.NewReader([]byte{0, 0, 0, 5}), wantLevel: testLevelError, wantMsg: testMsgReadFailed},
		{name: "truncated frame payload", reader: bytes.NewReader([]byte{0, 0, 0, 5, 'Q'}), wantLevel: testLevelError, wantMsg: testMsgReadFailed},
		{name: "oversized frame header", reader: bytes.NewReader([]byte{0xff, 0xff, 0xff, 0xff}), wantLevel: testLevelError, wantMsg: testMsgReadFailed},
		{name: "transport failure", reader: failingReader{err: errors.New("connection reset by peer")}, wantLevel: testLevelError, wantMsg: testMsgReadFailed},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var output bytes.Buffer

			handler := &Handler{logger: slog.New(logging.NewHandler(&output, false, "debug"))}
			_, err := protocol.ReadFrame(tc.reader)

			if !handler.shouldStopMilterLoop(err, tc.lastCommand) {
				t.Fatalf("read result %v must end the Milter loop", err)
			}

			assertSingleLogLine(t, output.String(), tc.wantLevel, tc.wantMsg)
		})
	}
}

// assertSingleLogLine checks that output holds exactly the expected line, or nothing when wantLevel is empty.
func assertSingleLogLine(t *testing.T, output, wantLevel, wantMsg string) {
	t.Helper()

	if wantLevel == "" {
		if output != "" {
			t.Fatalf("expected no log line, got %s", output)
		}

		return
	}

	fields := strings.Fields(output)
	if strings.Count(output, "\n") != 1 || !slices.Contains(fields, "level="+wantLevel) || !slices.Contains(fields, "msg="+wantMsg) {
		t.Fatalf("expected one %s %s line, got %s", wantLevel, wantMsg, output)
	}
}

// failingReader returns a fixed transport error on every read.
type failingReader struct {
	err error
}

// Read implements io.Reader by failing with the configured error.
func (r failingReader) Read([]byte) (int, error) {
	return 0, r.err
}
