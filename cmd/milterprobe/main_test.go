package main

import (
	"net"
	"testing"
	"time"

	"doppelgaenger/internal/protocol"
)

// TestProbeEndsSessionWithQuit checks that the probe closes its session with QUIT, so the proxy logs a routine close.
func TestProbeEndsSessionWithQuit(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	defer func() {
		_ = listener.Close()
	}()

	commands := make(chan byte, 2)

	go serveOneProbeSession(t, listener, commands)

	result, err := runProbe(listener.Addr().String(), 'O', nil, time.Second)
	if err != nil {
		t.Fatalf("probe: %v", err)
	}

	if result.Decision != "continue" {
		t.Fatalf("expected continue, got %q", result.Decision)
	}

	for _, want := range []byte{'O', protocol.MilterQuitCommand} {
		select {
		case got := <-commands:
			if got != want {
				t.Fatalf("expected command %q, got %q", want, got)
			}
		case <-time.After(time.Second):
			t.Fatalf("command %q not received", want)
		}
	}
}

// serveOneProbeSession answers the first frame with continue and reports every received command.
func serveOneProbeSession(t *testing.T, listener net.Listener, commands chan<- byte) {
	t.Helper()

	conn, err := listener.Accept()
	if err != nil {
		return
	}

	defer func() {
		_ = conn.Close()
	}()

	_ = conn.SetDeadline(time.Now().Add(time.Second))

	for reply := true; ; reply = false {
		frame, err := protocol.ReadFrame(conn)
		if err != nil {
			return
		}

		commands <- frame.Command

		if reply {
			_, _ = conn.Write(protocol.EncodeFrame('c', nil))
		}
	}
}
