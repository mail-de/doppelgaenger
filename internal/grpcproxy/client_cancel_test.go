package grpcproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"doppelgaenger/internal/logging"
	"doppelgaenger/internal/observability"
)

const (
	testContextCanceledText = "context canceled"
	testCleanPrimaryCase    = "clean primary"
	testCaseClientCanceled  = "client canceled"
	testCaseForcedStop      = "forced stop"
	testLevelNotice         = "NOTICE"
	testLevelError          = "ERROR"
)

// clientCancelContexts returns a caller context that was cancelled and one whose deadline passed.
func clientCancelContexts(t *testing.T) (context.Context, context.Context) {
	t.Helper()

	canceled, cancel := context.WithCancel(context.Background())
	cancel()

	expired, expire := context.WithDeadline(context.Background(), time.Unix(0, 0))
	t.Cleanup(expire)

	return canceled, expired
}

// TestGRPCIngressOutcomeSeparatesClientCancels reproduces RPCs whose caller went away before the primary answered:
// the Canceled status counted as a primary error. A server-side cancellation, a forced stop and a deadline keep
// their outcomes.
func TestGRPCIngressOutcomeSeparatesClientCancels(t *testing.T) {
	canceled, expired := clientCancelContexts(t)
	canceledStatus := status.Error(codes.Canceled, testContextCanceledText)

	tests := []struct {
		name          string
		ctx           context.Context
		err           error
		forceStopping bool
		want          string
	}{
		{name: "client canceled status", ctx: canceled, err: canceledStatus, want: observability.OutcomeClientCanceled},
		{name: "client canceled context", ctx: canceled, err: context.Canceled, want: observability.OutcomeClientCanceled},
		{name: testCaseForcedStop, ctx: canceled, err: canceledStatus, forceStopping: true, want: observability.OutcomePrimaryError},
		{name: "canceled while client connected", ctx: context.Background(), err: status.Error(codes.Canceled, "upstream canceled"), want: observability.OutcomePrimaryError},
		{name: "server deadline", ctx: expired, err: status.Error(codes.DeadlineExceeded, "deadline"), want: observability.OutcomeTimeout},
		{name: "primary unavailable", ctx: canceled, err: status.Error(codes.Unavailable, "refused"), want: observability.OutcomePrimaryError},
		{name: "local error", ctx: context.Background(), err: errors.New("local"), want: observability.OutcomeError},
		{name: testCleanPrimaryCase, ctx: canceled, want: observability.OutcomeOK},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := &Handler{}
			handler.forceStopping.Store(tt.forceStopping)

			if got := handler.ingressOutcome(tt.ctx, tt.err); got != tt.want {
				t.Fatalf("ingressOutcome() = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestGRPCIngressSpanResultSkipsClientCancels covers the ingress span: a client cancel ends without error status
// or recorded error, although the primary status is Canceled; primary failures keep both.
func TestGRPCIngressSpanResultSkipsClientCancels(t *testing.T) {
	primaryErr := status.Error(codes.Canceled, testContextCanceledText)

	tests := []struct {
		name         string
		rpcCtx       grpcRPCContext
		wantFailure  string
		wantRecorded error
	}{
		{name: testCaseClientCanceled, rpcCtx: grpcRPCContext{outcome: observability.OutcomeClientCanceled, spanErr: primaryErr, primaryStatus: codes.Canceled}},
		{name: "primary error", rpcCtx: grpcRPCContext{outcome: observability.OutcomePrimaryError, spanErr: primaryErr, primaryStatus: codes.Canceled}, wantFailure: primaryErr.Error(), wantRecorded: primaryErr},
		{name: "primary status", rpcCtx: grpcRPCContext{outcome: observability.OutcomeOK, primaryStatus: codes.NotFound}, wantFailure: codes.NotFound.String()},
		{name: testCleanPrimaryCase, rpcCtx: grpcRPCContext{outcome: observability.OutcomeOK}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			failure, recorded := grpcIngressSpanResult(&tt.rpcCtx)
			if failure != tt.wantFailure || !errors.Is(recorded, tt.wantRecorded) {
				t.Fatalf("grpcIngressSpanResult() = %q, %v; want %q, %v", failure, recorded, tt.wantFailure, tt.wantRecorded)
			}
		})
	}
}

// TestGRPCBackendCallResultCountsClientCancels covers the primary backend metric: a call its caller cancelled is
// labelled canceled without span error; otherwise the same status stays a backend error.
func TestGRPCBackendCallResultCountsClientCancels(t *testing.T) {
	err := status.Error(codes.Canceled, testContextCanceledText)
	result := grpcStreamResult{StatusCode: codes.Canceled, Err: testContextCanceledText}

	label, spanErr := grpcBackendCallResult(true, result, err)
	if label != observability.ResultCanceled || spanErr != nil {
		t.Fatalf("client cancel = %q, %v; want %q, nil", label, spanErr, observability.ResultCanceled)
	}

	label, spanErr = grpcBackendCallResult(false, result, err)
	if label != observability.ResultError || !errors.Is(spanErr, err) {
		t.Fatalf("no client cancel = %q, %v; want %q, %v", label, spanErr, observability.ResultError, err)
	}
}

// TestFinishRPCResultClassifiesClientCancelsOnce drives the RPC completion: a caller cancel ends as client_canceled
// with a notice record, while the same cancellation during a forced stop stays a primary error at ERROR.
func TestFinishRPCResultClassifiesClientCancelsOnce(t *testing.T) {
	canceled, _ := clientCancelContexts(t)
	primaryErr := status.Error(codes.Canceled, testContextCanceledText)

	tests := []struct {
		name          string
		forceStopping bool
		wantOutcome   string
		wantLevel     string
	}{
		{name: testCaseClientCanceled, wantOutcome: observability.OutcomeClientCanceled, wantLevel: testLevelNotice},
		{name: testCaseForcedStop, forceStopping: true, wantOutcome: observability.OutcomePrimaryError, wantLevel: testLevelError},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var output bytes.Buffer

			handler := &Handler{logger: slog.New(logging.NewHandler(&output, true, "info"))}
			handler.forceStopping.Store(tt.forceStopping)

			rpcCtx := &grpcRPCContext{}
			handler.finishRPCResult(canceled, canceled, nil, testFullMethodUnary, rpcCtx, Decision{}, nil,
				grpcShadowPolicyDecision{}, nil, grpcStreamResult{StatusCode: codes.Canceled, Err: testContextCanceledText}, primaryErr)

			record := decodeRPCRecord(t, output.Bytes())
			if rpcCtx.outcome != tt.wantOutcome || record["level"] != tt.wantLevel {
				t.Fatalf("outcome = %q, level = %v; want %q, %s", rpcCtx.outcome, record["level"], tt.wantOutcome, tt.wantLevel)
			}
		})
	}
}

// decodeRPCRecord decodes the single JSON RPC result record a test handler wrote.
func decodeRPCRecord(t *testing.T, output []byte) map[string]any {
	t.Helper()

	var record map[string]any
	if err := json.Unmarshal(output, &record); err != nil {
		t.Fatalf("decode log record: %v (%s)", err, output)
	}

	return record
}

// TestRPCResultClientCancelSeverity reproduces client-cancelled RPCs logged at ERROR: they are notice records marked
// client_canceled, also when the cut-off request made the shadow fail.
func TestRPCResultClientCancelSeverity(t *testing.T) {
	var output bytes.Buffer

	handler := &Handler{logger: slog.New(logging.NewHandler(&output, true, "info"))}
	handler.logRPCResult(&grpcRPCContext{outcome: observability.OutcomeClientCanceled}, testFullMethodUnary, Decision{}, nil,
		grpcShadowPolicyDecision{}, grpcStreamResult{Err: testContextCanceledText}, grpcStreamResult{Err: "shadow stream reset"}, grpcCompareResult{})

	record := decodeRPCRecord(t, output.Bytes())
	if record["level"] != testLevelNotice || record[grpcClientCanceledField] != true {
		t.Fatalf("log record level = %v, %s = %v; want NOTICE, true", record["level"], grpcClientCanceledField, record[grpcClientCanceledField])
	}
}
