package backend

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"doppelgaenger/internal/observability"
)

// TestSettleCanceledCountsCallerCancels covers the backend metric of a call its caller cancelled: canceled without
// error. Any other failure, also a cancellation while the caller is connected, stays an error.
func TestSettleCanceledCountsCallerCancels(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()

	cancelErr := fmt.Errorf("post backend: %w", context.Canceled)
	refused := errors.New("connection refused")

	tests := []struct {
		name       string
		ctx        context.Context
		err        error
		wantResult string
		wantErr    error
	}{
		{name: "caller canceled", ctx: canceled, err: cancelErr, wantResult: observability.ResultCanceled},
		{name: "caller connected", ctx: context.Background(), err: cancelErr, wantResult: observability.ResultError, wantErr: cancelErr},
		{name: "backend failure", ctx: canceled, err: refused, wantResult: observability.ResultError, wantErr: refused},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			observation := backendObservation{err: tt.err, result: observability.ResultError, status: observability.StatusError}
			observation.settleCanceled(tt.ctx)

			if observation.result != tt.wantResult || !errors.Is(observation.err, tt.wantErr) {
				t.Fatalf("observation = %q, %v; want %q, %v", observation.result, observation.err, tt.wantResult, tt.wantErr)
			}
		})
	}
}
