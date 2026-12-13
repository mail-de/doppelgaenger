package grpcproxy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"go.opentelemetry.io/otel/attribute"
	otelcodes "go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	"doppelgaenger/internal/logging"
	"doppelgaenger/internal/observability"
)

// callerAuthCauseAttribute records the bounded caller authentication failure class on server spans.
const callerAuthCauseAttribute = "doppelgaenger.caller_auth.cause"

type grpcRPCContext struct {
	requestFields    slog.Attr
	requestProtobuf  *logging.ProtobufCapture
	responseProtobuf *logging.ProtobufCapture
	reqID            uint64
	traceID          string
	remote           string
	fullMethod       string
	started          time.Time
	outcome          string
	spanErr          error
	primaryStatus    codes.Code
	// callerAuthCause is the bounded caller authentication failure class, if any.
	callerAuthCause string
	shadowEnabled   bool
	shadowStarted   bool
}

type wrappedServerStream struct {
	grpc.ServerStream
	ctx              context.Context
	requestProtobuf  *logging.ProtobufCapture
	responseProtobuf *logging.ProtobufCapture
}

func (s wrappedServerStream) Context() context.Context {
	return s.ctx
}

func (h *Handler) newRPCContext(ctx context.Context, reqID uint64, fullMethod string, started time.Time) *grpcRPCContext {
	incoming, _ := metadata.FromIncomingContext(ctx)
	rule := h.cfg.LogFields.ProtobufRule(fullMethod)
	rpcCtx := &grpcRPCContext{
		requestProtobuf:  logging.NewProtobufCapture("request_protobuf", rule.Request),
		responseProtobuf: logging.NewProtobufCapture("primary_response_protobuf", rule.Response),
		requestFields:    logging.SelectedFields("request_metadata", h.cfg.LogFields.RequestMetadata, incoming.Get),
		reqID:            reqID,
		fullMethod:       fullMethod,
		started:          started,
		outcome:          observability.OutcomeOK,
		primaryStatus:    codes.OK,
	}

	if peerInfo, ok := peer.FromContext(ctx); ok && peerInfo.Addr != nil {
		rpcCtx.remote = peerInfo.Addr.String()
	}

	return rpcCtx
}

func (h *Handler) startGRPCObservation(ctx context.Context, rpcCtx *grpcRPCContext) (context.Context, string, func()) {
	if ctx == nil {
		ctx = context.Background()
	}

	if h == nil || h.observability == nil {
		return ctx, "", func() {}
	}

	incoming, _ := metadata.FromIncomingContext(ctx)
	requestCtx := h.observability.ExtractGRPCContext(ctx, incoming)
	requestCtx, span := h.observability.StartSpanWithKind(requestCtx,
		fmt.Sprintf("gRPC %s", rpcCtx.fullMethod),
		trace.SpanKindServer,
		attribute.String(observability.LabelProtocol, ProtocolName),
		attribute.String(observability.LabelMethod, rpcCtx.fullMethod),
		attribute.String("rpc.system", "grpc"),
		attribute.String("rpc.method", rpcCtx.fullMethod),
		attribute.String("client.address", rpcCtx.remote),
		attribute.Int64("doppelgaenger.request_id", int64(rpcCtx.reqID)),
	)
	traceID := observability.TraceIDFromContext(requestCtx)

	finish := func() {
		span.SetAttributes(
			attribute.String("rpc.grpc.status_code", rpcCtx.primaryStatus.String()),
			attribute.String(observability.LabelOutcome, rpcCtx.outcome),
			attribute.String(observability.LabelShadow, observability.BoolLabel(rpcCtx.shadowEnabled)),
			attribute.String(observability.LabelShadowStarted, observability.BoolLabel(rpcCtx.shadowStarted)),
		)

		if rpcCtx.callerAuthCause != "" {
			span.SetAttributes(attribute.String(callerAuthCauseAttribute, rpcCtx.callerAuthCause))
		}

		failure, recordedErr := grpcIngressSpanResult(rpcCtx)
		if failure != "" {
			span.SetStatus(otelcodes.Error, failure)
		}

		h.observability.ObserveIngressRequest(
			requestCtx,
			ProtocolName,
			rpcCtx.fullMethod,
			rpcCtx.outcome,
			observability.BoolLabel(rpcCtx.shadowEnabled),
			observability.BoolLabel(rpcCtx.shadowStarted),
			time.Since(rpcCtx.started),
		)
		h.observability.EndSpan(span, recordedErr)
	}

	return requestCtx, traceID, finish
}

// grpcIngressSpanResult returns the error status description of the ingress span ("" for none) and the error it
// records. An RPC its caller cancelled is no server-side failure, so its span ends without either.
func grpcIngressSpanResult(rpcCtx *grpcRPCContext) (string, error) {
	switch {
	case rpcCtx.outcome == observability.OutcomeClientCanceled:
		return "", nil
	case rpcCtx.spanErr != nil:
		return rpcCtx.spanErr.Error(), rpcCtx.spanErr
	case rpcCtx.primaryStatus != codes.OK:
		return rpcCtx.primaryStatus.String(), nil
	default:
		return "", nil
	}
}

func (h *Handler) startBackendSpan(ctx context.Context, targetLabel string, fullMethod string, target *Target) (context.Context, trace.Span) {
	if ctx == nil {
		ctx = context.Background()
	}

	if h == nil || h.observability == nil {
		return ctx, nil
	}

	address := ""
	if target != nil {
		address = target.Address
	}

	return h.observability.StartSpanWithKind(ctx,
		fmt.Sprintf("gRPC %s %s", targetLabel, fullMethod),
		trace.SpanKindClient,
		attribute.String(observability.LabelProtocol, ProtocolName),
		attribute.String(observability.LabelTarget, targetLabel),
		attribute.String(observability.LabelMethod, fullMethod),
		attribute.String("rpc.system", "grpc"),
		attribute.String("rpc.method", fullMethod),
		attribute.String("server.address", address),
	)
}

// finishBackendObservation records the metric and span of a backend call; clientCanceled is the ingress decision
// that the caller cancelled the RPC, so both views classify the call once and alike.
func (h *Handler) finishBackendObservation(
	ctx context.Context,
	span trace.Span,
	targetLabel string,
	fullMethod string,
	result grpcStreamResult,
	err error,
	clientCanceled bool,
) {
	if h == nil || h.observability == nil {
		return
	}

	statusLabel := grpcStatusLabel(result.StatusCode)
	resultLabel, spanErr := grpcBackendCallResult(clientCanceled, result, err)

	if span != nil {
		span.SetAttributes(
			attribute.String("rpc.grpc.status_code", statusLabel),
			attribute.String(observability.LabelStatus, statusLabel),
			attribute.String(observability.LabelResult, resultLabel),
		)

		if !clientCanceled && (spanErr != nil || result.StatusCode != codes.OK) {
			description := statusLabel
			if spanErr != nil {
				description = spanErr.Error()
			}

			span.SetStatus(otelcodes.Error, description)
		}
	}

	h.observability.ObserveBackendRequest(ctx, ProtocolName, targetLabel, fullMethod, statusLabel, resultLabel, result.Duration)
	h.observability.EndSpan(span, spanErr)
}

// grpcBackendCallResult returns the metric result label of a backend call and the error its span records. A call
// its caller cancelled is no backend failure: it is labelled canceled and records no error.
func grpcBackendCallResult(clientCanceled bool, result grpcStreamResult, err error) (string, error) {
	if clientCanceled {
		return observability.ResultCanceled, nil
	}

	spanErr := err
	if spanErr == nil && result.Err != "" {
		spanErr = errors.New(result.Err)
	}

	return grpcBackendMetricResult(result, err), spanErr
}

func (h *Handler) finishShadowObservation(ctx context.Context, fullMethod string, result grpcStreamResult) {
	if h == nil || h.observability == nil || !result.Started {
		return
	}

	h.observability.ObserveBackendRequest(
		ctx,
		ProtocolName,
		"shadow",
		fullMethod,
		grpcStatusLabel(result.StatusCode),
		grpcBackendMetricResult(result, nil),
		result.Duration,
	)
}

func (h *Handler) finishComparisonObservation(ctx context.Context, result grpcCompareResult) {
	if h == nil || h.observability == nil {
		return
	}

	h.observability.ObserveComparison(ctx, ProtocolName, grpcComparisonMetricResult(result))
}

// ingressOutcome classifies how an RPC ended for the ingress metric; ctx is the caller's stream context. A forced
// stop cancels every stream on the server side, so a cancellation then is not counted as the caller's.
func (h *Handler) ingressOutcome(ctx context.Context, err error) string {
	return grpcIngressOutcome(err, observability.ClientCanceled(ctx, err) && !h.forceStopping.Load())
}

// grpcIngressOutcome maps the primary error of an RPC to its ingress outcome. A caller that cancelled the RPC is
// client_canceled, not a primary error.
func grpcIngressOutcome(err error, clientCanceled bool) string {
	if err == nil {
		return observability.OutcomeOK
	}

	if clientCanceled {
		return observability.OutcomeClientCanceled
	}

	if status.Code(err) == codes.DeadlineExceeded {
		return observability.OutcomeTimeout
	}

	if _, ok := status.FromError(err); ok {
		return observability.OutcomePrimaryError
	}

	return observability.OutcomeError
}

func grpcStatusLabel(code codes.Code) string {
	return code.String()
}

func grpcBackendMetricResult(result grpcStreamResult, err error) string {
	switch result.SkipReason {
	case shadowSkipReasonQueueFull:
		return observability.ResultQueueFull
	case shadowSkipReasonTimeout:
		return observability.ResultTimeout
	}

	if err != nil || result.Err != "" {
		if result.StatusCode != codes.OK && result.Complete {
			return observability.ResultStatusCode
		}

		return observability.ResultError
	}

	if result.StatusCode != codes.OK {
		return observability.ResultStatusCode
	}

	return observability.ResultOK
}

func grpcComparisonMetricResult(result grpcCompareResult) string {
	switch result.Outcome {
	case grpcCompareOutcomeSame:
		return observability.ResultSame
	case grpcCompareOutcomeDiff:
		return observability.ResultDiff
	case grpcCompareOutcomeError:
		return observability.ResultError
	case grpcCompareOutcomeSkipped:
		return observability.ResultSkipped
	default:
		return observability.ResultError
	}
}

func (s wrappedServerStream) RecvMsg(m any) error {
	err := s.ServerStream.RecvMsg(m)
	if err == nil {
		if msg, ok := m.(*rawMessage); ok {
			s.requestProtobuf.Observe(*msg)
		}
	}

	return err
}

func (s wrappedServerStream) SendMsg(m any) error {
	if msg, ok := m.(rawMessage); ok {
		s.responseProtobuf.Observe(msg)
	}

	return s.ServerStream.SendMsg(m)
}
