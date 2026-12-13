package grpcproxy

import (
	"context"
	"log/slog"
	"math/rand"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	"doppelgaenger/internal/config"
	"doppelgaenger/internal/observability"
	"doppelgaenger/internal/ratelimit"
)

// Handler forwards unknown gRPC services to the selected primary target.
type Handler struct {
	cfg             config.Config
	resolver        *Resolver
	pools           *TargetPools
	logger          *slog.Logger
	shadowLimiter   ratelimit.Limiter
	observability   *observability.Observability
	callOptions     []grpc.CallOption
	primaryBearer   BearerTokenSource
	callerHTTP      *http.Client
	callerHTTPError error
	callerAuth      callerAuthRuntime
	requestID       atomic.Uint64
	// forceStopping is set right before the server cancels every stream on a forced stop.
	forceStopping atomic.Bool
	randMu        sync.Mutex
	rng           *rand.Rand
}

// NewHandler constructs the generic gRPC unknown-service handler.
func NewHandler(
	cfg config.Config,
	resolver *Resolver,
	pools *TargetPools,
	logger *slog.Logger,
	shadowLimiter ratelimit.Limiter,
	obs *observability.Observability,
) *Handler {
	var callerHTTP *http.Client

	var callerHTTPError error
	if cfg.GRPCCallerAuth.Mode == callerIntrospectionMode {
		callerHTTP, callerHTTPError = newCallerHTTPClient(cfg.GRPCCallerAuth)
	}

	return &Handler{
		callerHTTP:      callerHTTP,
		callerHTTPError: callerHTTPError,
		cfg:             cfg,
		resolver:        resolver,
		pools:           pools,
		logger:          logger,
		shadowLimiter:   shadowLimiter,
		observability:   obs,
		callOptions:     defaultCallOptions(cfg),
		primaryBearer:   newBearerTokenSource(cfg, logger),
		rng:             rand.New(rand.NewSource(time.Now().UnixNano())),
	}
}

// Handle is used as grpc.UnknownServiceHandler and receives every unregistered RPC.
func (h *Handler) Handle(_ any, stream grpc.ServerStream) error {
	fullMethod, ok := grpc.MethodFromServerStream(stream)
	if !ok {
		return status.Error(codes.Internal, "gRPC full method is unavailable")
	}

	rpcCtx, requestCtx, finishObservation := h.prepareRPCContext(stream, fullMethod)
	defer finishObservation()

	if err := h.authenticateCaller(requestCtx, fullMethod); err != nil {
		return h.rejectCaller(rpcCtx, err)
	}

	wrappedStream := wrappedServerStream{ServerStream: stream, ctx: requestCtx, requestProtobuf: rpcCtx.requestProtobuf, responseProtobuf: rpcCtx.responseProtobuf}

	decision, err := h.resolveDecision(fullMethod, rpcCtx)
	if err != nil {
		return err
	}

	target, selection := h.pickPrimaryTarget(wrappedStream.Context(), fullMethod, decision)
	if target == nil {
		return missingPrimaryTargetError(rpcCtx)
	}

	primaryMetadata, err := h.primaryMetadata(wrappedStream.Context(), decision)
	if err != nil {
		return h.primaryMetadataError(rpcCtx, err)
	}

	shadowDecision, shadow := h.prepareShadow(wrappedStream.Context(), fullMethod, decision, rpcCtx)
	primaryCtx, primarySpan := h.startBackendSpan(wrappedStream.Context(), "primary", fullMethod, target)

	upstreamCtx, cancel := context.WithCancel(outgoingContext(primaryCtx, primaryMetadata, h.observability))
	defer cancel()

	opened := h.openPrimaryStream(upstreamCtx, primarySpan, rpcCtx, selection, fullMethod)
	defer opened.release()

	if opened.target != nil {
		target = opened.target
	}

	if opened.err != nil {
		return h.handlePrimaryStreamCreateError(wrappedStream.Context(), primaryCtx, primarySpan, fullMethod, rpcCtx, decision, target, shadowDecision, shadow, opened)
	}

	primaryResult, primaryErr := forwardPrimaryStream(wrappedStream, opened.stream, cancel, shadow)

	// The Primary exchange is over. Free its in-flight slot now so that the
	// Shadow wait below does not count as load on the Primary target.
	opened.release()

	primaryResult.applyFailoverStats(opened)
	h.finishRPCResult(wrappedStream.Context(), primaryCtx, primarySpan, fullMethod, rpcCtx, decision, target, shadowDecision, shadow, primaryResult, primaryErr)

	return primaryErr
}

func (h *Handler) prepareRPCContext(stream grpc.ServerStream, fullMethod string) (*grpcRPCContext, context.Context, func()) {
	rpcCtx := h.newRPCContext(stream.Context(), h.requestID.Add(1), fullMethod, time.Now())
	requestCtx, traceID, finishObservation := h.startGRPCObservation(stream.Context(), rpcCtx)
	rpcCtx.traceID = traceID

	return rpcCtx, requestCtx, finishObservation
}

func (h *Handler) primaryMetadata(ctx context.Context, decision Decision) (map[string]string, error) {
	metadataOverlay := cloneStringMap(decision.PrimaryMetadata)
	if h == nil || h.primaryBearer == nil {
		return metadataOverlay, nil
	}

	authorization, err := h.primaryBearer.Authorization(ctx)
	if err != nil {
		return nil, err
	}

	if metadataOverlay == nil {
		metadataOverlay = map[string]string{}
	}

	metadataOverlay[bearerAuthHeader] = authorization

	return metadataOverlay, nil
}

func (h *Handler) primaryMetadataError(rpcCtx *grpcRPCContext, err error) error {
	result := status.Error(codes.Unavailable, "primary bearer token unavailable")
	rpcCtx.outcome = observability.OutcomeError
	rpcCtx.spanErr = err
	rpcCtx.primaryStatus = codes.Unavailable

	if h != nil && h.logger != nil {
		h.logger.Warn("primary bearer token unavailable", "error", err)
	}

	return result
}

func (h *Handler) resolveDecision(fullMethod string, rpcCtx *grpcRPCContext) (Decision, error) {
	decision, err := h.resolve(fullMethod)
	if err == nil {
		return decision, nil
	}

	rpcCtx.outcome = observability.OutcomeBadRequest
	rpcCtx.spanErr = err
	rpcCtx.primaryStatus = codes.Unimplemented

	if _, ok := status.FromError(err); ok {
		return Decision{}, err
	}

	return Decision{}, status.Errorf(codes.Unimplemented, "unsupported gRPC method: %v", err)
}

func missingPrimaryTargetError(rpcCtx *grpcRPCContext) error {
	err := status.Error(codes.Unavailable, "no primary gRPC target available")
	rpcCtx.outcome = observability.OutcomeError
	rpcCtx.spanErr = err
	rpcCtx.primaryStatus = codes.Unavailable

	return err
}

func (h *Handler) prepareShadow(
	ctx context.Context,
	fullMethod string,
	decision Decision,
	rpcCtx *grpcRPCContext,
) (grpcShadowPolicyDecision, *shadowForwarder) {
	shadowDecision := h.shouldShadow(ctx, decision)
	shadowTarget, shadowSelection := h.pickShadowTarget(ctx, fullMethod, decision, shadowDecision)
	rpcCtx.shadowEnabled = shadowDecision.doShadow
	rpcCtx.shadowStarted = shadowTarget != nil && shadowTarget.Conn != nil

	return shadowDecision, h.startShadow(ctx, fullMethod, decision, shadowDecision, shadowTarget, shadowSelection, rpcCtx.reqID)
}

func (h *Handler) handlePrimaryStreamCreateError(
	streamCtx context.Context,
	primaryCtx context.Context,
	primarySpan trace.Span,
	fullMethod string,
	rpcCtx *grpcRPCContext,
	decision Decision,
	target *Target,
	shadowDecision grpcShadowPolicyDecision,
	shadow *shadowForwarder,
	opened openedStream,
) error {
	shadow.Close()

	primaryErr := primaryStreamError("create primary stream", opened.err)
	primaryResult := grpcStreamResult{MessageHash: emptyMessageHash()}
	primaryResult.setError(primaryErr)
	primaryResult.applyFailoverStats(opened)

	h.finishRPCResult(streamCtx, primaryCtx, primarySpan, fullMethod, rpcCtx, decision, target, shadowDecision, shadow, primaryResult, primaryErr)

	return primaryErr
}

func (h *Handler) finishRPCResult(
	streamCtx context.Context,
	primaryCtx context.Context,
	primarySpan trace.Span,
	fullMethod string,
	rpcCtx *grpcRPCContext,
	decision Decision,
	target *Target,
	shadowDecision grpcShadowPolicyDecision,
	shadow *shadowForwarder,
	primaryResult grpcStreamResult,
	primaryErr error,
) {
	// Classify before waiting for the shadow: a caller that gives up during that wait must not hide a primary failure.
	rpcCtx.outcome = h.ingressOutcome(streamCtx, primaryErr)

	shadowResult := shadow.Wait(h.cfg.GRPCShadowTimeout)
	compareResult := h.compareRPCResult(decision, shadowDecision, primaryResult, shadowResult)
	h.finishBackendObservation(primaryCtx, primarySpan, "primary", fullMethod, primaryResult, primaryErr, rpcCtx.outcome == observability.OutcomeClientCanceled)
	h.finishShadowObservation(streamCtx, fullMethod, shadowResult)
	h.finishComparisonObservation(streamCtx, compareResult)

	rpcCtx.spanErr = primaryErr
	rpcCtx.primaryStatus = primaryResult.StatusCode
	rpcCtx.shadowStarted = shadowResult.Started
	h.logRPCResult(rpcCtx, fullMethod, decision, target, shadowDecision, primaryResult, shadowResult, compareResult)
}

func (h *Handler) resolve(fullMethod string) (Decision, error) {
	if h == nil || h.resolver == nil {
		return Decision{}, status.Error(codes.Internal, "gRPC resolver not configured")
	}

	return h.resolver.Resolve(fullMethod)
}

func (h *Handler) pickPrimaryTarget(ctx context.Context, fullMethod string, decision Decision) (*Target, targetSelection) {
	if h == nil || h.pools == nil || h.pools.Primary == nil {
		return nil, targetSelection{index: -1}
	}

	return h.pools.Primary.selectTarget(requestInfo(ctx, fullMethod, decision))
}

func requestInfo(ctx context.Context, fullMethod string, decision Decision) RequestInfo {
	info := RequestInfo{
		FullMethod: fullMethod,
		Service:    decision.Service,
		Method:     decision.Method,
	}

	if peerInfo, ok := peer.FromContext(ctx); ok && peerInfo.Addr != nil {
		info.PeerAddr = peerInfo.Addr.String()
		info.PeerIP = parsePeerIP(info.PeerAddr)
	}

	return info
}

func genericStreamDesc() *grpc.StreamDesc {
	return &grpc.StreamDesc{
		ServerStreams: true,
		ClientStreams: true,
	}
}

type grpcShadowPolicyDecision struct {
	doShadow   bool
	forced     bool
	skipReason string
}

func (h *Handler) shouldShadow(ctx context.Context, decision Decision) grpcShadowPolicyDecision {
	forcedShadow := h.forcedShadow(ctx)

	// An empty pool disables shadowing before policy evaluation or stream creation.
	if h.pools == nil || h.pools.Shadow == nil || len(h.pools.Shadow.targets) == 0 {
		return grpcShadowPolicyDecision{forced: forcedShadow, skipReason: shadowSkipReasonNoTargets}
	}

	if decision.ShadowMode == ShadowModeNever {
		reason := decision.ShadowSkipReason
		if reason == "" {
			reason = SkipReasonGRPCRule
		}

		return grpcShadowPolicyDecision{forced: forcedShadow, skipReason: reason}
	}

	doShadow := false

	switch decision.ShadowMode {
	case ShadowModeAlways:
		doShadow = true
	default:
		doShadow = forcedShadow || h.sampleShadow()
	}

	if doShadow && !forcedShadow && h.shadowLimiter != nil && !h.shadowLimiter.Allow() {
		return grpcShadowPolicyDecision{forced: forcedShadow, skipReason: shadowSkipReasonRateLimited}
	}

	return grpcShadowPolicyDecision{doShadow: doShadow, forced: forcedShadow}
}

func (h *Handler) forcedShadow(ctx context.Context) bool {
	if h == nil || h.cfg.GRPCShadowForceMetadata == "" {
		return false
	}

	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return false
	}

	for _, value := range md.Get(h.cfg.GRPCShadowForceMetadata) {
		if value != "" {
			return true
		}
	}

	return false
}

func (h *Handler) sampleShadow() bool {
	if h == nil {
		return false
	}

	if h.cfg.ShadowSamplePercent >= 100 {
		return true
	}

	if h.cfg.ShadowSamplePercent <= 0 {
		return false
	}

	return h.randIntn(100) < h.cfg.ShadowSamplePercent
}

func (h *Handler) randIntn(n int) int {
	h.randMu.Lock()
	defer h.randMu.Unlock()

	if h.rng == nil {
		h.rng = rand.New(rand.NewSource(time.Now().UnixNano()))
	}

	return h.rng.Intn(n)
}

func (h *Handler) pickShadowTarget(ctx context.Context, fullMethod string, decision Decision, shadow grpcShadowPolicyDecision) (*Target, targetSelection) {
	if !shadow.doShadow || h == nil || h.pools == nil || h.pools.Shadow == nil {
		return nil, targetSelection{index: -1}
	}

	return h.pools.Shadow.selectTarget(requestInfo(ctx, fullMethod, decision))
}

func (h *Handler) startShadow(
	ctx context.Context,
	fullMethod string,
	decision Decision,
	shadow grpcShadowPolicyDecision,
	target *Target,
	selection targetSelection,
	reqID uint64,
) *shadowForwarder {
	if !shadow.doShadow {
		return newCompletedShadowForwarder(grpcStreamResult{SkipReason: shadow.skipReason})
	}

	pool := h.pools.Shadow
	if target == nil || (target.Conn == nil && !pool.failoverEngaged()) {
		return newCompletedShadowForwarder(grpcStreamResult{
			SkipReason: shadowSkipReasonTargetUnavailable,
			Err:        shadowSkipReasonTargetUnavailable,
		})
	}

	return newShadowForwarder(ctx, target, h.shadowStreamOpener(pool, selection, fullMethod, reqID), fullMethod, decision.ShadowMetadata, h.cfg, h.callOptions, h.observability)
}
