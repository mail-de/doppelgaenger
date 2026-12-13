package observability

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	grpccodes "google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestClientCanceledRequiresTheCallerToCancel covers the shared classification: only a cancellation of the caller's
// own context, surfacing as that cancellation, counts as the client going away.
func TestClientCanceledRequiresTheCallerToCancel(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()

	expired, expire := context.WithDeadline(context.Background(), time.Unix(0, 0))
	defer expire()

	wrapped := fmt.Errorf("post primary: %w", context.Canceled)

	tests := []struct {
		name string
		ctx  context.Context
		err  error
		want bool
	}{
		{name: "wrapped cancel", ctx: canceled, err: wrapped, want: true},
		{name: "grpc canceled status", ctx: canceled, err: status.Error(grpccodes.Canceled, "canceled"), want: true},
		{name: "other error after cancel", ctx: canceled, err: errors.New("connection refused"), want: false},
		{name: "cancel while caller connected", ctx: context.Background(), err: wrapped, want: false},
		{name: "deadline", ctx: expired, err: context.DeadlineExceeded, want: false},
		{name: "no error", ctx: canceled, want: false},
		{name: "no context", err: wrapped, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ClientCanceled(tt.ctx, tt.err); got != tt.want {
				t.Fatalf("ClientCanceled() = %v, want %v", got, tt.want)
			}
		})
	}
}
