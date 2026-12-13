package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"doppelgaenger/internal/config"
	"doppelgaenger/internal/logging"
	"doppelgaenger/internal/observability"
)

const (
	testClientClosedMessage   = "client_closed_request"
	testPrimaryFailedMessage  = "primary_request_failed"
	testLogLevelNotice        = "NOTICE"
	testLogLevelError         = "ERROR"
	testPrimaryConnectRefused = "dial tcp: connection refused"
)

// TestHandleClientCanceledRequestIsNotPrimaryFailure reproduces requests whose client went away before the primary
// answered: they were logged as primary_request_failed at ERROR and answered with 502, although the primary did not
// fail. Real primary failures and server-side deadlines keep the primary failure record.
func TestHandleClientCanceledRequestIsNotPrimaryFailure(t *testing.T) {
	tests := []struct {
		name       string
		ctx        func(t *testing.T) context.Context
		primaryErr error
		wantMsg    string
		wantLevel  string
		wantStatus int
	}{
		{name: "client canceled", ctx: canceledTestContext, wantMsg: testClientClosedMessage, wantLevel: testLogLevelNotice, wantStatus: statusClientClosedRequest},
		{name: "primary failure", ctx: liveTestContext, primaryErr: errors.New(testPrimaryConnectRefused), wantMsg: testPrimaryFailedMessage, wantLevel: testLogLevelError, wantStatus: http.StatusBadGateway},
		{name: "server deadline", ctx: expiredTestContext, wantMsg: testPrimaryFailedMessage, wantLevel: testLogLevelError, wantStatus: http.StatusBadGateway},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			harness := newRuntimeHarness(t, config.Config{}, nil)
			harness.adapter.primaryResponse.Err = tt.primaryErr

			var output bytes.Buffer

			harness.handler.logger = slog.New(logging.NewHandler(&output, true, "info"))

			recorder := performRuntimeRequestWithContext(tt.ctx(t), t, harness.handler, http.MethodPost, testAuthPath, nil)

			if recorder.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d", recorder.Code, tt.wantStatus)
			}

			record := singleJSONLogRecord(t, output.Bytes())
			if record["msg"] != tt.wantMsg || record["level"] != tt.wantLevel {
				t.Fatalf("log record = %v %v, want %s %s", record["level"], record["msg"], tt.wantLevel, tt.wantMsg)
			}
		})
	}
}

// liveTestContext returns a request context that stays open for the whole test.
func liveTestContext(*testing.T) context.Context {
	return context.Background()
}

// canceledTestContext returns a request context whose client already went away.
func canceledTestContext(t *testing.T) context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	t.Cleanup(cancel)

	return ctx
}

// expiredTestContext returns a request context whose server-side deadline already passed.
func expiredTestContext(t *testing.T) context.Context {
	ctx, cancel := context.WithDeadline(context.Background(), time.Unix(0, 0))
	t.Cleanup(cancel)

	return ctx
}

// singleJSONLogRecord decodes the only JSON log record the handler wrote.
func singleJSONLogRecord(t *testing.T, output []byte) map[string]any {
	t.Helper()

	lines := bytes.Split(bytes.TrimSpace(output), []byte("\n"))
	if len(lines) != 1 {
		t.Fatalf("log records = %d, want 1: %s", len(lines), output)
	}

	var record map[string]any
	if err := json.Unmarshal(lines[0], &record); err != nil {
		t.Fatalf("decode log record: %v", err)
	}

	return record
}

// TestPrimaryFailuresCountClientCancelsSeparately covers the ingress outcome and span error of both primary failure
// paths: a request whose client went away counts as client_canceled without a span error, any other failure as a
// primary error.
func TestPrimaryFailuresCountClientCancelsSeparately(t *testing.T) {
	failures := map[string]func(h *Handler, c *gin.Context, err error, outcome *string, spanErr *error){
		"session": func(h *Handler, c *gin.Context, err error, outcome *string, spanErr *error) {
			h.failPrimarySession(c, err, httpRequestContext{}, "", "", outcome, spanErr)
		},
		"request": func(h *Handler, c *gin.Context, err error, outcome *string, spanErr *error) {
			h.failPrimaryRequest(c, err, httpRequestContext{}, "", "", outcome, spanErr, 0, 0)
		},
	}
	canceledErr := fmt.Errorf("post primary: %w", context.Canceled)

	for name, fail := range failures {
		t.Run(name+" client canceled", func(t *testing.T) {
			outcome, spanErr := runPrimaryFailure(canceledTestContext(t), t, canceledErr, fail)
			if outcome != observability.OutcomeClientCanceled || spanErr != nil {
				t.Fatalf("outcome = %q, span error = %v; want %q without span error", outcome, spanErr, observability.OutcomeClientCanceled)
			}
		})

		t.Run(name+" canceled while client connected", func(t *testing.T) {
			outcome, spanErr := runPrimaryFailure(context.Background(), t, canceledErr, fail)
			if outcome != observability.OutcomePrimaryError || !errors.Is(spanErr, context.Canceled) {
				t.Fatalf("outcome = %q, span error = %v; want %q with the error", outcome, spanErr, observability.OutcomePrimaryError)
			}
		})
	}
}

// runPrimaryFailure runs one primary failure path for a request with ctx and returns its outcome and span error.
func runPrimaryFailure(ctx context.Context, t *testing.T, err error, fail func(*Handler, *gin.Context, error, *string, *error)) (string, error) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequestWithContext(ctx, http.MethodPost, testAuthPath, nil)

	handler := &Handler{logger: slog.New(slog.DiscardHandler)}
	outcome := observability.OutcomeOK

	var spanErr error

	fail(handler, c, err, &outcome, &spanErr)

	return outcome, spanErr
}
