package auth

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	log "github.com/sirupsen/logrus"
)

// ClaudeFallbackSupported excludes routing owned by Home or a scheduler plugin.
func (m *Manager) ClaudeFallbackSupported() bool {
	return m != nil && !m.HomeEnabled() && !m.hasPluginScheduler()
}

// providerFallback is the fallback resolved for one request: the provider whose
// failed primary round triggers it, the target (codex or api), the mode (auto or
// always; always only for target codex), and the model of the fallback leg.
type providerFallback struct {
	provider string
	target   string
	mode     string
	model    string
}

// providerFallbackFor resolves the fallback of the request's routing profile for
// the first listed provider that has one, claude before codex. A pinned request
// and a fallback leg never fall back, so fallbacks do not chain. A request that
// execution keeps on Antigravity (antigravityBoundRequest) counts as pinned, and
// so does one the primary leg has already tied to its credentials
// (ruledOutByPrimaryLeg). A disabled provider has no fallback, and a profile that
// disables Codex gets no Claude -> Codex fallback.
func (m *Manager) providerFallbackFor(ctx context.Context, providers []string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) providerFallback {
	if !m.ClaudeFallbackSupported() || pinnedAuthIDFromMetadata(opts.Metadata) != "" || routingFallbackLeg(ctx) {
		return providerFallback{}
	}
	profile := routingProfileFromContext(ctx)
	if profile == nil {
		return providerFallback{}
	}
	normalized := m.normalizeProviders(providers)
	if antigravityBoundRequest(ctx, normalized, req, opts) {
		return providerFallback{}
	}
	eligibility := authSelectionEligibilityForRequest(ctx, opts)
	for _, provider := range []string{"claude", "codex"} {
		policy := profile.providers.Codex
		if provider == "claude" {
			policy = profile.providers.Claude
		}
		// The entry gate already drops a disabled provider from executed requests;
		// HasAlternativeTargetForModel passes the unfiltered list.
		if !containsProvider(normalized, provider) || policy.Disabled {
			continue
		}
		var fallback providerFallback
		switch policy.Fallback.Target {
		case config.ProviderFallbackCodex:
			// A disabled Codex keeps the Claude fallback settings but never runs
			// the leg; the leg calls the inner execute and skips the entry gate.
			if provider == "claude" && !profile.providers.Codex.Disabled {
				fallback = codexFallbackFor(policy.Fallback, eligibility, req, opts)
			}
		case config.ProviderFallbackAPI:
			// The API leg replaces the provider policy, so a request with its own
			// credential constraints keeps them and does not fall back.
			if eligibility.requiredKind == "" && eligibility.credentialPolicy == "" && policy.Mode != config.ProviderModeAPI && policy.APICredential != "" {
				fallback = providerFallback{target: config.ProviderFallbackAPI, mode: "auto", model: req.Model}
			}
		}
		if fallback.target != "" {
			fallback.provider = provider
			if ruledOutByPrimaryLeg(ctx, fallback) {
				return providerFallback{}
			}
			return fallback
		}
	}
	return providerFallback{}
}

// legProvider is the provider the fallback leg runs on.
func (f providerFallback) legProvider() string {
	if f.target == config.ProviderFallbackCodex {
		return "codex"
	}
	return f.provider
}

// antigravityBoundRequest reports whether execution keeps the request on
// Antigravity whatever happens in the primary leg, which it does only while
// antigravity is listed: a prompt-cache keepalive, which selection refuses
// without a live binding rather than run it elsewhere (unboundKeepaliveError),
// and an Antigravity continuationToken, which execution pins to its issuing
// credential (withAntigravityContinuationAuth). A token count is neither a
// keepalive nor pinned to a continuation, so it is never bound here; once it
// tried an Antigravity credential, the shared tracker holds it
// (ruledOutByPrimaryLeg).
func antigravityBoundRequest(ctx context.Context, providers []string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) bool {
	if !hasAntigravityProvider(providers) || isCountRequest(ctx) {
		return false
	}
	for _, payload := range [][]byte{req.Payload, opts.OriginalRequest} {
		if cliproxysession.IsAntigravityPromptCacheKeepalivePayload(payload) ||
			cliproxysession.ExtractAntigravityContinuationTokenFromRequest(payload) != "" {
			return true
		}
	}
	return false
}

// ruledOutByPrimaryLeg reports whether what the primary leg did so far rules the
// fallback out: execution tied the request to one credential (recordCredentialPin),
// or upstream's Antigravity credential tracker, which both legs share, would
// refuse a credential of the leg's provider, because an Antigravity credential
// was tried with credential-bound or signed request material. The tracker check
// is the one every attempt runs, made read-only for a credential of the leg's
// provider. After the primary leg ran, a session an Antigravity cross-account
// binding holds rules the fallback out too (sessionCrossAccountPinned); that check
// reads the bindings the leg's results left, so it runs only after the leg.
func ruledOutByPrimaryLeg(ctx context.Context, fallback providerFallback) bool {
	if credentialPinned(ctx) {
		return true
	}
	legProvider := fallback.legProvider()
	return verifyAntigravityRequestCredential(ctx, legProvider, &Auth{Provider: legProvider}, false) != nil
}

// withContinuationOwner pins the request to the credential of a listed provider
// that owns its continuation, as the primary leg does (withContinuationAuth). A
// fallback in mode always skips the primary leg, so the wrapper resolves the owner
// itself, once, and hands the pin to the primary leg, which then keeps it. Only the
// pin is carried over; the primary leg enriches the request again.
func (m *Manager) withContinuationOwner(ctx context.Context, providers []string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Options, bool, error) {
	enrichedReq, enrichedOpts := cliproxysession.Enrich(req, opts)
	ownerOpts, errOwner := m.withContinuationAuth(ctx, m.normalizeProviders(providers), enrichedReq, enrichedOpts)
	if errOwner != nil {
		return opts, false, errOwner
	}
	owner := pinnedAuthIDFromMetadata(ownerOpts.Metadata)
	if owner == "" {
		return opts, false, nil
	}
	opts.Metadata = cloneRequestMetadata(opts.Metadata)
	opts.Metadata[cliproxyexecutor.PinnedAuthMetadataKey] = owner
	return opts, true, nil
}

// credentialPinKey carries the record of a credential pin that the primary leg
// sets after the fallback wrapper has resolved the fallback.
type credentialPinKey struct{}

func withCredentialPinRecord(ctx context.Context) context.Context {
	return context.WithValue(ctx, credentialPinKey{}, new(atomic.Bool))
}

// recordCredentialPin notes that execution tied the request to one credential,
// which no other credential may serve instead: the owner of its continuation
// (withContinuationAuth).
func recordCredentialPin(ctx context.Context) {
	if ctx == nil {
		return
	}
	if pinned, ok := ctx.Value(credentialPinKey{}).(*atomic.Bool); ok {
		pinned.Store(true)
	}
}

func credentialPinned(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	pinned, ok := ctx.Value(credentialPinKey{}).(*atomic.Bool)
	return ok && pinned.Load()
}

// isCountRequest reports whether ctx belongs to a token count (ExecuteCount).
func isCountRequest(ctx context.Context) bool {
	return ctx != nil && ctx.Value(countRequestContextKey{}) == true
}

// codexFallbackFor resolves the Claude -> Codex fallback: the mapped Codex model
// with the requested reasoning suffix preserved, for OAuth-compatible requests.
func codexFallbackFor(fallback config.ProviderFallbackConfig, eligibility authSelectionEligibility, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) providerFallback {
	if eligibility.requiredKind != "" && eligibility.requiredKind != AuthKindOAuth {
		return providerFallback{}
	}
	mode := fallback.Mode
	if mode == "" {
		mode = "auto"
	}
	if mode != "auto" && mode != "always" {
		return providerFallback{}
	}
	source := authSelectionModelFromOptions(opts, req.Model)
	target := fallback.MappingTarget(thinking.ParseSuffix(source).ModelName)
	if strings.TrimSpace(target) == "" {
		return providerFallback{}
	}
	return providerFallback{target: config.ProviderFallbackCodex, mode: mode, model: preserveRequestedModelSuffix(source, target)}
}

// shouldFallbackProvider reports whether a failed primary round may run the
// fallback leg: auth, quota, timeout, and server failures, missing credentials,
// and transient transport errors; never invalid requests, cancellation, or a
// matched request-stop rule.
func shouldFallbackProvider(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || isRequestTerminatedError(err) || isRequestStopError(err) || isRequestInvalidError(err) {
		return false
	}
	status := statusCodeFromError(err)
	if status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusRequestTimeout || status == http.StatusTooManyRequests || status >= 500 {
		return true
	}
	var authErr *Error
	if errors.As(err, &authErr) && authErr != nil {
		switch authErr.Code {
		case "auth_not_found", "auth_unavailable":
			return true
		}
	}
	return isTransientTransportError(err)
}

// A completed credential round already tried the available primary pool (up to
// max-retry-credentials). Prefer the fallback, of either target, to sleeping for
// a primary cooldown, unless the round left the session held by an Antigravity
// cross-account binding, which the fallback may not serve either.
func (m *Manager) hasProviderFallbackAfterError(ctx context.Context, providers []string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, err error) bool {
	fallback := m.providerFallbackFor(ctx, providers, req, opts)
	return fallback.mode == "auto" && fallback.target != "" && shouldFallbackProvider(err) && !m.sessionCrossAccountPinned(ctx, providers, req, opts)
}

// apiFallbackProfile derives the profile of the API fallback leg: provider in
// mode api with its api-credential, session affinity off so the leg neither reads
// nor writes session bindings, and every fallback off.
func (p *routingProfile) apiFallbackProfile(provider string) *routingProfile {
	derived := *p
	derived.providers = p.providers.Clone()
	derived.providers.Claude.Fallback = config.ProviderFallbackConfig{Target: config.ProviderFallbackOff}
	derived.providers.Codex.Fallback = config.ProviderFallbackConfig{Target: config.ProviderFallbackOff}
	if provider == "claude" {
		derived.providers.Claude.Mode = config.ProviderModeAPI
	} else {
		derived.providers.Codex.Mode = config.ProviderModeAPI
	}
	derived.sticky = false
	derived.providerPolicy = true
	return &derived
}

// filterDisabledProviders drops the providers the request's routing profile
// disables and keeps the others in place. It refuses the request when every
// listed provider is disabled (naming the first disabled one), when the request
// is pinned to an auth of a disabled provider, since pinned requests skip the
// selection filter, or when a disabled Claude owns the Claude Thread the request
// continues and Claude was dropped from the list or "auto" was resolved away
// from it, since another provider would run it without the conversation
// history. Without a profile or a provider policy (Home, a scheduler plugin)
// nothing is dropped.
func (m *Manager) filterDisabledProviders(ctx context.Context, providers []string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) ([]string, error) {
	profile := routingProfileFromContext(ctx)
	if profile == nil || !profile.providerPolicy {
		return providers, nil
	}
	disabled := func(provider string) bool {
		policy, ok := profile.providerMode(provider)
		return ok && policy.Disabled
	}
	// The handler resolves "auto" to a model of an enabled provider, so a
	// continuation of a Thread on the disabled Claude may not list claude here.
	checkClaudeThread := disabled("claude") && (requestedAutoModel(opts) || slices.ContainsFunc(providers, func(provider string) bool {
		return strings.EqualFold(strings.TrimSpace(provider), "claude")
	}))
	if i := slices.IndexFunc(providers, disabled); i >= 0 {
		firstDisabled := providers[i]
		providers = slices.DeleteFunc(slices.Clone(providers), disabled)
		if len(providers) == 0 {
			return nil, refuseDisabledProvider(ctx, profile, firstDisabled)
		}
	}
	if checkClaudeThread {
		// execute resolves the Thread owner only while claude is listed, so look
		// it up here before the remaining providers run the request.
		_, ownedThread, errThread := withClaudeThreadAuth(ctx, []string{"claude"}, req, opts)
		if errThread != nil {
			return nil, errThread
		}
		if ownedThread {
			return nil, refuseDisabledProvider(ctx, profile, "claude")
		}
	}
	if pinnedID := pinnedAuthIDFromMetadata(opts.Metadata); pinnedID != "" {
		m.mu.RLock()
		pinned := m.auths[pinnedID]
		pinnedProvider := ""
		if pinned != nil {
			pinnedProvider = pinned.Provider
		}
		m.mu.RUnlock()
		if pinnedProvider != "" && disabled(pinnedProvider) {
			return nil, refuseDisabledProvider(ctx, profile, pinnedProvider)
		}
	}
	return providers, nil
}

// requestedAutoModel reports whether the client asked for the model "auto" (with
// or without a thinking suffix), which the handler resolves before execution.
func requestedAutoModel(opts cliproxyexecutor.Options) bool {
	requested := stringMetadataValue(opts.Metadata, cliproxyexecutor.RequestedModelMetadataKey)
	return requested != "" && thinking.ParseSuffix(requested).ModelName == "auto"
}

func executeWithProviderFallback[T any](m *Manager, ctx context.Context, providers []string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, execute func(context.Context, []string, cliproxyexecutor.Request, cliproxyexecutor.Options) (T, error)) (T, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	// The disabled-provider gate runs before the fallback decision: its 403 would
	// otherwise count as a fallback trigger.
	providers, errDisabled := m.filterDisabledProviders(ctx, providers, req, opts)
	if errDisabled != nil {
		var zero T
		return zero, errDisabled
	}
	// Both legs share upstream's Antigravity credential tracker, so the fallback
	// leg is held to the replay rules of the credentials the primary leg tried, and
	// the primary leg records a credential pin it sets.
	ctx = withCredentialPinRecord(m.withRequestCredentialTrackingForProviders(ctx, m.normalizeProviders(providers), req, opts))
	fallback := m.providerFallbackFor(ctx, providers, req, opts)
	if fallback.mode == "always" && fallback.target != "" {
		// Mode always skips the primary leg, where a continuation is pinned to its
		// owner. One lookup decides: a continuation with an owner runs on it in the
		// primary leg, which keeps this pin, without a fallback; the lookup's error
		// is the one the primary leg would return.
		pinnedOpts, owned, errOwner := m.withContinuationOwner(ctx, providers, req, opts)
		if errOwner != nil {
			var zero T
			return zero, unwrapRequestStopError(errOwner)
		}
		if owned {
			opts = pinnedOpts
			fallback = providerFallback{}
		}
	}
	var primaryErr error
	if fallback.mode != "always" || fallback.target == "" {
		result, errPrimary := execute(ctx, providers, req, opts)
		// The private paths keep the request-stop marker so a matched stop rule
		// blocks the fallback; strip it once the decision is made.
		shouldFallback := fallback.target != "" && shouldFallbackProvider(errPrimary) && !ruledOutByPrimaryLeg(ctx, fallback) && !m.sessionCrossAccountPinned(ctx, providers, req, opts)
		errPrimary = unwrapRequestStopError(errPrimary)
		if !shouldFallback || (ctx != nil && ctx.Err() != nil) {
			return result, errPrimary
		}
		primaryErr = errPrimary
	}
	if ctx != nil && ctx.Err() != nil {
		var zero T
		return zero, ctx.Err()
	}
	forgetPrimaryLegAttempts(ctx)
	var result T
	var errFallback error
	if fallback.target == config.ProviderFallbackAPI {
		logEntryWithRequestID(ctx).WithFields(log.Fields{
			"provider": fallback.provider, "source_model": req.Model, "fallback_target": fallback.target,
			"primary_status": statusCodeFromError(primaryErr),
		}).Infof("Routing %s request to API key fallback", fallback.provider)
		// The same model runs again on the fallback provider alone, in mode api, so
		// other providers of the request (and their subscriptions) stay out of the
		// leg. The leg calls the inner execute, so it cannot fall back again.
		legCtx := withRoutingFallbackLeg(withRoutingProfile(ctx, routingProfileFromContext(ctx).apiFallbackProfile(fallback.provider)), fallback.target)
		result, errFallback = execute(legCtx, []string{fallback.provider}, req, opts)
	} else {
		logEntryWithRequestID(ctx).WithFields(log.Fields{
			"source_model": req.Model, "fallback_model": fallback.model, "fallback_mode": fallback.mode,
			"fallback_target": fallback.target, "primary_status": statusCodeFromError(primaryErr),
		}).Info("Routing Claude request to Codex fallback")
		opts = ensureRequestedModelMetadata(opts, req.Model)
		delete(opts.Metadata, cliproxyexecutor.AuthSelectionModelMetadataKey)
		req.Model = fallback.model
		// Keep the original payload, client protocol, session, tool history, and
		// requested-model metadata. The Codex executor translates using req.Model.
		// The leg keeps the request's routing profile, so the key's Codex preference and
		// selection apply; its selections are logged under the fallback stage.
		result, errFallback = execute(withRoutingFallbackLeg(withRequiredAuthKind(ctx, AuthKindOAuth), fallback.target), []string{"codex"}, req, opts)
	}
	errFallback = unwrapRequestStopError(errFallback)
	if primaryErr != nil && (isFallbackSelectionError(errFallback) || isAntigravityCredentialReplayError(errFallback)) {
		// The fallback leg had no usable credential, or the shared tracker refused to
		// replay the request on it, so the primary failure (with its status and
		// Retry-After) is the more useful answer for the client.
		var zero T
		return zero, primaryErr
	}
	return result, errFallback
}

// forgetPrimaryLegAttempts clears the credentials the primary leg attempted from the
// tracker both legs share. Only the cross-account check reads them
// (isCrossAccountFailoverAttempt): the fallback leg serves the request on another
// provider or credential class, which is no account switch of the session, so its
// first credential must not count the primary leg's as an earlier account. Otherwise
// its success marks every binding of the session, an Antigravity one of another model
// included, as having switched accounts. The replay state stays shared.
func forgetPrimaryLegAttempts(ctx context.Context) {
	attempts := requestAttemptedAuthsFromContext(ctx)
	if attempts == nil {
		return
	}
	attempts.mu.Lock()
	attempts.ids = make(map[string]struct{})
	attempts.mu.Unlock()
}

// isFallbackSelectionError reports whether a fallback leg failed before reaching an
// upstream because no credential could be selected.
func isFallbackSelectionError(err error) bool {
	if err == nil {
		return false
	}
	var cooldownErr *modelCooldownError
	if errors.As(err, &cooldownErr) {
		return true
	}
	var authErr *Error
	return errors.As(err, &authErr) && authErr != nil && (authErr.Code == "auth_not_found" || authErr.Code == "auth_unavailable")
}

// Execute resolves the request's routing profile before the fallback wrapper so
// the fallback decision and the fallback leg use the same profile. One in-flight scope
// covers the whole request, fallback leg included.
func (m *Manager) Execute(ctx context.Context, providers []string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	scope := m.beginInFlight("")
	defer func() { scope.end() }()
	ctx = contextWithInFlightScope(m.ensureRoutingProfile(ctx), scope)
	return executeWithProviderFallback(m, ctx, providers, req, opts, m.execute)
}

func (m *Manager) ExecuteCount(ctx context.Context, providers []string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	scope := m.beginInFlight("")
	defer func() { scope.end() }()
	ctx = contextWithInFlightScope(m.ensureRoutingProfile(ctx), scope)
	// The fallback decision sees the count marker too: a count is never
	// Antigravity-bound (antigravityBoundRequest).
	ctx = context.WithValue(ctx, countRequestContextKey{}, true)
	return executeWithProviderFallback(m, ctx, providers, req, opts, m.executeCount)
}

func (m *Manager) ExecuteStream(ctx context.Context, providers []string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (result *cliproxyexecutor.StreamResult, err error) {
	scope := m.beginInFlight("")
	defer func() {
		if scope != nil {
			// The scope stays open until the returned stream finishes.
			result = wrapInFlightStreamResult(result, scope, ctx)
			scope = nil
		}
	}()
	ctx = contextWithInFlightScope(m.ensureRoutingProfile(ctx), scope)
	// executeStream returns a matched stop rule or a terminated request as an error,
	// like the native stream path. The fallback wrapper strips the stop marker, so
	// record it here: only a failure that exhausted the retries renders as a stream.
	returnedAsError := false
	execute := func(ctx context.Context, providers []string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
		result, errStream := m.executeStream(ctx, providers, req, opts)
		returnedAsError = isRequestStopError(errStream) || isRequestTerminatedError(errStream)
		return result, errStream
	}
	streamResult, errStream := executeWithProviderFallback(m, ctx, providers, req, opts, execute)
	var bootstrapErr *streamBootstrapError
	if !returnedAsError && errors.As(errStream, &bootstrapErr) && bootstrapErr != nil {
		return streamErrorResult(bootstrapErr.Headers(), errStream), nil
	}
	return streamResult, errStream
}
