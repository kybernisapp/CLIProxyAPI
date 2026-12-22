package auth

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/http"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func (m *Manager) SetPluginScheduler(scheduler PluginScheduler) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.pluginScheduler = scheduler
	m.mu.Unlock()
}

func isPluginSchedulerActive(scheduler PluginScheduler) bool {
	if scheduler == nil {
		return false
	}
	if state, ok := scheduler.(pluginSchedulerState); ok {
		return state.HasScheduler()
	}
	return true
}

func snapshotSessionBindingAdvisor(scheduler PluginScheduler) PluginSessionBindingAdvisor {
	if scheduler == nil {
		return nil
	}
	advisor, ok := scheduler.(PluginSessionBindingAdvisor)
	if !ok || advisor == nil || !advisor.HasSessionBindingAdvisor() {
		return nil
	}
	return advisor
}

type sessionBindingAdvisorContextKey struct{}

func withSessionBindingAdvisor(ctx context.Context, advisor PluginSessionBindingAdvisor) context.Context {
	if advisor == nil {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, sessionBindingAdvisorContextKey{}, advisor)
}

func sessionBindingAdvisorFromContext(ctx context.Context) PluginSessionBindingAdvisor {
	if ctx == nil {
		return nil
	}
	advisor, _ := ctx.Value(sessionBindingAdvisorContextKey{}).(PluginSessionBindingAdvisor)
	return advisor
}

func (m *Manager) hasPluginScheduler() bool {
	if m == nil {
		return false
	}
	return isPluginSchedulerActive(m.snapshotPluginSchedulerRef())
}

func pluginSchedulerWantsAcrossPriorities(scheduler PluginScheduler) bool {
	if scheduler == nil {
		return false
	}
	if opt, ok := scheduler.(PluginSchedulerAcrossPriorities); ok && opt != nil {
		return opt.SchedulerWantsAcrossPriorities()
	}
	return false
}

func pluginSchedulerNeedsAllPriorities(scheduler PluginScheduler) bool {
	if pluginSchedulerWantsAcrossPriorities(scheduler) {
		return true
	}
	if pool, ok := scheduler.(pluginSchedulerPriorityPool); ok && pool != nil {
		if pool.SchedulerWantsAllPriorityCandidates() {
			return true
		}
		// Hosts that narrow per-scheduler priority tiers internally can receive the full
		// available pool while an active scheduler is installed, so hot-reloading a single
		// non-across scheduler into an across-priorities replacement still sees lower tiers.
		if state, okState := scheduler.(pluginSchedulerState); okState && state != nil && state.HasScheduler() {
			return true
		}
	}
	return false
}

func (m *Manager) snapshotPluginSchedulerRef() PluginScheduler {
	if m == nil {
		return nil
	}
	m.mu.RLock()
	scheduler := m.pluginScheduler
	m.mu.RUnlock()
	return scheduler
}

func (m *Manager) snapshotPluginScheduler() (PluginScheduler, bool) {
	scheduler := m.snapshotPluginSchedulerRef()
	return scheduler, pluginSchedulerNeedsAllPriorities(scheduler)
}

// PluginSchedulerWantsAcrossPriorities reports whether the configured plugin scheduler
// opted into receiving candidates across all priority tiers.
func (m *Manager) PluginSchedulerWantsAcrossPriorities() bool {
	return pluginSchedulerWantsAcrossPriorities(m.snapshotPluginSchedulerRef())
}

func isBuiltInSelector(selector Selector) bool {
	switch selector.(type) {
	case *RoundRobinSelector, *WeightedRoundRobinSelector, *FillFirstSelector:
		return true
	default:
		return false
	}
}

type requiredAuthKindContextKey struct{}
type credentialPolicyContextKey struct{}

type authSelectionEligibility struct {
	decisions                 bool
	requiredKind              string
	credentialPolicy          string
	disallowFreeAuth          bool
	requireImageGeneration    bool
	globalImageGenDisabledAll bool
	// providerPolicy is the routing profile that restricts claude/codex
	// credentials to its per-provider mode; nil means no provider policy.
	providerPolicy *routingProfile
}

func withRequiredAuthKind(ctx context.Context, requiredKind string) context.Context {
	return context.WithValue(ctx, requiredAuthKindContextKey{}, requiredKind)
}

func withCredentialPolicy(ctx context.Context, policy string) context.Context {
	return context.WithValue(ctx, credentialPolicyContextKey{}, policy)
}

func credentialPolicyFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	policy, _ := ctx.Value(credentialPolicyContextKey{}).(string)
	return policy
}

func codexAuthDisableImageGenerationOverride(auth *Auth) (internalconfig.DisableImageGenerationMode, bool) {
	if auth == nil || !strings.EqualFold(strings.TrimSpace(auth.Provider), "codex") {
		return internalconfig.DisableImageGenerationOff, false
	}
	raw := strings.TrimSpace(authAttribute(auth, AttributeCodexDisableImageGeneration))
	if raw == "" {
		return internalconfig.DisableImageGenerationOff, false
	}
	mode, errParse := internalconfig.ParseDisableImageGenerationMode(raw)
	if errParse != nil {
		return internalconfig.DisableImageGenerationOff, false
	}
	return mode, true
}

// HasImageGenerationEnabledOverride reports whether any active credential explicitly
// overrides disable-image-generation to a mode that allows /v1/images/* endpoints.
func (m *Manager) HasImageGenerationEnabledOverride() bool {
	if m == nil {
		return false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, auth := range m.auths {
		if isAuthDisabled(auth) {
			continue
		}
		if mode, ok := codexAuthDisableImageGenerationOverride(auth); ok && mode != internalconfig.DisableImageGenerationAll {
			return true
		}
	}
	return false
}

func authSelectionEligibilityForRequest(ctx context.Context, opts cliproxyexecutor.Options) authSelectionEligibility {
	eligibility := authSelectionEligibility{
		decisions:                 opts.SourceFormat == translator.FormatOpenAIDecisions,
		disallowFreeAuth:          disallowFreeAuthFromMetadata(opts.Metadata),
		requireImageGeneration:    requireImageGenerationFromMetadata(opts.Metadata),
		globalImageGenDisabledAll: globalDisableImageGenerationAllFromMetadata(opts.Metadata),
	}
	if ctx != nil {
		eligibility.requiredKind, _ = ctx.Value(requiredAuthKindContextKey{}).(string)
		eligibility.credentialPolicy, _ = ctx.Value(credentialPolicyContextKey{}).(string)
	}
	// A request with its own kind or credential policy, or one pinned to a
	// credential, keeps its constraints; the profile's provider policy applies to
	// every other native selection.
	if eligibility.requiredKind == "" && eligibility.credentialPolicy == "" && pinnedAuthIDFromMetadata(opts.Metadata) == "" {
		if profile := routingProfileFromContext(ctx); profile != nil && profile.providerPolicy {
			eligibility.providerPolicy = profile
		}
	}
	return eligibility
}

func (e authSelectionEligibility) disallowsForImageGeneration(auth *Auth) bool {
	if !e.requireImageGeneration || auth == nil {
		return false
	}
	if mode, ok := codexAuthDisableImageGenerationOverride(auth); ok {
		return mode == internalconfig.DisableImageGenerationAll
	}
	return e.globalImageGenDisabledAll
}

func (e authSelectionEligibility) allows(auth *Auth, model string) bool {
	if auth == nil {
		return false
	}
	if e.requiredKind != "" && auth.AuthKind() != e.requiredKind {
		return false
	}
	if e.credentialPolicy != "" && !CredentialPolicyAllows(e.credentialPolicy, auth) {
		return false
	}
	if e.providerPolicy != nil && !providerPolicyAllows(e.providerPolicy, auth) {
		return false
	}
	if e.disallowFreeAuth && isFreeCodexAuth(auth) {
		return false
	}
	if e.disallowsForImageGeneration(auth) {
		return false
	}
	return auth.allowsModelProtocol(model, e.decisions)
}

// DecisionsProvidersForModel resolves the public name against each credential's own routes.
func (m *Manager) DecisionsProvidersForModel(model string) []string {
	if m == nil || strings.TrimSpace(model) == "" {
		return nil
	}
	reg := registry.GetGlobalRegistry()
	eligibility := authSelectionEligibilityForRequest(nil, cliproxyexecutor.Options{SourceFormat: translator.FormatOpenAIDecisions})
	m.mu.RLock()
	defer m.mu.RUnlock()
	var providers []string
	for _, auth := range m.auths {
		if isAuthDisabled(auth) || !eligibility.allows(auth, model) {
			continue
		}
		provider := executorKeyFromAuth(auth)
		if _, ok := m.executorLocked(provider); ok && m.authSupportsRouteModel(reg, auth, model) && !slices.Contains(providers, provider) {
			providers = append(providers, provider)
		}
	}
	slices.Sort(providers)
	return providers
}

func (e authSelectionEligibility) imageGenerationDisabledError() error {
	return &Error{
		Code:       ErrorCodeRequestScoped,
		Message:    "image generation is disabled for all available credentials",
		HTTPStatus: http.StatusNotFound,
	}
}

func (e authSelectionEligibility) noCandidateError(tried map[string]struct{}, skippedImageGenDisabled bool) error {
	if e.decisions && len(tried) == 0 {
		return &Error{Code: "model_not_found", Message: "no account supports /v1/decisions for the requested model", HTTPStatus: http.StatusNotFound}
	}
	if e.requireImageGeneration && len(tried) == 0 && (e.globalImageGenDisabledAll || skippedImageGenDisabled) {
		return e.imageGenerationDisabledError()
	}
	return &Error{Code: "auth_not_found", Message: "no auth available"}
}

func (m *Manager) syncSchedulerFromSnapshot(auths []*Auth) {
	if m == nil || m.scheduler == nil {
		return
	}
	m.scheduler.rebuild(auths)
}

func (m *Manager) currentVersion() uint64 {
	if m == nil {
		return 0
	}
	return m.structuralEpoch.Load() + registry.GetGlobalRegistry().RegistrationEpoch()
}

func (m *Manager) syncScheduler() {
	if m == nil || m.scheduler == nil {
		return
	}
	currentVer := m.currentVersion()
	if currentVer == m.syncedVersion.Load() {
		return
	}
	m.checkAndSyncScheduler()
}

func (m *Manager) snapshotAuths() []*Auth {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*Auth, 0, len(m.auths))
	for _, a := range m.auths {
		out = append(out, a.Clone())
	}
	return out
}

// RefreshSchedulerEntry re-upserts a single auth into the scheduler so that its
// supportedModelSet is rebuilt from the current global model registry state.
// This must be called after models have been registered for a newly added auth,
// because the initial scheduler.upsertAuth during Register/Update runs before
// registerModelsForAuth and therefore snapshots an empty model set.
func (m *Manager) RefreshSchedulerEntry(authID string) {
	if m == nil || m.scheduler == nil || authID == "" {
		return
	}
	m.mu.RLock()
	auth, ok := m.auths[authID]
	if !ok || auth == nil {
		m.mu.RUnlock()
		return
	}
	snapshot := auth.Clone()
	m.mu.RUnlock()
	m.structuralEpoch.Add(1)
	m.scheduler.upsertAuth(snapshot)
}

// RefreshSchedulerAll rebuilds scheduler entries for every known auth.
func (m *Manager) RefreshSchedulerAll() {
	if m == nil {
		return
	}
	m.mu.RLock()
	ids := make([]string, 0, len(m.auths))
	for id := range m.auths {
		ids = append(ids, id)
	}
	m.mu.RUnlock()
	for _, id := range ids {
		m.RefreshSchedulerEntry(id)
	}
}

func isAuthDisabled(auth *Auth) bool {
	return auth == nil || auth.Disabled || auth.Status == StatusDisabled
}

func reconcileAggregatedAuthState(auth *Auth, now time.Time) {
	if auth == nil {
		return
	}
	wasDisabled := isAuthDisabled(auth)
	wasUnavailable := auth.Unavailable
	updateAggregatedAvailability(auth, now)
	if wasDisabled {
		auth.Unavailable = wasUnavailable
		return
	}
	if !auth.Unavailable && !hasModelError(auth, now) && !hasUnauthorizedAuthFailure(auth) && !effectiveAuthForceUntil(auth).After(now) {
		auth.LastError = nil
		auth.StatusMessage = ""
		auth.Status = StatusActive
	}
}

// ReconcileRegistryModelStates aligns per-model runtime state with the current
// registry snapshot for one auth.
//
// Active cooldown and quota states for supported models (including models
// reachable via alias routes) are preserved, while stale/expired errors on
// supported models are reset. ModelStates for models that are no longer
// reachable either directly or via alias routes are pruned entirely so
// renamed/removed models cannot keep auth-level status stale.
func (m *Manager) ReconcileRegistryModelStates(ctx context.Context, authID string) {
	if m == nil || authID == "" {
		return
	}

	globalReg := registry.GetGlobalRegistry()
	var (
		snapshot             *Auth
		supportedModels      []*registry.ModelInfo
		regEpoch             uint64
		now                  time.Time
		cooldownStateChanged bool
	)

	releaseMutation := m.lockAuthMutation(authID)
	defer releaseMutation()
	m.mu.Lock()
	auth, ok := m.auths[authID]
	if ok && auth != nil {
		now = time.Now()
		trackCooldownState := m.cooldownStore != nil
		var cooldownRecordsBefore []CooldownStateRecord
		if trackCooldownState {
			cooldownRecordsBefore = m.cooldownStateRecordsForAuthLocked(auth, now)
		}

		isCopilot := isCopilotAuth(auth)
		for retry := 0; retry < 10; retry++ {
			supportedModels, regEpoch = globalReg.GetModelsAndEpochForClient(authID)
			// Before the first Copilot publication there is no catalog to reconcile against.
			if isCopilot && regEpoch == 0 && len(supportedModels) == 0 {
				if globalReg.ClientRegistrationEpoch(authID) != regEpoch {
					continue
				}
				snapshot = auth.Clone()
				break
			}
			candidateAuth := &Auth{
				ID:          auth.ID,
				Prefix:      auth.Prefix,
				Provider:    auth.Provider,
				Attributes:  auth.Attributes,
				Metadata:    auth.Metadata,
				ModelStates: cloneModelStates(auth.ModelStates),
			}
			candidateChanged := m.migrateAuthAliasModelStatesLocked(candidateAuth, supportedModels, now, true)

			var supported map[string]string
			if len(supportedModels) > 0 {
				supported, _ = m.buildAliasMigrationMapsLocked(candidateAuth, supportedModels, true)
			}
			for modelKey, state := range candidateAuth.ModelStates {
				if _, isSupported := supported[modelStateLookupKey(auth, modelKey)]; !isSupported {
					// Drop state for models that disappeared from the current registry
					// snapshot and are not reachable via any alias route.
					delete(candidateAuth.ModelStates, modelKey)
					candidateChanged = true
					continue
				}
				if state == nil {
					continue
				}
				if modelStateIsClean(state) {
					continue
				}
				if isModelStateActiveCooldown(state, now) {
					continue
				}
				clonedState := state.Clone()
				promoteExpiredModelCooldownWatermarks(clonedState, now)
				resetModelState(clonedState, now)
				candidateAuth.ModelStates[modelKey] = clonedState
				candidateChanged = true
			}
			if len(candidateAuth.ModelStates) == 0 {
				candidateAuth.ModelStates = nil
			}

			if globalReg.ClientRegistrationEpoch(authID) == regEpoch {
				auth.ModelStates = candidateAuth.ModelStates
				if candidateChanged {
					reconcileAggregatedAuthState(auth, now)
					auth.Generation++
					auth.UpdatedAt = now
					if errPersist := m.persistLocked(context.Background(), auth); errPersist != nil {
						logEntryWithRequestID(ctx).WithField("auth_id", auth.ID).Warnf("failed to persist auth changes during model state reconciliation: %v", errPersist)
					}
				}
				if trackCooldownState {
					cooldownRecordsAfter := m.cooldownStateRecordsForAuthLocked(auth, now)
					cooldownStateChanged = candidateChanged || !cooldownStateRecordsEqual(cooldownRecordsBefore, cooldownRecordsAfter)
				}
				snapshot = auth.Clone()
				break
			}
		}
	}
	m.mu.Unlock()
	releaseMutation()

	if snapshot == nil {
		return
	}

	projections := make([]registry.ClientModelProjection, 0, len(supportedModels))
	for _, sm := range supportedModels {
		if sm == nil || strings.TrimSpace(sm.ID) == "" {
			continue
		}
		projections = append(projections, m.clientModelProjectionForAuth(snapshot, sm.ID, now))
	}
	globalReg.ApplyClientModelProjections(authID, regEpoch, snapshot.Generation, projections)

	if m.scheduler != nil {
		m.scheduler.upsertAuth(snapshot)
	}
	if cooldownStateChanged {
		m.persistCooldownStates(context.Background())
	}
}

func compactModelSpellingKey(model string) string {
	key := canonicalModelLookupKey(model)
	if key == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(key))
	for i := 0; i < len(key); i++ {
		ch := key[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') {
			b.WriteByte(ch)
		}
	}
	return b.String()
}

func isSameUnderlyingModelSpelling(a, b string) bool {
	ca := compactModelSpellingKey(a)
	cb := compactModelSpellingKey(b)
	if ca == "" || cb == "" {
		return false
	}
	return ca == cb || strings.HasPrefix(ca, cb) || strings.HasPrefix(cb, ca)
}

func isCopilotAuth(auth *Auth) bool {
	return auth != nil && strings.EqualFold(strings.TrimSpace(auth.Provider), "copilot")
}

func (m *Manager) buildPublishedModelMigrationMaps(auth *Auth, supportedModels []*registry.ModelInfo) (authoritativeTargets, routeToTarget map[string]string) {
	authoritativeTargets = make(map[string]string, len(supportedModels))
	routeToTarget = make(map[string]string, len(supportedModels))
	providerPrefix := strings.ToLower(strings.TrimSpace(auth.Provider)) + "/"
	isCopilot := isCopilotAuth(auth)
	// Unsuffixed provider-qualified state keys are source IDs, even when a new alias
	// reuses one. Other legacy keys can still follow exact published routes.
	isLegacyKey := func(key string) bool {
		return !strings.HasPrefix(key, providerPrefix) || thinking.ParseSuffix(key).HasSuffix
	}
	for _, model := range supportedModels {
		if model == nil || strings.TrimSpace(model.ID) == "" {
			continue
		}
		routeID := strings.TrimSpace(model.ID)
		targetKey := publishedSourceModelID(model.SourceModelID, model.MetadataModelID, isCopilot)
		if targetKey == "" && !isCopilot {
			targetKey = m.selectionModelKeyForAuth(auth, routeID)
		}
		if targetKey == "" {
			targetKey = routeID
		}
		if nativeID, qualified := strings.CutPrefix(targetKey, providerPrefix); qualified {
			legacyLookup := strings.ToLower(nativeID)
			if _, exists := routeToTarget[legacyLookup]; !exists {
				routeToTarget[legacyLookup] = targetKey
			}
		}
		authoritativeTargets[strings.ToLower(targetKey)] = targetKey
		if routeLookup := strings.ToLower(routeID); isLegacyKey(routeLookup) {
			routeToTarget[routeLookup] = targetKey
		}
	}
	return authoritativeTargets, routeToTarget
}

func (m *Manager) buildAliasMigrationMapsLocked(auth *Auth, supportedModels []*registry.ModelInfo, fromExplicitReconcile bool) (map[string]string, map[string]string) {
	if m == nil || auth == nil {
		return nil, nil
	}
	if isCopilotAuth(auth) || (m.usesPublishedModelRoutes(auth) && slices.ContainsFunc(supportedModels, func(model *registry.ModelInfo) bool {
		return model != nil && model.SourceModelID != ""
	})) {
		return m.buildPublishedModelMigrationMaps(auth, supportedModels)
	}

	allRegistered := make(map[string]struct{}, len(supportedModels))
	nativeRegistered := make(map[string]struct{}, len(supportedModels))
	for _, sm := range supportedModels {
		if sm == nil || strings.TrimSpace(sm.ID) == "" {
			continue
		}
		key := canonicalModelLookupKey(sm.ID)
		if key == "" {
			continue
		}
		allRegistered[key] = struct{}{}
		if strings.TrimSpace(sm.MetadataModelID) != "" && !sameCanonicalModelKey(sm.ID, sm.MetadataModelID) {
			continue
		}
		nativeRegistered[key] = struct{}{}
	}

	authoritativeTargets := make(map[string]string, len(supportedModels))
	routeToTarget := make(map[string]string, len(supportedModels))
	for _, sm := range supportedModels {
		if sm == nil || strings.TrimSpace(sm.ID) == "" {
			continue
		}
		routeID := strings.TrimSpace(sm.ID)
		canonicalRoute := canonicalModelKey(routeID)
		routeLookup := canonicalModelLookupKey(canonicalRoute)
		targetKey := m.selectionModelKeyForAuth(auth, routeID)
		if targetKey == "" {
			targetKey = canonicalRoute
		}
		targetLookup := canonicalModelLookupKey(targetKey)
		if !fromExplicitReconcile && routeLookup != "" && targetLookup != "" && routeLookup != targetLookup {
			_, routeIsNative := nativeRegistered[routeLookup]
			_, targetIsNative := nativeRegistered[targetLookup]
			if routeIsNative && targetIsNative && !isSameUnderlyingModelSpelling(canonicalRoute, targetKey) {
				targetKey, targetLookup = canonicalRoute, routeLookup
			}
		}
		if targetLookup != "" {
			authoritativeTargets[targetLookup] = targetKey
		}
		if routeLookup != "" && targetKey != "" {
			routeToTarget[routeLookup] = targetKey
		}
	}
	for _, route := range m.configuredOAuthAliasRoutes(auth) {
		aliasLookup := canonicalModelLookupKey(route.aliasKey)
		targetLookup := canonicalModelLookupKey(route.targetKey)
		if aliasLookup == "" || targetLookup == "" || aliasLookup == targetLookup {
			continue
		}
		if !fromExplicitReconcile {
			_, routeIsNative := nativeRegistered[aliasLookup]
			_, targetIsNative := nativeRegistered[targetLookup]
			if routeIsNative && targetIsNative && !isSameUnderlyingModelSpelling(route.aliasKey, route.targetKey) {
				continue
			}
		}
		reachable := len(supportedModels) == 0
		if !reachable {
			_, aliasRegistered := allRegistered[aliasLookup]
			_, targetRegistered := allRegistered[targetLookup]
			reachable = aliasRegistered || targetRegistered
		}
		if !reachable {
			continue
		}
		if _, exists := authoritativeTargets[targetLookup]; !exists {
			authoritativeTargets[targetLookup] = route.targetKey
		}
		if _, exists := routeToTarget[aliasLookup]; !exists {
			routeToTarget[aliasLookup] = route.targetKey
		}
	}
	return authoritativeTargets, routeToTarget
}

func (m *Manager) resolveMarkResultModelKeyLocked(auth *Auth, modelKey, routeModel string) string {
	canonicalModel := canonicalModelKey(modelKey)
	if canonicalModel == "" || m == nil || auth == nil {
		return canonicalModel
	}
	canonicalRoute := canonicalModelKey(routeModel)
	if canonicalRoute != "" && !sameCanonicalModelKey(canonicalModel, canonicalRoute) {
		if routeTarget := m.selectionModelKeyForAuth(auth, canonicalRoute); sameCanonicalModelKey(canonicalModel, routeTarget) {
			return canonicalModel
		}
	}
	lookupKey := modelStateLookupKey(auth, canonicalModel)
	supportedModels := registry.GetGlobalRegistry().GetModelsForClient(auth.ID)
	authoritativeTargets, routeToTarget := m.buildAliasMigrationMapsLocked(auth, supportedModels, false)
	if authTarget := authoritativeTargets[lookupKey]; authTarget != "" {
		return authTarget
	}
	if m.usesPublishedModelRoutes(auth) {
		key := PublishedFeedbackModel(auth.Provider, canonicalModel, auth.ModelStates, supportedModels, func(info *registry.ModelInfo) (string, string) { return info.SourceModelID, info.MetadataModelID })
		if !sameCanonicalModelKey(key, canonicalModel) {
			return key
		}
	}
	targetKey := routeToTarget[lookupKey]
	if targetKey == "" && !isCopilotAuth(auth) && !m.usesPublishedModelRoutes(auth) {
		targetKey = m.selectionModelKeyForAuth(auth, canonicalModel)
	}
	if targetLookup := modelStateLookupKey(auth, targetKey); targetKey != "" && lookupKey != targetLookup {
		if authTarget := authoritativeTargets[targetLookup]; authTarget != "" {
			targetKey = authTarget
		}
		return targetKey
	}
	return canonicalModel
}

func (m *Manager) migrateAuthAliasModelStatesLocked(auth *Auth, supportedModels []*registry.ModelInfo, now time.Time, fromExplicitReconcile bool) bool {
	if auth == nil || len(auth.ModelStates) == 0 {
		return false
	}
	if m != nil && !fromExplicitReconcile && len(supportedModels) == 0 && auth.ID != "" {
		supportedModels = registry.GetGlobalRegistry().GetModelsForClient(auth.ID)
	}
	isCopilot := isCopilotAuth(auth)
	useConfigFallback := !isCopilot && !m.usesPublishedModelRoutes(auth)
	if isCopilot && len(supportedModels) == 0 {
		return false
	}
	changed := normalizeModelStates(auth)
	if m == nil || len(auth.ModelStates) == 0 {
		return changed
	}
	authoritativeTargets, routeToTarget := m.buildAliasMigrationMapsLocked(auth, supportedModels, fromExplicitReconcile)

	existingKeys := make([]string, 0, len(auth.ModelStates))
	for stateKey := range auth.ModelStates {
		existingKeys = append(existingKeys, stateKey)
	}
	if len(existingKeys) > 1 {
		sort.Strings(existingKeys)
	}

	var working *Auth
	for _, stateKey := range existingKeys {
		sourceStates := auth.ModelStates
		if working != nil {
			sourceStates = working.ModelStates
		}
		state, exists := sourceStates[stateKey]
		if !exists {
			continue
		}
		routeLookup := modelStateLookupKey(auth, modelStateKey(auth, stateKey))
		if routeLookup == "" {
			continue
		}
		if _, isAuthTarget := authoritativeTargets[routeLookup]; isAuthTarget {
			continue
		}
		targetKey := routeToTarget[routeLookup]
		if targetKey == "" && useConfigFallback {
			targetKey = m.selectionModelKeyForAuth(auth, stateKey)
		}
		targetLookup := modelStateLookupKey(auth, targetKey)
		if targetKey == "" || routeLookup == targetLookup {
			continue
		}
		if authTarget := authoritativeTargets[targetLookup]; authTarget != "" {
			targetKey = authTarget
		}
		if working == nil {
			working = &Auth{Provider: auth.Provider, ModelStates: cloneModelStates(auth.ModelStates)}
		}
		if state != nil && (!modelStateIsClean(state) || isModelStateActiveCooldown(state, now) || modelStateHasRecoveryWatermarks(state)) {
			mergeOrSetModelState(working, targetKey, state)
		}
		delete(working.ModelStates, stateKey)
		changed = true
	}
	if working != nil {
		if len(working.ModelStates) == 0 {
			auth.ModelStates = nil
		} else {
			auth.ModelStates = working.ModelStates
		}
	}
	return changed
}

func mergeOrSetModelState(auth *Auth, targetKey string, state *ModelState) {
	if auth == nil || targetKey == "" || state == nil {
		return
	}
	if auth.ModelStates == nil {
		auth.ModelStates = make(map[string]*ModelState)
	}
	if existingTarget, exists := auth.ModelStates[targetKey]; exists && existingTarget != nil {
		auth.ModelStates[targetKey] = mergeModelState(existingTarget, state)
		return
	}
	targetLookup := modelStateLookupKey(auth, targetKey)
	for existingKey, existingState := range auth.ModelStates {
		if modelStateLookupKey(auth, existingKey) != targetLookup {
			continue
		}
		if existingState != nil {
			auth.ModelStates[existingKey] = mergeModelState(existingState, state)
		} else {
			auth.ModelStates[existingKey] = state.Clone()
		}
		return
	}
	auth.ModelStates[targetKey] = state.Clone()
}

func (m *Manager) publishOAuthModelAliasAndReconcileStates(ctx context.Context, table *OAuthModelAliasTable) {
	if m == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if table == nil {
		table = &OAuthModelAliasTable{}
	}

	globalReg := registry.GetGlobalRegistry()
	type reconciledAuthItem struct {
		authID          string
		snapshot        *Auth
		supportedModels []*registry.ModelInfo
		regEpoch        uint64
		changed         bool
	}

	loadGateAcquired := m.authLoadGate.Acquire(ctx, 1) == nil
	now := time.Now()
	cooldownStateChanged := false

	m.mu.Lock()
	m.oauthModelAlias.Store(table)
	trackCooldownState := m.cooldownStore != nil
	items := make([]reconciledAuthItem, 0, len(m.auths))
	for authID, auth := range m.auths {
		if auth == nil || authID == "" {
			continue
		}
		var cooldownRecordsBefore []CooldownStateRecord
		if trackCooldownState {
			cooldownRecordsBefore = m.cooldownStateRecordsForAuthLocked(auth, now)
		}
		supportedModels, regEpoch := globalReg.GetModelsAndEpochForClient(authID)
		candidateChanged := m.migrateAuthAliasModelStatesLocked(auth, supportedModels, now, false)
		if candidateChanged {
			reconcileAggregatedAuthState(auth, now)
			auth.Generation++
			auth.UpdatedAt = now
		}
		if trackCooldownState {
			cooldownRecordsAfter := m.cooldownStateRecordsForAuthLocked(auth, now)
			if candidateChanged || !cooldownStateRecordsEqual(cooldownRecordsBefore, cooldownRecordsAfter) {
				cooldownStateChanged = true
			}
		}
		snapshot := auth.Clone()
		if m.scheduler != nil {
			m.scheduler.upsertAuth(snapshot.Clone())
		}
		items = append(items, reconciledAuthItem{
			authID:          authID,
			snapshot:        snapshot,
			supportedModels: supportedModels,
			regEpoch:        regEpoch,
			changed:         candidateChanged,
		})
	}
	if len(items) > 0 {
		m.structuralEpoch.Add(1)
	}
	m.mu.Unlock()
	if loadGateAcquired {
		m.authLoadGate.Release(1)
	}

	for _, item := range items {
		if len(item.supportedModels) > 0 && item.snapshot != nil {
			projections := make([]registry.ClientModelProjection, 0, len(item.supportedModels))
			for _, sm := range item.supportedModels {
				if sm == nil || strings.TrimSpace(sm.ID) == "" {
					continue
				}
				projections = append(projections, m.clientModelProjectionForAuth(item.snapshot, sm.ID, now))
			}
			globalReg.ApplyClientModelProjections(item.authID, item.regEpoch, item.snapshot.Generation, projections)
		}
		if item.changed {
			releaseMutation := m.lockAuthMutation(item.authID)
			m.mu.Lock()
			if current, ok := m.auths[item.authID]; ok && current != nil {
				if errPersist := m.persistLocked(context.Background(), current); errPersist != nil {
					logEntryWithRequestID(ctx).WithField("auth_id", current.ID).Warnf("failed to persist auth changes during alias state reconciliation: %v", errPersist)
				}
				postNow := time.Now()
				if m.migrateAuthAliasModelStatesLocked(current, nil, postNow, false) {
					reconcileAggregatedAuthState(current, postNow)
					current.Generation++
					current.UpdatedAt = postNow
					if m.scheduler != nil {
						m.scheduler.upsertAuth(current.Clone())
					}
					m.structuralEpoch.Add(1)
					cooldownStateChanged = true
				}
			}
			m.mu.Unlock()
			releaseMutation()
		}
	}
	if cooldownStateChanged {
		m.persistCooldownStates(context.Background())
	}
}

func cloneModelStates(states map[string]*ModelState) map[string]*ModelState {
	if len(states) == 0 {
		return nil
	}
	cloned := make(map[string]*ModelState, len(states))
	for k, v := range states {
		if v != nil {
			cloned[k] = v.Clone()
		} else {
			cloned[k] = nil
		}
	}
	return cloned
}

func isSameSelector(a, b Selector) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	ta, tb := reflect.TypeOf(a), reflect.TypeOf(b)
	if ta != tb {
		return false
	}
	if ta.Comparable() {
		return a == b
	}
	return false
}

func (m *Manager) SetSelector(selector Selector) {
	if m == nil {
		return
	}
	if selector == nil {
		selector = &RoundRobinSelector{}
	}
	m.selectorMu.Lock()
	defer m.selectorMu.Unlock()

	m.mu.Lock()
	oldSelector := m.selector
	if isSameSelector(oldSelector, selector) {
		m.mu.Unlock()
		return
	}
	if affinitySel, okAffinity := selector.(*SessionAffinitySelector); okAffinity && affinitySel != nil && !m.startedAt.IsZero() {
		affinitySel.inheritHostStartedAt(m.startedAt)
	}
	m.selector = selector
	m.selectorGeneration.Add(1)
	m.mu.Unlock()

	if oldSelector != nil {
		if stoppable, ok := oldSelector.(StoppableSelector); ok {
			stoppable.Stop()
		}
	}
	if m.scheduler != nil {
		m.scheduler.setSelector(selector)
		m.syncScheduler()
	}
}

// Selector returns the current credential selector.
func (m *Manager) Selector() Selector {
	if m == nil {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.selector
}

// LookupSessionAffinity observes the current session affinity binding without side effects.
// It returns (auth, status) where status can be "bound", "unbound", "ambiguous", or "unsupported".
func (m *Manager) LookupSessionAffinity(provider, model, sessionID string) (*Auth, string) {
	if m == nil {
		return nil, "unsupported"
	}
	if m.hasPluginScheduler() {
		return nil, "unsupported"
	}
	targetProvider := canonicalSchedulingProvider(provider)
	m.mu.RLock()
	sel := m.selector
	authProviderMap := make(map[string]string, len(m.auths))
	for id, a := range m.auths {
		if a != nil {
			authProviderMap[id] = canonicalSchedulingProvider(executorKeyFromAuth(a))
		}
	}
	m.mu.RUnlock()

	if sel == nil {
		return nil, "unsupported"
	}

	authFilter := func(authID string) bool {
		if targetProvider == "mixed" {
			return true
		}
		p, ok := authProviderMap[authID]
		return ok && p == targetProvider
	}

	var authID, status string
	if observerWithFilter, ok := sel.(interface {
		LookupAffinity(provider, model, sessionID string, authFilters ...func(authID string) bool) (string, string)
	}); ok && observerWithFilter != nil {
		authID, status = observerWithFilter.LookupAffinity(targetProvider, model, sessionID, authFilter)
	} else if observer, ok := sel.(interface {
		LookupAffinity(provider, model, sessionID string) (string, string)
	}); ok && observer != nil {
		authID, status = observer.LookupAffinity(targetProvider, model, sessionID)
	} else {
		return nil, "unsupported"
	}

	if status != "bound" || authID == "" {
		return nil, status
	}

	m.mu.RLock()
	auth, okAuth := m.auths[authID]
	if !okAuth || auth == nil {
		m.mu.RUnlock()
		return nil, "unbound"
	}
	snapshot := auth.Clone()
	m.mu.RUnlock()

	if targetProvider != "mixed" && canonicalSchedulingProvider(executorKeyFromAuth(snapshot)) != targetProvider {
		return nil, "unbound"
	}
	snapshot.EnsureIndex()
	return snapshot, "bound"
}

// InvalidateSessionAffinity releases all session-affinity bindings belonging to
// sessionID on the active selector without affecting in-flight requests.
func (m *Manager) InvalidateSessionAffinity(sessionID string) SessionAffinityInvalidationResult {
	if m == nil {
		return SessionAffinityInvalidationResult{}
	}
	sel := m.Selector()
	var (
		res                 SessionAffinityInvalidationResult
		releasedBindingKeys []string
	)
	if affinity, ok := sel.(*SessionAffinitySelector); ok && affinity != nil {
		res, releasedBindingKeys = affinity.invalidateSessionWithBindingKeys(sessionID)
	} else if invalidator, ok := sel.(interface {
		InvalidateSession(string) SessionAffinityInvalidationResult
	}); ok && invalidator != nil {
		res = invalidator.InvalidateSession(sessionID)
	}
	if res.Active {
		m.releasePluginSessionBindingsForSession(sessionID, releasedBindingKeys...)
	}
	return res
}

// InvalidateAuthSessionAffinity releases all session-affinity bindings held by
// authID on the active selector without affecting in-flight requests.
func (m *Manager) InvalidateAuthSessionAffinity(authID string) SessionAffinityInvalidationResult {
	if m == nil {
		return SessionAffinityInvalidationResult{}
	}
	sel := m.Selector()
	var res SessionAffinityInvalidationResult
	if invalidator, ok := sel.(interface {
		InvalidateAuthCount(string) SessionAffinityInvalidationResult
	}); ok && invalidator != nil {
		res = invalidator.InvalidateAuthCount(authID)
	} else if invalidator, ok := sel.(interface{ InvalidateAuth(string) }); ok && invalidator != nil {
		invalidator.InvalidateAuth(authID)
		res = SessionAffinityInvalidationResult{Active: true}
	}
	if res.Active {
		m.releasePluginSessionBindingsForAuth(authID)
	}
	return res
}

// SetStore swaps the underlying persistence store.
func (m *Manager) SetStore(store Store) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.store = store
}

// SetCooldownStateStore swaps the independent runtime cooldown state store.
func (m *Manager) SetCooldownStateStore(store CooldownStateStore) {
	if m == nil {
		return
	}
	m.configCooldownMu.Lock()
	defer m.configCooldownMu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cooldownStore = store
}

// SetRoundTripperProvider register a provider that returns a per-auth RoundTripper.
func (m *Manager) SetRoundTripperProvider(p RoundTripperProvider) {
	m.mu.Lock()
	m.rtProvider = p
	m.mu.Unlock()
}

// availableAuthsForRouteModel returns the highest available tier for a new selection,
// after applying the quota reserve across every tier.
func (m *Manager) availableAuthsForRouteModel(auths []*Auth, provider, routeModel string, now time.Time) ([]*Auth, error) {
	return m.availableAuthsForRouteModelForRequest(nil, auths, provider, routeModel, now, false, true)
}

func (m *Manager) availableAuthsForRouteModelAcrossPriorities(auths []*Auth, provider, routeModel string, now time.Time) ([]*Auth, error) {
	return m.availableAuthsForRouteModelForRequest(nil, auths, provider, routeModel, now, true, true)
}

// availableAuthsForRouteModelWithPriorityMode collects available candidates. With reserve
// set, the quota reserve is applied for a new selection and hard-reserved candidates count
// as cooling down until their reserve recovers.
func (m *Manager) availableAuthsForRouteModelWithPriorityMode(auths []*Auth, provider, routeModel string, now time.Time, allPriorities, reserve bool) ([]*Auth, error) {
	return m.availableAuthsForRouteModelForRequest(nil, auths, provider, routeModel, now, allPriorities, reserve)
}

// availableAuthsForRouteModelForRequest is availableAuthsForRouteModelWithPriorityMode
// with request-aware credential blocking: ctx and the client headers decide whether a
// credential is blocked for this request.
func (m *Manager) availableAuthsForRouteModelForRequest(ctx context.Context, auths []*Auth, provider, routeModel string, now time.Time, allPriorities, reserve bool, clientHeaders ...http.Header) ([]*Auth, error) {
	if len(auths) == 0 {
		return nil, &Error{Code: "auth_not_found", Message: "no auth candidates"}
	}

	availableByPriority := make(map[int][]*Auth)
	cooldownCount := 0
	unauthorizedCount := 0
	var earliest time.Time
	var blockingReasons CredentialBlockingSummary
	for _, candidate := range auths {
		checkModel := m.selectionModelForAuth(candidate, routeModel)
		blocked, reason, next := isAuthBlockedForModelForRequest(ctx, candidate, checkModel, now, clientHeaders...)
		if !blocked {
			priority := authPriority(candidate)
			availableByPriority[priority] = append(availableByPriority[priority], candidate)
			continue
		}
		if reason == blockReasonCooldown {
			cooldownCount++
		}
		if reserve && reason != blockReasonDisabled && next.After(now) {
			next = laterHardQuotaReserveDeadline(candidate, next, now)
		}
		if reason != blockReasonDisabled {
			blockingReasons.RecordCandidate(ctx, candidate, checkModel, now, clientHeaders...)
		}
		if reason != blockReasonDisabled && next.After(now) && (earliest.IsZero() || next.Before(earliest)) {
			earliest = next
		}
		if hasUnauthorizedAuthFailure(candidate) {
			unauthorizedCount++
		}
	}
	if reserve {
		cooldownCount, earliest = applyQuotaReserveToBuckets(availableByPriority, now, cooldownCount, earliest)
	}

	if len(availableByPriority) == 0 {
		lastCandidateErr := latestCandidateErrorForModel(auths, func(candidate *Auth) string {
			return m.selectionModelForAuth(candidate, routeModel)
		})

		if cooldownCount == len(auths) && !earliest.IsZero() {
			providerForError := provider
			if providerForError == "mixed" {
				providerForError = ""
			}
			resetIn := earliest.Sub(now)
			if resetIn < 0 {
				resetIn = 0
			}
			claudeCooldown, claudeSignals := claudeCooldownMetadataForAuths(ctx, auths, func(candidate *Auth) string {
				return m.selectionModelForAuth(candidate, routeModel)
			}, now, clientHeaders...)
			return nil, newModelCooldownErrorForCandidates(routeModel, providerForError, resetIn, lastCandidateErr, claudeCooldown, claudeSignals)
		}
		if unauthorizedCount == len(auths) && len(auths) > 0 {
			terminalCause := latestUnauthorizedCandidateError(auths)
			if terminalCause == nil {
				terminalCause = lastCandidateErr
			}
			return nil, NewTerminalAuthError(&Error{
				Code:       "auth_unavailable",
				Message:    "no auth available",
				Retryable:  false,
				HTTPStatus: http.StatusServiceUnavailable,
			}, terminalCause)
		}
		return nil, newAuthUnavailableErrorWithCauseAndSummary(earliest, now, lastCandidateErr, blockingReasons.BlockingSummary())
	}

	return availableAuthsFromPriorityBuckets(availableByPriority, allPriorities), nil
}

// availableAuthsForSelector reports the candidates handed to priority-scoped consumers such as
// the plugin scheduler, plus the candidates handed to the configured selector. Both are equal
// unless session affinity, a manual preference, or an across-priorities scheduler is active,
// in which case the selector or scheduler additionally receives lower priority tiers.
// With reserve unset (a pinned execution) the quota reserve is not applied. Under session
// affinity, newSelectionErr is the error for a new binding when every available credential
// is hard-reserved; bound sessions still reach the selector.
func (m *Manager) availableAuthsForSelector(ctx context.Context, selector Selector, auths []*Auth, provider, routeModel string, opts cliproxyexecutor.Options, now time.Time, schedulerAcross, reserve bool) (priorityAuths, selectorAuths []*Auth, newSelectionErr error, err error) {
	clientHeaders := opts.Headers
	affinitySelector, sessionAffinity := selector.(*SessionAffinitySelector)
	if _, pipeline := selector.(*PipelineSelector); pipeline {
		return m.availableAuthsForPipeline(ctx, auths, provider, routeModel, now, reserve, schedulerAcross, clientHeaders)
	}
	if UnwrapWeightedRoundRobinSelector(selector) != nil {
		// Exclude zero-weight credentials before priority selection, just as the
		// scheduler predicate does, including when only a lower tier has weight.
		// Under session affinity this also keeps non-positive weights from counting as
		// unreserved alternatives that push reserved credentials out of a new selection.
		auths = positiveWeightAuths(auths)
	}
	manualPreference := supportsPreferredAccounts(selector) && len(routingProfileFromContext(ctx).preferredAccounts()) > 0

	if !sessionAffinity && !schedulerAcross && !manualPreference {
		priorityAuths, err = m.availableAuthsForRouteModelForRequest(ctx, auths, provider, routeModel, now, false, reserve, clientHeaders)
		if err != nil {
			return nil, nil, nil, err
		}
		priorityAuths = cloneAuthSlice(priorityAuths)
		return priorityAuths, priorityAuths, nil, nil
	}

	// One availability pass and one clone pass serve both lists: the highest priority tier is a
	// subset of the across-priority candidates, so it is narrowed from the same cloned auths.
	// Session affinity validates existing bindings against every available credential, so the
	// quota reserve is left to the selector, which applies it only to new bindings. When every
	// credential is blocked, the recovery is the one of the credentials Pick serves
	// (deferPoolRecoveryLocked).
	allAuths, errAcross := m.availableAuthsForRouteModelForRequest(ctx, auths, provider, routeModel, now, true, reserve && !sessionAffinity, clientHeaders)
	if errAcross != nil {
		if sessionAffinity {
			errAcross = m.deferPoolRecoveryLocked(ctx, affinitySelector, auths, provider, routeModel, opts, now, reserve, true, errAcross)
		}
		return nil, nil, nil, errAcross
	}
	allAuths = cloneAuthSlice(allAuths)

	reservedAuths := allAuths
	if sessionAffinity && reserve {
		reservedAuths, _, _ = quotaReserveFilter(allAuths, now)
		newSelectionAuths := auths
		newSelectionBlocked := len(reservedAuths) == 0
		if !newSelectionBlocked {
			// A new selection takes only the credentials the weighted candidates keep
			// (availabilityCandidates), so it fails when every one of those is
			// hard-reserved, also while a zero-weight one is not.
			if weighted := affinitySelector.availabilityCandidates(ctx, provider, allAuths); len(weighted) > 0 && len(weighted) < len(allAuths) {
				kept, _, _ := quotaReserveFilter(weighted, now)
				newSelectionBlocked = len(kept) == 0
				newSelectionAuths = affinitySelector.availabilityCandidates(ctx, provider, auths)
			}
		}
		if newSelectionBlocked {
			// The reserve-aware pass also counts credentials cooling down, so its Retry-After
			// matches the error the non-affinity path reports. Pick returns it when a session
			// it cannot serve on its binding now needs a new selection, so the recovery is the
			// one at which Pick serves the session (deferPoolRecoveryLocked): a binding whose
			// credential recovers before every reserve ends serves it then.
			_, newSelectionErr = m.availableAuthsForRouteModelForRequest(ctx, newSelectionAuths, provider, routeModel, now, true, true, clientHeaders)
			newSelectionErr = m.deferPoolRecoveryLocked(ctx, affinitySelector, auths, provider, routeModel, opts, now, reserve, false, newSelectionErr)
		}
	}
	if schedulerAcross {
		priorityAuths = reservedAuths
	} else {
		priorityAuths = highestPriorityAuths(reservedAuths)
	}

	if sessionAffinity || manualPreference {
		selectorAuths = allAuths
	} else {
		selectorAuths = highestPriorityAuths(allAuths)
	}
	return priorityAuths, selectorAuths, newSelectionErr, nil
}

// pendingPoolRecovery is the availability error of a session-affinity request on a
// blocked pool (the pool is fully blocked, or every available credential is
// hard-reserved for a new selection) whose recovery is not resolved yet. Finding when
// Pick serves the session again replays Pick at every recovery of the pool, which is
// quadratic in the pool's size, so it does not run under m.mu: availableAuthsForSelector
// takes the snapshot the replay reads while it holds m.mu (deferPoolRecoveryLocked), and
// the caller resolves the error once it has released m.mu (resolvePoolRecovery). Until
// then it reads as the plain error.
type pendingPoolRecovery struct {
	err error
	now time.Time
	// pluginAt is when an active plugin scheduler first receives a credential again: the
	// first moment one is available and, with the reserve, not hard-reserved, as the
	// scheduler receives the reserve-filtered credentials (zero when none ever is).
	pluginAt time.Time
	// pickRuns reports whether Pick runs right after on the pool: always for a new
	// selection, and on a fully blocked pool (fullyBlocked) only under rebind-never (the
	// unavailable binding it inspects) and without an active plugin scheduler.
	pickRuns, fullyBlocked bool
	replay                 func(pickRuns bool) (at time.Time, keepalive bool)
}

func (e *pendingPoolRecovery) Error() string { return e.err.Error() }

func (e *pendingPoolRecovery) Unwrap() error { return e.err }

// deferPoolRecoveryLocked returns err, the availability error of a session-affinity
// request on pool auths, as a pendingPoolRecovery whose replay reads a snapshot of the
// pool taken now (poolRecoveriesLocked). fullyBlocked reports that no credential of the
// pool is available (otherwise every available one is hard-reserved for a new
// selection). m.mu must be held.
func (m *Manager) deferPoolRecoveryLocked(ctx context.Context, affinity *SessionAffinitySelector, auths []*Auth, provider, routeModel string, opts cliproxyexecutor.Options, now time.Time, reserve, fullyBlocked bool, err error) error {
	if err == nil {
		return nil
	}
	recoveries := m.poolRecoveriesLocked(ctx, auths, routeModel, opts.Headers, now, reserve)
	var pluginAt time.Time
	for _, entry := range recoveries {
		at := entry.at
		if entry.reservedUntil.After(at) {
			at = entry.reservedUntil
		}
		if pluginAt.IsZero() || at.Before(pluginAt) {
			pluginAt = at
		}
	}
	// The caller goes on to annotate the request's metadata.
	opts.Metadata = maps.Clone(opts.Metadata)
	return &pendingPoolRecovery{
		err:          err,
		now:          now,
		pluginAt:     pluginAt,
		pickRuns:     !fullyBlocked || affinity.rebindNeverForModel(routeModel),
		fullyBlocked: fullyBlocked,
		replay: func(pickRuns bool) (time.Time, bool) {
			at, _, keepalive := replaySessionRecovery(ctx, affinity, recoveries, provider, routeModel, opts, now, pickRuns)
			return at, keepalive
		},
	}
}

// resolvePoolRecovery returns err with the recovery of a pendingPoolRecovery resolved:
// the first moment Pick serves the session again (replaySessionRecovery), or none when
// it never does. An active plugin scheduler that owns the selection (of any request but
// an Antigravity keepalive, which only Pick serves) receives the available credentials
// the reserve leaves before Pick and may serve any of them, so then the recovery is the
// earlier of the moment it receives one (pluginAt) and the replayed one. Any other
// error is returned as is. m.mu must not be held: the replay runs here.
func (m *Manager) resolvePoolRecovery(err error) error {
	pending, ok := err.(*pendingPoolRecovery)
	if !ok {
		return err
	}
	pluginActive := m.hasPluginScheduler()
	at, keepalive := pending.replay(pending.pickRuns && !(pending.fullyBlocked && pluginActive))
	if !keepalive && pluginActive && !pending.pluginAt.IsZero() && (at.IsZero() || pending.pluginAt.Before(at)) {
		at = pending.pluginAt
	}
	return withPoolRecovery(pending.err, at, pending.now)
}

// poolRecovery is a credential of a blocked pool as the recovery replay reads it: a
// clone taken under m.mu, the moment its cooldown ends (at; the snapshot's now when it
// is available already), and the end of a hard reserve that outlasts it (reservedUntil,
// zero when there is none or the reserve does not apply).
type poolRecovery struct {
	auth              *Auth
	at, reservedUntil time.Time
}

// poolRecoveriesLocked returns the credentials among auths that serve the route again,
// ordered by ID, as execution orders the candidates it hands Pick. m.mu must be held.
func (m *Manager) poolRecoveriesLocked(ctx context.Context, auths []*Auth, routeModel string, headers http.Header, now time.Time, reserve bool) []poolRecovery {
	recoveries := make([]poolRecovery, 0, len(auths))
	for _, auth := range auths {
		if auth == nil {
			continue
		}
		blocked, reason, next := isAuthBlockedForModelForRequest(ctx, auth, m.selectionModelForAuth(auth, routeModel), now, headers)
		if !blocked {
			next = now
		} else if reason == blockReasonDisabled || !next.After(now) {
			continue
		}
		entry := poolRecovery{auth: auth.Clone(), at: next}
		if until, held := hardQuotaReserveUntil(auth, now); reserve && held && until.After(next) {
			entry.reservedUntil = until
		}
		recoveries = append(recoveries, entry)
	}
	slices.SortFunc(recoveries, func(a, b poolRecovery) int { return strings.Compare(a.auth.ID, b.auth.ID) })
	return recoveries
}

// replaySessionRecovery replays the recoveries of a blocked pool in order and returns
// the first moment Pick serves the session, with the credential that serves it through
// a binding (nil for a new selection), or a zero time when it never does, and whether
// the request is an Antigravity keepalive. At each recovery, the credentials whose
// cooldown has ended are Pick's candidates, also those still hard-reserved, since
// bindings are validated without the reserve. Pick then serves the session on the
// credential its binding resolves to among them (boundBindingWith; which binding
// depends on the candidates), refuses it while the binding holds it on another
// credential, under rebind-never or as an Antigravity cross-account binding
// (crossAccountPinnedWith), and otherwise makes a new selection, which takes only a
// credential the weighted candidates keep (availabilityCandidates) and, with the
// reserve, none under an active hard reserve. An Antigravity keepalive is served only
// through a binding to an Antigravity credential, since execution refuses one Pick
// serves on another provider, and never by a new selection; a token count is no
// keepalive, as Pick serves it as a new selection. Nothing refreshes the session's
// bindings while it waits, so each one expires on its own (bindingsExpiry): the replay
// reads them as they will be at each event (sessionLookup.at), and each expiry is an
// event, as it may change which binding Pick resolves the session through. Pick itself
// is the exception when it runs right after (pickRuns) and holds the session on a
// binding naming a credential it cannot serve now: its lookup refreshes the binding when
// it reads the session's own exact-model one (boundBindingWith), and it binds the
// session there again when it keeps it there, under rebind-never or the Antigravity
// cross-account pin. That binding then lives a full TTL from now, and the replay reads
// the bindings as they are now until then. The LCP matcher reports no expiry, so the
// replay reads it as it is now until a full TTL from now. Once no binding may be live,
// Pick makes a new selection and refuses a keepalive. It runs without m.mu, on the
// snapshot's clones; the session identity is extracted once.
func replaySessionRecovery(ctx context.Context, affinity *SessionAffinitySelector, recoveries []poolRecovery, provider, routeModel string, opts cliproxyexecutor.Options, now time.Time, pickRuns bool) (time.Time, *Auth, bool) {
	auths := make([]*Auth, 0, len(recoveries))
	events := make([]time.Time, 0, 2*len(recoveries)+1)
	reservedUntil := make(map[*Auth]time.Time, len(recoveries))
	for _, entry := range recoveries {
		auths = append(auths, entry.auth)
		events = append(events, entry.at)
		if !entry.reservedUntil.IsZero() {
			events = append(events, entry.reservedUntil)
			reservedUntil[entry.auth] = entry.reservedUntil
		}
	}
	// availableAt returns Pick's candidates at a moment, in ID order.
	availableAt := func(at time.Time, available []*Auth) []*Auth {
		available = available[:0]
		for _, entry := range recoveries {
			if !entry.at.After(at) {
				available = append(available, entry.auth)
			}
		}
		return available
	}
	lookup := newSessionLookup(opts)
	keepalive := !isCountTokensOperationMetadata(opts.Metadata) && lookup.isKeepalive(provider, auths)
	holdUntil, expiries := affinity.bindingsExpiry(provider, routeModel, lookup, auths)
	refreshed := false
	if pickRuns && !keepalive && holdUntil.After(now) {
		availableNow := availableAt(now, nil)
		if _, heldID, exact := affinity.boundBindingWith(ctx, provider, routeModel, lookup, availableNow); heldID != "" {
			refreshed = exact || affinity.rebindNeverForModel(routeModel)
			if !refreshed {
				_, refreshed = affinity.crossAccountPinnedWith(ctx, provider, routeModel, lookup, availableNow)
			}
		}
	}
	if refreshed {
		holdUntil = affinity.refreshedBindingExpiry()
	} else {
		events = append(events, expiries...)
	}
	if holdUntil.After(now) {
		events = append(events, holdUntil)
	}
	slices.SortFunc(events, time.Time.Compare)
	events = slices.CompactFunc(events, time.Time.Equal)
	available := make([]*Auth, 0, len(recoveries))
	for _, at := range events {
		bindingsLive := at.Before(holdUntil)
		if keepalive && !bindingsLive {
			break
		}
		available = availableAt(at, available)
		if bindingsLive {
			if !refreshed {
				lookup.at = at
			}
			bound, heldID, _ := affinity.boundBindingWith(ctx, provider, routeModel, lookup, available)
			if bound != nil && (!keepalive || canonicalSchedulingProvider(executorKeyFromAuth(bound)) == "antigravity") {
				return at, bound, keepalive
			}
			if keepalive || (heldID != "" && affinity.rebindNeverForModel(routeModel)) {
				continue
			}
			if _, held := affinity.crossAccountPinnedWith(ctx, provider, routeModel, lookup, available); held {
				continue
			}
		}
		for _, auth := range affinity.availabilityCandidates(ctx, provider, available) {
			if !reservedUntil[auth].After(at) {
				return at, nil, keepalive
			}
		}
	}
	return time.Time{}, nil, keepalive
}

// isPendingPoolRecovery reports whether err is a pendingPoolRecovery, whose resolution
// replays when Pick serves the session again.
func isPendingPoolRecovery(err error) bool {
	_, ok := err.(*pendingPoolRecovery)
	return ok
}

// withSessionRecovery returns errPick, Pick's refusal of a session that a binding holds
// on a credential it cannot serve (session_auth_unavailable, under rebind-never or the
// Antigravity cross-account pin), with the moment the replay found that Pick serves the
// session again as its Retry-After: recovery is the replayed availability error of the
// blocked pool the selection ran on (resolvePoolRecovery), resolved at now. Without it,
// the terminal annotation would attach the pool's earliest recovery, which may be a
// credential the binding does not let serve the session. A replay that finds no
// recovery leaves the refusal without one. Any other error is returned as is.
func withSessionRecovery(errPick, recovery error, now time.Time) error {
	var authErr *Error
	if recovery == nil || !errors.As(errPick, &authErr) || authErr == nil || authErr.Code != "session_auth_unavailable" {
		return errPick
	}
	return &poolCooldownTerminalError{cause: errPick, deadline: poolRecoveryAt(recovery, now)}
}

// poolRecoveryAt returns when err, the availability error of a blocked pool, says the
// pool recovers, or a zero time when it names no recovery.
func poolRecoveryAt(err error, now time.Time) time.Time {
	switch typed := err.(type) {
	case *modelCooldownError:
		return now.Add(typed.resetIn)
	case *authUnavailableError:
		if typed.retryAfter > 0 {
			return now.Add(typed.retryAfter)
		}
	}
	return time.Time{}
}

// withPoolRecovery returns err, the availability error of a fully blocked pool, with its
// recovery moved to at, or with none when at is zero: then the pool never serves the
// request, so there is no cooldown to wait out either.
func withPoolRecovery(err error, at, now time.Time) error {
	switch typed := err.(type) {
	case *modelCooldownError:
		if at.IsZero() {
			return newAuthUnavailableErrorWithCause(time.Time{}, now, typed.cause)
		}
		return newModelCooldownErrorForCandidates(typed.model, typed.provider, at.Sub(now), typed.cause, typed.claudeCooldown, typed.claudeSignals)
	case *authUnavailableError:
		return newAuthUnavailableErrorWithCause(at, now, typed.cause)
	}
	return err
}

// selectorFallback returns the selector a session-affinity selector delegates new bindings to.
func selectorFallback(affinity *SessionAffinitySelector) Selector {
	if affinity == nil {
		return nil
	}
	return affinity.fallback
}

// availableAuthsForPipeline hands the pipeline selector its candidate set: every
// priority tier, blocked credentials and (unless reserve is unset) credentials under
// an active hard reserve removed, with no soft reserve filter and no tier narrowing.
// Priority-scoped consumers such as the plugin scheduler keep the legacy view: the
// soft reserve filter applied and, unless the scheduler wants every tier, only the
// highest priority tier. When nothing remains, the error is the one the reserve-aware
// availability pass reports, so Retry-After includes hard-reserve recovery.
func (m *Manager) availableAuthsForPipeline(ctx context.Context, auths []*Auth, provider, routeModel string, now time.Time, reserve, schedulerAcross bool, clientHeaders http.Header) (priorityAuths, selectorAuths []*Auth, newSelectionErr error, err error) {
	allAuths, errAvailable := m.availableAuthsForRouteModelForRequest(ctx, auths, provider, routeModel, now, true, false, clientHeaders)
	if errAvailable != nil {
		return nil, nil, nil, errAvailable
	}
	if reserve {
		kept, _, _ := splitHardReserved(allAuths, now)
		if len(kept) == 0 {
			if _, errReserve := m.availableAuthsForRouteModelForRequest(ctx, auths, provider, routeModel, now, true, true, clientHeaders); errReserve != nil {
				return nil, nil, nil, errReserve
			}
			return nil, nil, nil, newAuthUnavailableError(time.Time{}, now)
		}
		allAuths = kept
	}
	selectorAuths = cloneAuthSlice(allAuths)
	priorityAuths = selectorAuths
	if reserve {
		priorityAuths, _, _ = quotaReserveFilter(selectorAuths, now)
	}
	if !schedulerAcross {
		priorityAuths = highestPriorityAuths(priorityAuths)
	}
	return priorityAuths, selectorAuths, nil, nil
}

func selectionArgForSelector(selector Selector, routeModel string) string {
	if isBuiltInSelector(selector) {
		return ""
	}
	return routeModel
}

func selectorContextForAvailableAuths(ctx context.Context, selector Selector, routeModel string) context.Context {
	ctx = withWeightedSelectorStateModel(ctx, selector, routeModel)
	if !isBuiltInSelector(selector) {
		switch selector.(type) {
		case *SessionAffinitySelector, *EarliestResetSelector, *PipelineSelector:
		default:
			return ctx
		}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if _, pipeline := selector.(*PipelineSelector); pipeline {
		// availableAuthsForSelector already reduced the candidates to the pipeline set.
		ctx = withPipelineCandidates(ctx)
	}
	return context.WithValue(ctx, prevalidatedAuthCandidatesKey{}, true)
}

func (m *Manager) transientlyUnavailableSessionAffinityAuthIDs(ctx context.Context, selector Selector, affinityCandidates []*Auth, routeModel string, opts cliproxyexecutor.Options, now time.Time) map[string]struct{} {
	affinity, ok := selector.(*SessionAffinitySelector)
	if !ok || affinity == nil || (!affinity.rebindOnQuotaOnly && !affinity.rebindNeverForModel(routeModel)) || len(affinityCandidates) == 0 {
		return nil
	}
	if _, weighted := affinity.fallback.(*WeightedRoundRobinSelector); weighted {
		affinityCandidates = positiveWeightAuths(affinityCandidates)
	}
	cfg := m.runtimeConfigSnapshot()
	var authIDs map[string]struct{}
	for _, candidate := range affinityCandidates {
		if candidate == nil || candidate.ID == "" {
			continue
		}
		checkModel := m.selectionModelForAuth(candidate, routeModel)
		if !isAuthBlockedByQuotaOrAuthForAntigravityRequest(ctx, candidate, routeModel, checkModel, opts, cfg, now, opts.Headers) {
			if authIDs == nil {
				authIDs = make(map[string]struct{}, len(affinityCandidates))
			}
			authIDs[candidate.ID] = struct{}{}
		}
	}
	return authIDs
}

func restoreModelCooldownErrorModel(err error, requestedModel string) error {
	if err == nil || requestedModel == "" {
		return err
	}
	var cooldownErr *modelCooldownError
	if !errors.As(err, &cooldownErr) || cooldownErr == nil || cooldownErr.model != "" {
		return err
	}
	return newModelCooldownErrorForCandidates(
		requestedModel,
		cooldownErr.provider,
		cooldownErr.resetIn,
		cooldownErr.cause,
		cooldownErr.claudeCooldown,
		cooldownErr.claudeSignals,
	)
}

func latestUnauthorizedCandidateError(auths []*Auth) error {
	var latestTime time.Time
	var latestAuthID string
	var latestErr error

	for _, candidate := range auths {
		if candidate == nil || !hasUnauthorizedAuthFailure(candidate) {
			continue
		}
		curTime := candidate.UpdatedAt
		if candidate.LastError != nil {
			if latestErr == nil || curTime.After(latestTime) || (curTime.Equal(latestTime) && candidate.ID > latestAuthID) {
				latestTime = curTime
				latestAuthID = candidate.ID
				latestErr = candidate.LastError
			}
		}
	}
	return latestErr
}

func latestCandidateErrorForModel(auths []*Auth, selectionModelFunc func(*Auth) string) error {
	var latestModelTime time.Time
	var latestModelAuthID string
	var latestModelErr error

	var latestAuthTime time.Time
	var latestAuthID string
	var latestAuthErr error

	for _, candidate := range auths {
		if candidate == nil {
			continue
		}
		checkModel := candidate.ID
		if selectionModelFunc != nil {
			checkModel = selectionModelFunc(candidate)
		}
		var modelErr error
		var modelTime time.Time
		if len(candidate.ModelStates) > 0 {
			if state := existingModelState(candidate, checkModel); state != nil {
				if state.LastError != nil {
					modelErr = state.LastError
					modelTime = state.UpdatedAt
				} else if strings.TrimSpace(state.StatusMessage) != "" {
					modelErr = errors.New(state.StatusMessage)
					modelTime = state.UpdatedAt
				}
			}
		}

		if modelErr != nil {
			if modelTime.IsZero() {
				modelTime = candidate.UpdatedAt
			}
			if latestModelErr == nil || modelTime.After(latestModelTime) || (modelTime.Equal(latestModelTime) && candidate.ID > latestModelAuthID) {
				latestModelTime = modelTime
				latestModelAuthID = candidate.ID
				latestModelErr = modelErr
			}
		}

		var authErr error
		var authTime time.Time
		if candidate.LastError != nil {
			authErr = candidate.LastError
			authTime = candidate.UpdatedAt
		} else if strings.TrimSpace(candidate.StatusMessage) != "" {
			authErr = errors.New(candidate.StatusMessage)
			authTime = candidate.UpdatedAt
		}
		if authErr != nil {
			if authTime.IsZero() {
				authTime = candidate.UpdatedAt
			}
			if latestAuthErr == nil || authTime.After(latestAuthTime) || (authTime.Equal(latestAuthTime) && candidate.ID > latestAuthID) {
				latestAuthTime = authTime
				latestAuthID = candidate.ID
				latestAuthErr = authErr
			}
		}
	}

	if latestModelErr != nil {
		return latestModelErr
	}
	return latestAuthErr
}

func schedulerAttributeSensitive(key string) bool {
	key = strings.ToLower(strings.TrimSpace(key))
	if key == AttributeConfiguredAccountID {
		return true
	}
	normalized := strings.NewReplacer("-", "_", ".", "_", " ", "_").Replace(key)
	compact := strings.NewReplacer("_", "", "-", "", ".", "", " ", "").Replace(key)
	for _, fragment := range []string{
		"api_key",
		"apikey",
		"token",
		"secret",
		"cookie",
		"credential",
		"password",
		"storage",
		"authorization",
		"auth_header",
		"proxy_url",
	} {
		if strings.Contains(key, fragment) || strings.Contains(normalized, fragment) || strings.Contains(compact, fragment) {
			return true
		}
	}
	return false
}

// SchedulerSafeAttributes copies the credential attributes exposed to scheduling plugins.
func SchedulerSafeAttributes(src map[string]string) map[string]string {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]string, len(src))
	for key, value := range src {
		if schedulerAttributeSensitive(key) {
			continue
		}
		out[key] = value
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func cloneSchedulerAnyMap(src map[string]any) map[string]any {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]any, len(src))
	for key, value := range src {
		out[key] = value
	}
	return out
}

func cloneAuthSlice(auths []*Auth) []*Auth {
	if len(auths) == 0 {
		return nil
	}
	out := make([]*Auth, 0, len(auths))
	for _, auth := range auths {
		if auth == nil {
			continue
		}
		out = append(out, auth.Clone())
	}
	return out
}

func schedulerAuthCandidates(auths []*Auth) []pluginapi.SchedulerAuthCandidate {
	if len(auths) == 0 {
		return nil
	}
	out := make([]pluginapi.SchedulerAuthCandidate, 0, len(auths))
	for _, auth := range auths {
		if auth == nil {
			continue
		}
		out = append(out, pluginapi.SchedulerAuthCandidate{
			ID:         auth.ID,
			Provider:   strings.ToLower(strings.TrimSpace(auth.Provider)),
			Priority:   authPriority(auth),
			Status:     string(auth.Status),
			Attributes: SchedulerSafeAttributes(auth.Attributes),
		})
	}
	return out
}

func schedulerProviders(provider string, providers []string) []string {
	out := make([]string, 0, len(providers)+1)
	seen := make(map[string]struct{}, len(providers)+1)
	addProvider := func(value string) {
		value = strings.ToLower(strings.TrimSpace(value))
		if value == "" || value == "mixed" {
			return
		}
		if _, ok := seen[value]; ok {
			return
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	addProvider(provider)
	for _, value := range providers {
		addProvider(value)
	}
	return out
}

func schedulerOptions(opts cliproxyexecutor.Options) pluginapi.SchedulerOptions {
	return pluginapi.SchedulerOptions{
		Headers:  cloneHTTPHeader(opts.Headers),
		Metadata: cloneSchedulerAnyMap(opts.Metadata),
	}
}

func pickSchedulerAuthByID(candidates []*Auth, authID string) *Auth {
	authID = strings.TrimSpace(authID)
	if authID == "" {
		return nil
	}
	for _, candidate := range candidates {
		if candidate != nil && candidate.ID == authID {
			return candidate
		}
	}
	return nil
}

func builtinSchedulerStrategy(delegate string) (schedulerStrategy, bool) {
	switch strings.TrimSpace(delegate) {
	case pluginapi.SchedulerBuiltinRoundRobin:
		return schedulerStrategyRoundRobin, true
	case pluginapi.SchedulerBuiltinFillFirst:
		return schedulerStrategyFillFirst, true
	default:
		return schedulerStrategyCustom, false
	}
}

func (m *Manager) pickViaBuiltinScheduler(ctx context.Context, strategy schedulerStrategy, provider string, providers []string, model string, opts cliproxyexecutor.Options, tried map[string]struct{}) (*Auth, bool, error) {
	if m == nil || m.scheduler == nil {
		return nil, false, nil
	}
	providerKey := strings.ToLower(strings.TrimSpace(provider))
	var selected *Auth
	var errPick error
	beforeVer := m.syncedVersion.Load()
	if providerKey == "mixed" {
		selected, _, errPick = m.scheduler.pickMixedWithStrategy(ctx, providers, model, opts, tried, strategy)
		if errPick != nil && model != "" && m.shouldRetrySchedulerPick(errPick, beforeVer) {
			selected, _, errPick = m.scheduler.pickMixedWithStrategy(ctx, providers, model, opts, tried, strategy)
		}
	} else {
		selected, errPick = m.scheduler.pickSingleWithStrategy(ctx, providerKey, model, opts, tried, strategy)
		if errPick != nil && model != "" && m.shouldRetrySchedulerPick(errPick, beforeVer) {
			selected, errPick = m.scheduler.pickSingleWithStrategy(ctx, providerKey, model, opts, tried, strategy)
		}
	}
	if errPick != nil {
		return nil, true, errPick
	}
	if selected == nil {
		return nil, true, &Error{Code: "auth_not_found", Message: "selector returned no auth"}
	}
	return selected, true, nil
}

func clearSchedulerSelectionID(meta map[string]any) {
	if len(meta) == 0 {
		return
	}
	delete(meta, cliproxyexecutor.SelectionIDMetadataKey)
}

func excludedCandidateIDSet(excluded []string) map[string]struct{} {
	if len(excluded) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(excluded))
	for _, id := range excluded {
		trimmed := strings.TrimSpace(id)
		if trimmed == "" {
			continue
		}
		set[trimmed] = struct{}{}
	}
	if len(set) == 0 {
		return nil
	}
	return set
}

func mergeTriedAuthIDs(tried map[string]struct{}, excluded map[string]struct{}) map[string]struct{} {
	if len(excluded) == 0 {
		return tried
	}
	merged := make(map[string]struct{}, len(tried)+len(excluded))
	for id := range tried {
		merged[id] = struct{}{}
	}
	for id := range excluded {
		merged[id] = struct{}{}
	}
	return merged
}

func filterAuthsExcluding(auths []*Auth, excluded map[string]struct{}) []*Auth {
	if len(auths) == 0 || len(excluded) == 0 {
		return auths
	}
	filtered := make([]*Auth, 0, len(auths))
	for _, candidate := range auths {
		if candidate == nil {
			continue
		}
		if _, skip := excluded[candidate.ID]; skip {
			continue
		}
		filtered = append(filtered, candidate)
	}
	return filtered
}

func (m *Manager) pickViaPluginScheduler(ctx context.Context, scheduler PluginScheduler, provider string, providers []string, model string, opts cliproxyexecutor.Options, tried map[string]struct{}, candidates []*Auth) (*Auth, bool, map[string]struct{}, error) {
	if scheduler == nil || len(candidates) == 0 {
		clearSchedulerSelectionID(opts.Metadata)
		return nil, false, nil, nil
	}
	if state, ok := scheduler.(pluginSchedulerState); ok && !state.HasScheduler() {
		clearSchedulerSelectionID(opts.Metadata)
		return nil, false, nil, nil
	}
	opts.EnsureMetadata()
	selectionID := uuid.NewString()
	opts.Metadata[cliproxyexecutor.SelectionIDMetadataKey] = selectionID
	keepSelectionID := false
	defer func() {
		if !keepSelectionID {
			clearSchedulerSelectionID(opts.Metadata)
		}
	}()
	providerKey := strings.ToLower(strings.TrimSpace(provider))
	requestProvider := providerKey
	if providerKey == "mixed" {
		requestProvider = ""
	}
	req := pluginapi.SchedulerPickRequest{
		Provider:   requestProvider,
		Providers:  schedulerProviders(providerKey, providers),
		Model:      model,
		Stream:     opts.Stream,
		Options:    schedulerOptions(opts),
		Candidates: schedulerAuthCandidates(candidates),
	}
	resp, handled, errPick := scheduler.PickAuth(ctx, req)
	if ctx != nil {
		if errCtx := ctx.Err(); errCtx != nil {
			return nil, true, nil, errCtx
		}
	}
	if errPick != nil {
		return nil, true, nil, errPick
	}
	excluded := excludedCandidateIDSet(resp.ExcludeCandidates)
	if !handled || !resp.Handled {
		return nil, false, excluded, nil
	}
	if resp.Reject {
		rejectCode := strings.TrimSpace(resp.RejectCode)
		if rejectCode == "" {
			rejectCode = "auth_unavailable"
		}
		rejectMessage := strings.TrimSpace(resp.RejectReason)
		if rejectMessage == "" {
			rejectMessage = "scheduler rejected candidate selection"
		}
		return nil, true, nil, wrapSchedulerRejectError(newSchedulerRejectionError(
			rejectCode,
			rejectMessage,
			resp.RejectHTTPStatus,
			resp.RejectRetryAfterSeconds,
			resp.RejectBody,
		))
	}
	if selected := pickSchedulerAuthByID(candidates, resp.AuthID); selected != nil {
		keepSelectionID = true
		return selected, true, nil, nil
	}

	strategy, okStrategy := builtinSchedulerStrategy(resp.DelegateBuiltin)
	if !okStrategy {
		return nil, false, nil, nil
	}
	effectiveTried := mergeTriedAuthIDs(tried, excluded)
	selected, handledBuiltin, errBuiltin := m.pickViaBuiltinScheduler(ctx, strategy, providerKey, providers, model, opts, effectiveTried)
	// The built-in scheduler does not know about quota reserves. When it picks a credential
	// the reserve withheld, the configured selector picks from the reserve-filtered candidates.
	if selected != nil && pickSchedulerAuthByID(candidates, selected.ID) == nil {
		if active, _ := QuotaReserveVerdict(selected, time.Now()); active {
			return nil, false, excluded, nil
		}
	}
	if errBuiltin == nil && handledBuiltin && selected != nil {
		keepSelectionID = true
	}
	return selected, handledBuiltin, excluded, errBuiltin
}

func (m *Manager) authSupportsRouteModel(registryRef *registry.ModelRegistry, auth *Auth, routeModel string) bool {
	if registryRef == nil || auth == nil {
		return true
	}
	if m.usesPublishedModelRoutes(auth) {
		route := publishedModelRouteForAuth(registryRef, auth, routeModel)
		return strings.TrimSpace(routeModel) == "" || route.ID != ""
	}
	exactRouteModel := strings.TrimSpace(routeModel)
	routeKey := canonicalModelKey(routeModel)
	if routeKey == "" {
		return true
	}
	if exactRouteModel != "" && exactRouteModel != routeKey && registryRef.ClientSupportsModel(auth.ID, exactRouteModel) {
		return true
	}
	if registryRef.ClientSupportsModel(auth.ID, routeKey) {
		return true
	}
	selectionKey := m.selectionModelKeyForAuth(auth, routeModel)
	return selectionKey != "" && !sameCanonicalModelKey(selectionKey, routeKey) && registryRef.ClientSupportsModel(auth.ID, selectionKey)
}

// RouteModelSelectionKeys returns, for each auth of providers, the model
// selection checks it by for routeModel (its base model, the upstream model of
// its OAuth alias, or the model without its prefix; authSupportsRouteModel also
// accepts an auth that registers the latter two) and whether the auth is blocked
// for it as selection checks it for the request in ctx (a Codex client's request
// checks a use_siwc credential's outer token, not the nested one), which the
// registry's projected state does not reflect. The registry counts a client for
// a request with it (registry.ModelRoute.SelectionKeys) as selection matches and
// checks it.
func (m *Manager) RouteModelSelectionKeys(ctx context.Context, providers []string, routeModel string) map[string]registry.SelectionKey {
	routeKey := canonicalModelKey(routeModel)
	if m == nil || routeKey == "" || len(providers) == 0 {
		return nil
	}
	providerSet := make(map[string]struct{}, len(providers))
	for _, provider := range providers {
		if p := canonicalSchedulingProvider(provider); p != "" {
			providerSet[p] = struct{}{}
		}
	}
	now := time.Now()
	m.mu.RLock()
	defer m.mu.RUnlock()
	var keys map[string]registry.SelectionKey
	for id, auth := range m.auths {
		if auth == nil {
			continue
		}
		if _, ok := providerSet[executorKeyFromAuth(auth)]; !ok {
			continue
		}
		selectionKey := m.selectionModelKeyForAuth(auth, routeModel)
		if selectionKey == "" {
			continue
		}
		if keys == nil {
			keys = make(map[string]registry.SelectionKey)
		}
		blocked, _, _ := isAuthBlockedForModelForRequest(ctx, auth, selectionKey, now)
		keys[id] = registry.SelectionKey{Model: selectionKey, Unavailable: blocked}
	}
	return keys
}

func (m *Manager) normalizeProviders(providers []string) []string {
	if len(providers) == 0 {
		return nil
	}
	result := make([]string, 0, len(providers))
	seen := make(map[string]struct{}, len(providers))
	for _, provider := range providers {
		p := canonicalSchedulingProvider(provider)
		if p == "" {
			continue
		}
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		result = append(result, p)
	}
	return result
}

// AvailableProviders returns the set of provider keys that currently have at least one
// registered auth record that is not disabled. It is a best-effort snapshot for routing
// decisions and does not account for per-model cooldowns or transient runtime availability.
// Disabled auths (Disabled flag or StatusDisabled) are excluded so routing does not target
// providers that auth selection would refuse to use, which would otherwise cause execution
// failures instead of falling back to lower-priority routers.
func (m *Manager) AvailableProviders() []string {
	if m == nil {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	seen := make(map[string]struct{}, len(m.auths))
	out := make([]string, 0, len(m.auths))
	for _, auth := range m.auths {
		if auth == nil || auth.Disabled || auth.Status == StatusDisabled {
			continue
		}
		provider := canonicalSchedulingProvider(executorKeyFromAuth(auth))
		if provider == "" {
			continue
		}
		if _, ok := seen[provider]; !ok {
			seen[provider] = struct{}{}
			out = append(out, provider)
		}
	}
	sort.Strings(out)
	return out
}

// HasProviderAuth reports whether at least one non-disabled auth record is registered for
// the provider. Disabled auths (Disabled flag or StatusDisabled) are excluded to match the
// behavior of auth selection, which refuses to pick disabled credentials.
func (m *Manager) HasProviderAuth(provider string) bool {
	if m == nil {
		return false
	}
	targetKey := canonicalSchedulingProvider(provider)
	if targetKey == "" {
		return false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, auth := range m.auths {
		if auth == nil || auth.Disabled || auth.Status == StatusDisabled {
			continue
		}
		if canonicalSchedulingProvider(executorKeyFromAuth(auth)) == targetKey {
			return true
		}
	}
	return false
}

func (m *Manager) retrySettings() (int, int, time.Duration) {
	if m == nil {
		return 0, 0, 0
	}
	return int(m.requestRetry.Load()), int(m.maxRetryCredentials.Load()), time.Duration(m.maxRetryInterval.Load())
}

// RequestRetrySource supplies a parsed override from a credential or a scheduler index.
type RequestRetrySource interface {
	RequestRetryOverride() (int, bool)
}

// EffectiveRequestRetryLimit returns a credential override or the nonnegative request default.
func EffectiveRequestRetryLimit(auth RequestRetrySource, defaultRetry int) int {
	if auth != nil {
		if override, ok := auth.RequestRetryOverride(); ok {
			return override
		}
	}
	return max(defaultRetry, 0)
}

// RequestRetryRoundAllowed admits the initial request and the configured retry rounds.
func RequestRetryRoundAllowed(auth RequestRetrySource, round, defaultRetry int) bool {
	return round <= 0 || round <= EffectiveRequestRetryLimit(auth, defaultRetry)
}

func (m *Manager) requestRetryRoundExclusions(retryRound int, defaultRequestRetry int) map[string]struct{} {
	excluded := make(map[string]struct{})
	if m == nil || retryRound <= 0 {
		return excluded
	}
	if defaultRequestRetry < 0 {
		defaultRequestRetry = 0
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, auth := range m.auths {
		if auth == nil || strings.TrimSpace(auth.ID) == "" {
			continue
		}
		if !RequestRetryRoundAllowed(auth, retryRound, defaultRequestRetry) {
			excluded[auth.ID] = struct{}{}
		}
	}
	return excluded
}

func retryRoundAvailabilityForAuth(auth *Auth, model string, now time.Time) (bool, time.Time) {
	return retryRoundAvailabilityForAuthForRequest(nil, auth, model, now)
}

func retryRoundAvailabilityForAuthForRequest(ctx context.Context, auth *Auth, model string, now time.Time, clientHeaders ...http.Header) (bool, time.Time) {
	blocked, reason, next := isAuthBlockedForModelForRequest(ctx, auth, model, now, clientHeaders...)
	if !blocked {
		return true, time.Time{}
	}
	if auth == nil || next.IsZero() || reason == blockReasonDisabled {
		return false, time.Time{}
	}
	if auth.Quota.Exceeded && auth.Quota.Reason == "credential_quota" && auth.Quota.NextRecoverAt.After(now) {
		return CredentialRetryRoundStateEligible(auth.LastError, true), next
	}

	modelKey := canonicalModelLookupKey(model)
	if modelKey != "" && len(auth.ModelStates) > 0 {
		matchedBlocked := false
		for stateModel, state := range auth.ModelStates {
			if state == nil || modelStateLookupKey(auth, stateModel) != modelKey {
				continue
			}
			if state.Status == StatusDisabled {
				return false, time.Time{}
			}
			stateBlocked, _, stateNext := availabilityBlock(state.Unavailable, state.Quota.Exceeded, state.NextRetryAfter, state.Quota.NextRecoverAt, now)
			if !stateBlocked {
				continue
			}
			matchedBlocked = true
			if stateNext.IsZero() || !CredentialRetryRoundStateEligible(state.LastError, state.Quota.Exceeded) {
				return false, time.Time{}
			}
		}
		if matchedBlocked {
			return true, next
		}
	}
	if !CredentialRetryRoundStateEligible(auth.LastError, auth.Quota.Exceeded) {
		return false, time.Time{}
	}
	return true, next
}

// hasLiveQuotaCooldown reports whether a quota deadline still gates the
// requested model: a credential-wide quota whose deadline is in the future
// (or unknown) always does, and so does the model's own live quota state.
// A sibling model's quota and an expired quota marker are history, not a
// live gate: the just-attempted failure's own deadline governs instead.
func hasLiveQuotaCooldown(auth *Auth, model string, now time.Time) bool {
	if auth == nil {
		return false
	}
	quotaLive := func(quota QuotaState) bool {
		return quota.Exceeded && (quota.NextRecoverAt.IsZero() || quota.NextRecoverAt.After(now))
	}
	if auth.Quota.Reason == "credential_quota" && quotaLive(auth.Quota) {
		return true
	}
	modelKey := canonicalModelLookupKey(model)
	if modelKey == "" {
		return quotaLive(auth.Quota)
	}
	for stateModel, state := range auth.ModelStates {
		if state == nil {
			continue
		}
		if modelStateLookupKey(auth, stateModel) == modelKey && quotaLive(state.Quota) {
			return true
		}
	}
	return false
}

// hasTransientZeroWaitEligibility reports whether the auth's last failure
// for the model was a transient capacity rejection, which carries no quota
// wait floor.
func hasTransientZeroWaitEligibility(auth *Auth, model string) bool {
	if auth == nil {
		return false
	}
	if state := existingModelState(auth, model); state != nil {
		return isTransientRateLimitResultError(state.LastError)
	}
	return isTransientRateLimitResultError(auth.LastError)
}

// CredentialRetryRoundStateEligible reports whether a cooling credential or model
// can be retried in a later request round.
func CredentialRetryRoundStateEligible(lastErr *Error, quotaExceeded bool) bool {
	if lastErr == nil {
		return quotaExceeded
	}
	return isCredentialRetryRoundStatus(statusCodeFromResult(lastErr))
}

func (m *Manager) closestCooldownWait(providers []string, model string, attempt int, eligibility authSelectionEligibility, pinnedAuthID string, defaultRequestRetry int) (time.Duration, bool) {
	return m.closestCooldownWaitWithAttempted(providers, model, attempt, eligibility, pinnedAuthID, defaultRequestRetry, 0, nil)
}

func (m *Manager) closestCooldownWaitWithAttempted(providers []string, model string, attempt int, eligibility authSelectionEligibility, pinnedAuthID string, defaultRequestRetry int, status int, attempted map[string]struct{}) (time.Duration, bool) {
	return m.closestCooldownWaitWithAttemptedForRequest(nil, providers, model, attempt, eligibility, pinnedAuthID, defaultRequestRetry, status, attempted)
}

func (m *Manager) closestCooldownWaitWithAttemptedForRequest(ctx context.Context, providers []string, model string, attempt int, eligibility authSelectionEligibility, pinnedAuthID string, defaultRequestRetry int, status int, attempted map[string]struct{}, clientHeaders ...http.Header) (time.Duration, bool) {
	if m == nil || len(providers) == 0 {
		return 0, false
	}
	now := time.Now()
	if defaultRequestRetry < 0 {
		defaultRequestRetry = 0
	}
	providerSet := make(map[string]struct{}, len(providers))
	for i := range providers {
		key := canonicalSchedulingProvider(providers[i])
		if key == "" {
			continue
		}
		providerSet[key] = struct{}{}
	}
	registryRef := registry.GetGlobalRegistry()
	m.mu.RLock()
	defer m.mu.RUnlock()
	var (
		found   bool
		minWait time.Duration
	)
	for _, auth := range m.auths {
		if auth == nil || auth.Disabled || auth.Status == StatusDisabled {
			continue
		}
		if isAuthRefusedForRequestRetry(ctx, auth.ID) {
			continue
		}
		if pinnedAuthID != "" && auth.ID != pinnedAuthID {
			continue
		}
		if !eligibility.allows(auth, model) {
			continue
		}
		providerKey := canonicalSchedulingProvider(executorKeyFromAuth(auth))
		if _, ok := providerSet[providerKey]; !ok {
			continue
		}
		if model != "" && !m.authSupportsRouteModel(registryRef, auth, model) {
			continue
		}
		effectiveRetry := EffectiveRequestRetryLimit(auth, defaultRequestRetry)
		if attempt >= effectiveRetry {
			continue
		}
		checkModel := model
		if strings.TrimSpace(model) != "" {
			checkModel = m.selectionModelForAuth(auth, model)
		}
		retryEligible, next := retryRoundAvailabilityForAuthForRequest(ctx, auth, checkModel, now, clientHeaders...)
		if !retryEligible {
			continue
		}
		wasAttempted := false
		if len(attempted) > 0 {
			_, wasAttempted = attempted[auth.ID]
		}
		if pinnedAuthID == "" && !wasAttempted {
			// A hard reserve writes no cooldown but keeps new selections away until it recovers,
			// so a cooling auth becomes selectable at the later of both deadlines.
			// An auth served in the failed round despite the reserve is bound to the request
			// (session affinity), so the retry reaches it again.
			next = laterHardQuotaReserveDeadline(auth, next, now)
		}
		coolingDisabled := m.cooldownDisabledForAuth(auth)
		// A transient capacity rejection cools only until its provider hint,
		// so an attempted credential whose last failure was transient and
		// which carries no live quota deadline for this model must schedule
		// by its actual remaining cooldown (including an explicit zero
		// hint) instead of gaining the quota wait floor.
		transientZeroWait := !hasLiveQuotaCooldown(auth, checkModel, now) && hasTransientZeroWaitEligibility(auth, checkModel)
		if !wasAttempted || coolingDisabled || status != http.StatusTooManyRequests || transientZeroWait {
			if next.IsZero() {
				return 0, true
			}
			wait := next.Sub(now)
			if wait < 0 {
				continue
			}
			if !found || wait < minWait {
				minWait = wait
				found = true
			}
			continue
		}

		// auth was already attempted in the round that just failed with 429,
		// and cooling is enabled. It must not trigger an immediate zero-wait retry round.
		var wait time.Duration
		if next.IsZero() {
			wait = minQuotaCooldownFloor
		} else {
			wait = next.Sub(now)
			if wait < minQuotaCooldownFloor {
				wait = minQuotaCooldownFloor
			}
		}
		if !found || wait < minWait {
			minWait = wait
			found = true
		}
	}
	return minWait, found
}

func (m *Manager) retryAllowed(attempt int, providers []string, model string, eligibility authSelectionEligibility, pinnedAuthID string, defaultRequestRetry int) bool {
	return m.retryAllowedForRequest(nil, attempt, providers, model, eligibility, pinnedAuthID, defaultRequestRetry)
}

func (m *Manager) retryAllowedForRequest(ctx context.Context, attempt int, providers []string, model string, eligibility authSelectionEligibility, pinnedAuthID string, defaultRequestRetry int, clientHeaders ...http.Header) bool {
	if m == nil || attempt < 0 || len(providers) == 0 {
		return false
	}
	now := time.Now()
	if defaultRequestRetry < 0 {
		defaultRequestRetry = 0
	}
	providerSet := make(map[string]struct{}, len(providers))
	for i := range providers {
		key := canonicalSchedulingProvider(providers[i])
		if key == "" {
			continue
		}
		providerSet[key] = struct{}{}
	}
	if len(providerSet) == 0 {
		return false
	}

	registryRef := registry.GetGlobalRegistry()
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, auth := range m.auths {
		if auth == nil || auth.Disabled || auth.Status == StatusDisabled {
			continue
		}
		if isAuthRefusedForRequestRetry(ctx, auth.ID) {
			continue
		}
		if pinnedAuthID != "" && auth.ID != pinnedAuthID {
			continue
		}
		if !eligibility.allows(auth, model) {
			continue
		}
		providerKey := canonicalSchedulingProvider(executorKeyFromAuth(auth))
		if _, ok := providerSet[providerKey]; !ok {
			continue
		}
		if model != "" && !m.authSupportsRouteModel(registryRef, auth, model) {
			continue
		}
		effectiveRetry := EffectiveRequestRetryLimit(auth, defaultRequestRetry)
		if attempt >= effectiveRetry {
			continue
		}
		checkModel := model
		if strings.TrimSpace(model) != "" {
			checkModel = m.selectionModelForAuth(auth, model)
		}
		if retryEligible, _ := retryRoundAvailabilityForAuthForRequest(ctx, auth, checkModel, now, clientHeaders...); retryEligible {
			return true
		}
	}
	return false
}

func (m *Manager) shouldRetryAfterError(err error, attempt int, providers []string, model string, maxWait time.Duration) (time.Duration, bool) {
	defaultRequestRetry, _, _ := m.retrySettings()
	return m.shouldRetryAfterErrorWithHomeRetryLimit(context.Background(), cliproxyexecutor.Options{}, err, attempt, providers, model, maxWait, -1, defaultRequestRetry)
}

// maxWait limits only positive cooldown waits between credential retry rounds.
// A non-positive value means no waiting: it does not disable same-round
// credential failover or an additional round that request-retry permits to start
// immediately. If every eligible credential still needs a positive cooldown,
// retry stops without waiting.
func (m *Manager) shouldRetryAfterErrorWithHomeRetryLimit(ctx context.Context, opts cliproxyexecutor.Options, err error, attempt int, providers []string, model string, maxWait time.Duration, homeRetryLimit int, defaultRequestRetry int) (time.Duration, bool) {
	return m.shouldRetryAfterErrorWithAttempted(ctx, opts, err, attempt, providers, model, maxWait, homeRetryLimit, defaultRequestRetry, nil)
}

func (m *Manager) shouldRetryAfterErrorWithAttempted(ctx context.Context, opts cliproxyexecutor.Options, err error, attempt int, providers []string, model string, maxWait time.Duration, homeRetryLimit int, defaultRequestRetry int, attempted map[string]struct{}) (time.Duration, bool) {
	if err == nil {
		return 0, false
	}
	var homeBusy *HomeConcurrencyBusyError
	if errors.As(err, &homeBusy) && homeBusy != nil {
		return 0, false
	}
	status := statusCodeFromError(err)
	if status == http.StatusOK {
		return 0, false
	}
	if isRequestInvalidError(err) || isRequestStopError(err) || isSchedulerRejectError(err) || isCredentialTerminatedError(err) {
		return 0, false
	}
	if m.HomeEnabled() {
		var cooldownErr *homeDispatchRetryAfterError
		if errors.As(err, &cooldownErr) && cooldownErr != nil {
			observeHomeCooldownRetryLimit(cooldownErr, &homeRetryLimit, pinnedAuthIDFromMetadata(opts.Metadata) == "")
		}
	}
	var exhausted *homeRetryRoundExhaustedError
	if m.HomeEnabled() && errors.As(err, &exhausted) && exhausted != nil {
		if !isRequestRetryRoundError(err) || !m.homeRetryAllowed(attempt, homeRetryLimit) {
			return 0, false
		}
		if exhausted.retryNow {
			return 0, true
		}
		if retryAfter := retryAfterFromError(err); retryAfter != nil {
			if isAntigravityRetryDelayCeilingExceeded(attemptProviderFromError(err), retryAfter) {
				return 0, false
			}
			if *retryAfter < 0 || (*retryAfter > 0 && (maxWait <= 0 || *retryAfter > maxWait)) {
				return 0, false
			}
			return *retryAfter, true
		}
		// Home will provide a cooldown error on the next round if all
		// credentials are still cooling down; otherwise retry immediately.
		return 0, true
	}
	if m.HomeEnabled() {
		if status != http.StatusTooManyRequests || !m.homeRetryAllowed(attempt, homeRetryLimit) {
			return 0, false
		}
		retryAfter := retryAfterFromError(err)
		if isAntigravityRetryDelayCeilingExceeded(attemptProviderFromError(err), retryAfter) {
			return 0, false
		}
		if retryAfter == nil || *retryAfter <= 0 || (maxWait <= 0 || *retryAfter > maxWait) {
			return 0, false
		}
		return *retryAfter, true
	}
	eligibility := authSelectionEligibilityForRequest(ctx, opts)
	pinnedAuthID := pinnedAuthIDFromMetadata(opts.Metadata)
	if committedID := committedAntigravityCredentialID(ctx); committedID != "" {
		if pinnedAuthID != "" && pinnedAuthID != committedID {
			return 0, false
		}
		pinnedAuthID = committedID
	}
	if filtered, restricted := m.filterSignedAntigravityFailoverProviders(ctx, providers); restricted {
		if len(filtered) == 0 {
			return 0, false
		}
		providers = filtered
	}
	if affinity, ok := m.Selector().(*SessionAffinitySelector); ok && affinity != nil && affinity.rebindNeverForModel(model) && !sessionAffinityOff(ctx) {
		var authErr *Error
		if errors.As(err, &authErr) && authErr != nil && authErr.Code == "session_auth_unavailable" {
			return 0, false
		}
		if boundAuthID, present := affinity.peekRequestBinding(providers, model, opts); present {
			if boundAuthID == "" || (pinnedAuthID != "" && pinnedAuthID != boundAuthID) {
				return 0, false
			}
			if shouldRebindSessionAffinityOnError(resultErrorFromError(err)) {
				return 0, false
			}
			pinnedAuthID = boundAuthID
		}
	}
	if !isRequestRetryRoundError(err) || !m.retryAllowedForRequest(ctx, attempt, providers, model, eligibility, pinnedAuthID, defaultRequestRetry, opts.Headers) {
		return 0, false
	}
	wait, found := m.closestCooldownWaitWithAttemptedForRequest(ctx, providers, model, attempt, eligibility, pinnedAuthID, defaultRequestRetry, status, attempted, opts.Headers)
	if found {
		if wait > 0 && (maxWait <= 0 || wait > maxWait) {
			return 0, false
		}
		return wait, true
	}
	if retryAfter := retryAfterFromError(err); retryAfter != nil {
		if *retryAfter < 0 || (*retryAfter > 0 && (maxWait <= 0 || *retryAfter > maxWait)) {
			return 0, false
		}
		return *retryAfter, true
	}
	return 0, true
}

func (m *Manager) homeRetryAllowed(attempt int, retryLimit int) bool {
	if m == nil || !m.HomeEnabled() || attempt < 0 {
		return false
	}
	if retryLimit < 0 {
		retryLimit = int(m.requestRetry.Load())
		if retryLimit < 0 {
			retryLimit = 0
		}
	}
	return attempt < retryLimit
}

func (m *Manager) observeHomeRetryLimit(auth *Auth, selection *HomeDispatchSelection, retryLimit *int) {
	if m == nil || retryLimit == nil {
		return
	}
	if selection != nil && selection.hasRequestRetry {
		*retryLimit = selection.requestRetry
		return
	}
	if auth == nil {
		return
	}
	limit := EffectiveRequestRetryLimit(auth, int(m.requestRetry.Load()))
	if *retryLimit < 0 || limit > *retryLimit {
		*retryLimit = limit
	}
}

func observeHomeCooldownRetryLimit(cooldown *homeDispatchRetryAfterError, retryLimit *int, acceptRemoteRetryLimit bool) {
	if cooldown == nil || retryLimit == nil || !acceptRemoteRetryLimit {
		return
	}
	if remoteLimit, ok := cooldown.RequestRetryLimit(); ok {
		*retryLimit = remoteLimit
	}
}

func isCredentialRetryRoundStatus(status int) bool {
	switch status {
	case http.StatusForbidden,
		http.StatusRequestTimeout,
		http.StatusTooManyRequests,
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func isRequestRetryRoundError(err error) bool {
	if err == nil {
		return false
	}
	if !isCredentialScopedError(err) && strings.EqualFold(strings.TrimSpace(errorCodeFromError(err)), transientTransportErrorCode) {
		return true
	}
	return isCredentialRetryRoundStatus(statusCodeFromError(err)) || isTransientTransportError(err)
}

// cooldownWaitJitterCap bounds the random jitter added to cooldown waits so a
// long wait is never extended by more than this amount.
const cooldownWaitJitterCap = 2 * time.Second

// jitteredCooldownWait adds a small random delay to a cooldown wait so
// concurrent requests waiting on the same recovery deadline do not wake in
// lockstep and stampede the first credential that recovers. The jitter never
// pushes the total wait past maxWait, which callers have already enforced as
// the retry ceiling; maxWait <= 0 is reserved for immediate retries.
func jitteredCooldownWait(wait, maxWait time.Duration) time.Duration {
	if wait <= 0 {
		return wait
	}
	jitterRange := wait / 4
	if jitterRange > cooldownWaitJitterCap {
		jitterRange = cooldownWaitJitterCap
	}
	if maxWait > 0 && jitterRange > maxWait-wait {
		jitterRange = maxWait - wait
	}
	if jitterRange <= 0 {
		return wait
	}
	return wait + rand.N(jitterRange)
}

func waitForCooldown(ctx context.Context, wait, maxWait time.Duration) error {
	if wait <= 0 {
		return nil
	}
	timer := time.NewTimer(jitteredCooldownWait(wait, maxWait))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// List returns all auth entries currently known by the manager.
func (m *Manager) List() []*Auth {
	m.mu.RLock()
	defer m.mu.RUnlock()
	list := make([]*Auth, 0, len(m.auths))
	for _, auth := range m.auths {
		list = append(list, auth.Clone())
	}
	return list
}

// IDsByProvider returns matching credential IDs without cloning unrelated auth state.
func (m *Manager) IDsByProvider(provider string) []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var ids []string
	for id, auth := range m.auths {
		if auth.Provider == provider {
			ids = append(ids, id)
		}
	}
	return ids
}

// GetByID retrieves an auth entry by its ID.
func (m *Manager) GetByID(id string) (*Auth, bool) {
	if id == "" {
		return nil, false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	auth, ok := m.auths[id]
	if !ok {
		return nil, false
	}
	return auth.Clone(), true
}

// PublishIfRegistrationCurrent serializes the final model-registration
// publication against identity mutations for this auth, then calls publish
// only if the manager still holds auth with the same model-registration
// inputs. It does not persist or clone auth state. publish must be fast and
// must not re-enter the manager.
func (m *Manager) PublishIfRegistrationCurrent(id string, registrationEpoch uint64, prefix, provider string, disabled bool, authKind string, attributes map[string]string, publish func() bool) bool {
	if m == nil || id == "" || publish == nil {
		return false
	}
	releaseMutation := m.lockAuthMutation(id)
	defer releaseMutation()
	m.mu.RLock()
	current, ok := m.auths[id]
	matches := ok && current != nil && modelRegistrationInputsMatch(current, registrationEpoch, prefix, provider, disabled, authKind, attributes)
	m.mu.RUnlock()
	if !matches {
		return false
	}
	return publish()
}

// PublishIfRegistrationCurrentContext serializes the final model-registration
// publication against identity mutations for this auth while honoring ctx
// cancellation during lock acquisition, then calls publish with a cloned
// snapshot of the manager's current auth only if the manager still holds auth
// with the same model-registration inputs. publish must be fast and must not
// re-enter the manager.
func (m *Manager) PublishIfRegistrationCurrentContext(ctx context.Context, id string, registrationEpoch uint64, prefix, provider string, disabled bool, authKind string, attributes map[string]string, publish func(current *Auth) bool) bool {
	if m == nil || id == "" || publish == nil {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return false
	}
	releaseMutation, errMutation := m.lockAuthMutationContext(ctx, id)
	if errMutation != nil {
		return false
	}
	defer releaseMutation()
	if ctx.Err() != nil {
		return false
	}
	m.mu.RLock()
	current, ok := m.auths[id]
	var snapshot *Auth
	if ok && current != nil && modelRegistrationInputsMatch(current, registrationEpoch, prefix, provider, disabled, authKind, attributes) {
		snapshot = current.Clone()
	}
	m.mu.RUnlock()
	if snapshot == nil {
		return false
	}
	return publish(snapshot)
}

// UpdateIfRegistrationCurrent applies a plugin-returned auth update only
// while the manager still holds the exact registration inputs the plugin
// computation started from. It prevents an old plugin result from adopting
// a removed or re-registered identity merely because its zero registration
// epoch would otherwise inherit the current epoch during Update.
func (m *Manager) UpdateIfRegistrationCurrent(ctx context.Context, base *Auth, updated *Auth) (*Auth, bool, error) {
	if m == nil || base == nil || updated == nil || base.ID == "" || updated.ID != base.ID {
		return nil, false, nil
	}
	releaseMutation, errMutation := m.lockAuthMutationContext(ctx, base.ID)
	if errMutation != nil {
		return nil, false, errMutation
	}
	defer releaseMutation()
	m.mu.RLock()
	current, ok := m.auths[base.ID]
	matches := ok && current != nil && modelRegistrationInputsMatch(current, base.RegistrationEpoch, base.Prefix, base.Provider, base.Disabled || base.Status == StatusDisabled, base.AuthKind(), base.Attributes)
	m.mu.RUnlock()
	if !matches {
		return nil, false, nil
	}
	committedAuth, didCommit, persistCooldown, errUpdate := m.updateInternalLocked(ctx, nil, updated, updateModeReplace)
	releaseMutation()
	if errUpdate == nil && didCommit && committedAuth != nil {
		m.finishAuthUpdate(ctx, committedAuth, persistCooldown)
	}
	return committedAuth, errUpdate == nil && didCommit && committedAuth != nil, errUpdate
}

func modelRegistrationInputsMatch(current *Auth, registrationEpoch uint64, prefix, provider string, disabled bool, authKind string, attributes map[string]string) bool {
	if current == nil {
		return false
	}
	currentDisabled := current.Disabled || current.Status == StatusDisabled
	return current.RegistrationEpoch == registrationEpoch &&
		current.Prefix == prefix &&
		current.Provider == provider &&
		currentDisabled == disabled &&
		current.AuthKind() == authKind &&
		maps.Equal(current.Attributes, attributes)
}

// GetExecutionSessionAuthByID retrieves a Home runtime auth scoped to an execution session.
func (m *Manager) GetExecutionSessionAuthByID(sessionID string, authID string) (*Auth, bool) {
	sessionID = strings.TrimSpace(sessionID)
	authID = strings.TrimSpace(authID)
	if m == nil || sessionID == "" || authID == "" {
		return nil, false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	sessionAuths := m.homeRuntimeAuths[sessionID]
	auth := sessionAuths[authID]
	if auth == nil {
		return nil, false
	}
	return auth.Clone(), true
}

func canonicalSchedulingProvider(key string) string {
	lower := strings.ToLower(strings.TrimSpace(key))
	switch lower {
	case "kimi.com":
		return "kimi"
	case "kimi.ai":
		return "kimi-ai"
	default:
		return lower
	}
}

func (m *Manager) executorLocked(provider string) (ProviderExecutor, bool) {
	provider = strings.TrimSpace(provider)
	if provider == "" {
		return nil, false
	}

	executor, okExecutor := m.executors[provider]
	if !okExecutor {
		lowerProvider := strings.ToLower(provider)
		if lowerProvider != provider {
			executor, okExecutor = m.executors[lowerProvider]
		}
	}
	if !okExecutor {
		switch strings.ToLower(provider) {
		case "kimi-ai", "kimi.ai", "kimi.com":
			executor, okExecutor = m.executors["kimi"]
		}
	}
	if !okExecutor || executor == nil {
		return nil, false
	}
	return executor, true
}

// Executor returns the registered provider executor for a provider key.
func (m *Manager) Executor(provider string) (ProviderExecutor, bool) {
	if m == nil {
		return nil, false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.executorLocked(provider)
}

// CloseExecutionSession asks all registered executors to release the supplied execution session.
func (m *Manager) CloseExecutionSession(sessionID string) {
	sessionID = strings.TrimSpace(sessionID)
	if m == nil || sessionID == "" {
		return
	}

	m.mu.Lock()
	var selections []*HomeDispatchSelection
	if sessionID == CloseAllExecutionSessionsID {
		m.clearHomeRuntimeAuthsLocked()
		selections = m.takeAllHomeSessionSelectionsLocked()
		m.clearHomeSessionLocks()
	} else {
		m.clearHomeRuntimeAuthsForSessionLocked(sessionID)
		selections = m.takeHomeSessionSelectionsLocked(sessionID)
		m.homeSessionLocks.Delete(sessionID)
	}
	executors := make([]ProviderExecutor, 0, len(m.executors))
	for _, exec := range m.executors {
		executors = append(executors, exec)
	}
	m.mu.Unlock()

	for _, selection := range selections {
		selection.End("session_closed")
	}
	for i := range executors {
		if closer, ok := executors[i].(ExecutionSessionCloser); ok && closer != nil {
			closer.CloseExecutionSession(sessionID)
		}
	}
}

// useSchedulerFastPath reports whether the built-in scheduler may pick. The
// scheduler does not know about manual preferences, so a request whose profile
// prefers a credential takes the selector path.
func (m *Manager) useSchedulerFastPath(ctx context.Context) bool {
	if m == nil || m.scheduler == nil || len(routingProfileFromContext(ctx).preferredAccounts()) > 0 {
		return false
	}
	return isBuiltInSelector(m.Selector())
}

func shouldRetrySchedulerPick(err error) bool {
	if err == nil {
		return false
	}
	var authErr *Error
	if !errors.As(err, &authErr) || authErr == nil {
		return false
	}
	return authErr.Code == "auth_not_found" || authErr.Code == "auth_unavailable"
}

func (m *Manager) shouldRetrySchedulerPick(err error, beforeVersion uint64) bool {
	if m == nil || m.scheduler == nil || err == nil {
		return false
	}
	syncedVer := m.syncedVersion.Load()
	if syncedVer > beforeVersion {
		// A concurrent sync completed while this pick was in-flight; allow one bounded retry.
		return true
	}
	currentVer := m.currentVersion()
	if currentVer == syncedVer {
		return false
	}
	var cooldownErr *modelCooldownError
	if errors.As(err, &cooldownErr) {
		return m.checkAndSyncScheduler()
	}
	if !shouldRetrySchedulerPick(err) {
		return false
	}
	return m.checkAndSyncScheduler()
}

func (m *Manager) checkAndSyncScheduler() bool {
	m.syncSchedulerMu.Lock()
	defer m.syncSchedulerMu.Unlock()
	currentVer := m.currentVersion()
	if currentVer == m.syncedVersion.Load() {
		// Another goroutine already completed sync for this version; allow retry.
		return true
	}
	if !m.schedulerNeedsSync() {
		m.advanceSyncedVersion(currentVer)
		return true
	}
	m.syncSchedulerFromSnapshot(m.snapshotAuths())
	if !m.schedulerNeedsSync() {
		m.advanceSyncedVersion(currentVer)
	}
	return true
}

func (m *Manager) schedulerNeedsSync() bool {
	if m == nil || m.scheduler == nil {
		return false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.scheduler.needsSyncFromMap(m.auths)
}

func (m *Manager) advanceSyncedVersion(version uint64) {
	for {
		cur := m.syncedVersion.Load()
		if cur >= version || m.syncedVersion.CompareAndSwap(cur, version) {
			break
		}
	}
}

func (m *Manager) routeAwareSelectionRequired(auth *Auth, routeModel string) bool {
	if auth == nil || strings.TrimSpace(routeModel) == "" {
		return false
	}
	if m.usesPublishedModelRoutes(auth) {
		if isCopilotAuth(auth) {
			// Copilot's suffix validation and exact plugin routes require per-credential selection.
			return true
		}
		registryRef := registry.GetGlobalRegistry()
		route := publishedModelRouteForAuth(registryRef, auth, routeModel)
		if route.ID == "" {
			// An exact route with a suffix can still put this credential in the base-model shard.
			return slices.ContainsFunc(registryRef.GetModelsForClient(auth.ID), func(model *registry.ModelInfo) bool {
				return model != nil && sameCanonicalModelKey(model.ID, routeModel)
			})
		}
		if route.SourceModelID != "" {
			// The base-model shard can handle routes whose public and state keys agree.
			return thinking.ParseSuffix(route.ID).HasSuffix || !sameCanonicalModelKey(route.SourceModelID, routeModel)
		}
	}
	return !sameCanonicalModelKey(m.selectionModelForAuth(auth, routeModel), routeModel)
}

func requestAwareCredSelectionRequired(ctx context.Context, auth *Auth, clientHeaders ...http.Header) bool {
	if auth == nil || !IsCodexUseSIWC(auth) {
		return false
	}
	return !IsCodexUseSIWCForRequest(ctx, auth, clientHeaders...)
}

func setAntigravityKeepaliveMetadata(opts *cliproxyexecutor.Options, isKeepalive bool) {
	if opts == nil {
		return
	}
	if isKeepalive {
		opts.EnsureMetadata()
		opts.Metadata[antigravityKeepaliveMetadataKey] = true
		return
	}
	if opts.Metadata != nil {
		delete(opts.Metadata, antigravityKeepaliveMetadataKey)
	}
}

func isUnboundKeepaliveError(err error) bool {
	if err == nil {
		return false
	}
	var authErr *Error
	return errors.As(err, &authErr) && authErr != nil && authErr.Code == "auth_not_found" && authErr.HTTPStatus == http.StatusNotFound
}

func (m *Manager) rejectUnboundAntigravityKeepalive(providers []string, opts cliproxyexecutor.Options) error {
	if isCountTokensOperationMetadata(opts.Metadata) {
		return nil
	}
	if !cliproxysession.IsAntigravityPromptCacheKeepalivePayload(opts.OriginalRequest) {
		return nil
	}
	if !hasAntigravityProvider(providers) {
		return nil
	}
	if _, hasAffinity := m.Selector().(*SessionAffinitySelector); hasAffinity {
		return nil
	}
	return unboundKeepaliveError()
}

func (m *Manager) pickNextLegacy(ctx context.Context, provider, model string, opts cliproxyexecutor.Options, tried map[string]struct{}) (*Auth, ProviderExecutor, error) {
	if m.HomeEnabled() {
		clearSchedulerSelectionID(opts.Metadata)
		auth, exec, _, err := m.pickNextViaHome(ctx, model, opts, tried)
		return auth, exec, err
	}
	ctx = m.ensureRoutingProfile(ctx)
	if errKeepalive := m.rejectUnboundAntigravityKeepalive([]string{provider}, opts); errKeepalive != nil {
		return nil, nil, errKeepalive
	}

	opts.EnsureMetadata()
	clearSchedulerSelectionID(opts.Metadata)
	opts.Metadata[cliproxyexecutor.SessionAffinityProviderMetadataKey] = provider
	setAntigravityKeepaliveMetadata(&opts, !isCountTokensOperationMetadata(opts.Metadata) && cliproxysession.IsAntigravityPromptCacheKeepalivePayload(opts.OriginalRequest) && hasAntigravityProvider([]string{provider}))

	pinnedAuthID := pinnedAuthIDFromMetadata(opts.Metadata)
	eligibility := authSelectionEligibilityForRequest(ctx, opts)
	pluginScheduler, schedulerAcross := m.snapshotPluginScheduler()
	pluginSchedulerActive := isPluginSchedulerActive(pluginScheduler)
	sessionBindingAdvisor := snapshotSessionBindingAdvisor(pluginScheduler)
	sessionBindingRestorer := snapshotSessionBindingRestorer(pluginScheduler)

	m.mu.RLock()
	selector := m.selector
	selectorGen := m.selectorGeneration.Load()
	opts.Metadata[cliproxyexecutor.SessionAffinityModelMetadataKey] = selectionArgForSelector(selector, model)
	executor, okExecutor := m.executorLocked(provider)
	if !okExecutor {
		m.mu.RUnlock()
		return nil, nil, &Error{Code: "executor_not_found", Message: "executor not registered"}
	}
	candidates := make([]*Auth, 0, len(m.auths))
	modelKey := strings.TrimSpace(model)
	// Always use base model name (without thinking suffix) for auth matching.
	if modelKey != "" {
		parsed := thinking.ParseSuffix(modelKey)
		if parsed.ModelName != "" {
			modelKey = strings.TrimSpace(parsed.ModelName)
		}
	}
	registryRef := registry.GetGlobalRegistry()
	targetKey := canonicalSchedulingProvider(provider)
	affinitySelector, hasAffinity := selector.(*SessionAffinitySelector)
	trackTransientAffinity := hasAffinity && affinitySelector != nil && (affinitySelector.rebindOnQuotaOnly || affinitySelector.rebindNeverForModel(model))
	_, weighted := selector.(*WeightedRoundRobinSelector)
	if hasAffinity && affinitySelector != nil {
		_, weighted = affinitySelector.fallback.(*WeightedRoundRobinSelector)
	}
	trackPinnedAccounting := pinnedAuthID != "" && weighted
	var accountingCandidates, affinityCandidates []*Auth
	if trackTransientAffinity {
		affinityCandidates = make([]*Auth, 0, len(m.auths))
	}
	skippedImageGenDisabled := false
	for _, candidate := range m.auths {
		if isAuthDisabled(candidate) || canonicalSchedulingProvider(executorKeyFromAuth(candidate)) != targetKey {
			continue
		}
		if !trackPinnedAccounting && pinnedAuthID != "" && candidate.ID != pinnedAuthID {
			continue
		}
		if !eligibility.allows(candidate, model) {
			if eligibility.disallowsForImageGeneration(candidate) && (modelKey == "" || m.authSupportsRouteModel(registryRef, candidate, model)) {
				skippedImageGenDisabled = true
			}
			continue
		}
		if modelKey != "" && !m.authSupportsRouteModel(registryRef, candidate, model) {
			continue
		}
		_, used := tried[candidate.ID]
		// Pinning restricts selection, not the eligible pool used for accounting.
		if trackPinnedAccounting && !used {
			accountingCandidates = append(accountingCandidates, candidate)
		}
		if pinnedAuthID != "" && candidate.ID != pinnedAuthID {
			continue
		}
		if trackTransientAffinity {
			affinityCandidates = append(affinityCandidates, candidate)
		}
		if used {
			continue
		}
		candidates = append(candidates, candidate)
	}
	isAntigravityKeepalive := !isCountTokensOperationMetadata(opts.Metadata) && cliproxysession.IsAntigravityPromptCacheKeepalivePayload(opts.OriginalRequest) && hasAntigravityProvider([]string{provider})
	canInspectUnavailableAffinity := hasAffinity && affinitySelector != nil && (affinitySelector.rebindNeverForModel(model) || isAntigravityKeepalive) && (!pluginSchedulerActive || isAntigravityKeepalive)
	if len(candidates) == 0 && !canInspectUnavailableAffinity {
		m.mu.RUnlock()
		return nil, nil, eligibility.noCandidateError(tried, skippedImageGenDisabled)
	}
	now := time.Now()
	var (
		available       []*Auth
		selectorAuths   []*Auth
		errNewSelection error
		errAvailable    error
	)
	if len(candidates) > 0 {
		available, selectorAuths, errNewSelection, errAvailable = m.availableAuthsForSelector(ctx, selector, candidates, provider, model, opts, now, schedulerAcross, pinnedAuthID == "")
		if errAvailable != nil && !canInspectUnavailableAffinity {
			m.mu.RUnlock()
			errAvailable = m.resolvePoolRecovery(errAvailable)
			m.warnLogAuthUnavailable(ctx, []string{provider}, model, opts, tried, errAvailable)
			return nil, nil, errAvailable
		}
	}
	var accountingAuths []*Auth
	if trackPinnedAccounting && len(candidates) > 0 && errAvailable == nil {
		// The accounting pool mirrors a pinned execution, which skips the quota reserve.
		fullAvailable, _, _, errAccounting := m.availableAuthsForSelector(ctx, selector, accountingCandidates, provider, model, opts, now, true, false)
		if errAccounting != nil {
			m.mu.RUnlock()
			return nil, nil, m.resolvePoolRecovery(errAccounting)
		}
		accountingAuths = fullAvailable
	}
	affinitySnapshots := cloneAuthSlice(affinityCandidates)
	m.mu.RUnlock()
	// The pool's recovery is replayed without m.mu (resolvePoolRecovery).
	replayed := isPendingPoolRecovery(errAvailable) || isPendingPoolRecovery(errNewSelection)
	errAvailable = m.resolvePoolRecovery(errAvailable)
	errNewSelection = m.resolvePoolRecovery(errNewSelection)

	var (
		selected *Auth
		handled  bool
		excluded map[string]struct{}
		errPick  error
	)
	if !isAntigravityKeepalive {
		selected, handled, excluded, errPick = m.pickViaPluginScheduler(ctx, pluginScheduler, provider, []string{provider}, model, opts, tried, available)
	}
	effectiveTried := mergeTriedAuthIDs(tried, excluded)
	if errPick != nil {
		m.warnLogAuthUnavailable(ctx, []string{provider}, model, opts, effectiveTried, errPick)
		return nil, nil, errPick
	}
	if !handled {
		if len(excluded) > 0 {
			candidates = filterAuthsExcluding(candidates, excluded)
			accountingCandidates = filterAuthsExcluding(accountingCandidates, excluded)
			affinityCandidates = filterAuthsExcluding(affinityCandidates, excluded)
			if len(candidates) == 0 {
				return nil, nil, &Error{Code: "auth_not_found", Message: "no auth available"}
			}
			now = time.Now()
			m.mu.RLock()
			_, selectorAuths, errNewSelection, errAvailable = m.availableAuthsForSelector(ctx, selector, candidates, provider, model, opts, now, schedulerAcross, pinnedAuthID == "")
			if errAvailable != nil {
				m.mu.RUnlock()
				errAvailable = m.resolvePoolRecovery(errAvailable)
				m.warnLogAuthUnavailable(ctx, []string{provider}, model, opts, effectiveTried, errAvailable)
				return nil, nil, errAvailable
			}
			if trackPinnedAccounting {
				fullAvailable, _, _, errAccounting := m.availableAuthsForSelector(ctx, selector, accountingCandidates, provider, model, opts, now, true, false)
				if errAccounting != nil {
					m.mu.RUnlock()
					return nil, nil, m.resolvePoolRecovery(errAccounting)
				}
				accountingAuths = fullAvailable
			} else {
				accountingAuths = nil
			}
			affinitySnapshots = cloneAuthSlice(affinityCandidates)
			m.mu.RUnlock()
			replayed = isPendingPoolRecovery(errNewSelection)
			errNewSelection = m.resolvePoolRecovery(errNewSelection)
		}
		transientAuthIDs := m.transientlyUnavailableSessionAffinityAuthIDs(ctx, selector, affinitySnapshots, model, opts, now)
		selectorCtx := selectorContextForAvailableAuths(ctx, selector, model)
		if pinnedAuthID != "" {
			// A pinned credential serves an existing binding, so the quota reserve does not apply.
			selectorCtx = withQuotaReserveSkipped(selectorCtx)
		}
		if errNewSelection != nil {
			selectorCtx = withQuotaReserveExhaustedError(selectorCtx, errNewSelection)
		}
		selectorCtx = withSessionAffinityTransientAuthIDs(selectorCtx, transientAuthIDs)
		if sessionBindingAdvisor != nil {
			selectorCtx = withSessionBindingAdvisor(selectorCtx, sessionBindingAdvisor)
		}
		if sessionBindingRestorer != nil {
			selectorCtx = withSessionBindingRestorer(selectorCtx, sessionBindingRestorer)
			selectorCtx = withSessionBindingRestoreLiveEvaluator(selectorCtx, &sessionBindingRestoreLiveEvaluator{
				isSelectorCurrent: func() bool {
					return m.selectorGeneration.Load() == selectorGen
				},
				refreshCandidates: func(checkNow time.Time) ([]*Auth, []*Auth, map[string]struct{}, error, error) {
					m.mu.RLock()
					liveCandidates := make([]*Auth, 0, len(m.auths))
					liveAffinity := make([]*Auth, 0, len(m.auths))
					for _, cand := range m.auths {
						if cand == nil || isAuthDisabled(cand) || canonicalSchedulingProvider(executorKeyFromAuth(cand)) != targetKey {
							continue
						}
						if !eligibility.allows(cand, model) {
							continue
						}
						if modelKey != "" && !m.authSupportsRouteModel(registryRef, cand, model) {
							continue
						}
						liveAffinity = append(liveAffinity, cand)
						if _, used := effectiveTried[cand.ID]; used {
							continue
						}
						liveCandidates = append(liveCandidates, cand)
					}
					affinityCopy := cloneAuthSlice(liveAffinity)
					if len(liveCandidates) == 0 {
						m.mu.RUnlock()
						freshTransient := m.transientlyUnavailableSessionAffinityAuthIDs(ctx, selector, affinityCopy, model, opts, checkNow)
						return nil, affinityCopy, freshTransient, nil, &Error{Code: "auth_not_found", Message: "no auth available"}
					}
					_, freshSelectorAuths, freshNewSelection, errFresh := m.availableAuthsForSelector(ctx, selector, liveCandidates, provider, model, opts, checkNow, schedulerAcross, pinnedAuthID == "")
					m.mu.RUnlock()
					freshTransient := m.transientlyUnavailableSessionAffinityAuthIDs(ctx, selector, affinityCopy, model, opts, checkNow)
					if errFresh != nil {
						return nil, affinityCopy, freshTransient, nil, m.resolvePoolRecovery(errFresh)
					}
					return freshSelectorAuths, affinityCopy, freshTransient, m.resolvePoolRecovery(freshNewSelection), nil
				},
			})
		}
		if accountingAuths != nil {
			selectorCtx = context.WithValue(selectorCtx, weightedAccountingPoolKey{}, accountingAuths)
		}
		selected, errPick = selector.Pick(selectorCtx, provider, selectionArgForSelector(selector, model), opts, selectorAuths)
		if errPick != nil {
			if isAuthNotFoundError(errPick) && !isUnboundKeepaliveError(errPick) {
				if errAvailable != nil {
					errPick = errAvailable
				} else if len(candidates) == 0 {
					errPick = &Error{Code: "auth_not_found", Message: "no auth available"}
				}
			} else if replayed {
				recovery := errAvailable
				if recovery == nil {
					recovery = errNewSelection
				}
				errPick = withSessionRecovery(errPick, recovery, now)
			}
			if isBuiltInSelector(selector) {
				errPick = restoreModelCooldownErrorModel(errPick, model)
			}
			m.warnLogAuthUnavailable(ctx, []string{provider}, model, opts, effectiveTried, errPick)
			return nil, nil, errPick
		}
	}
	if selected == nil {
		return nil, nil, &Error{Code: "auth_not_found", Message: "selector returned no auth"}
	}
	authCopy := selected.Clone()
	if !selected.indexAssigned {
		m.mu.Lock()
		if current := m.auths[authCopy.ID]; current != nil && !current.indexAssigned {
			current.EnsureIndex()
			authCopy = current.Clone()
		}
		m.mu.Unlock()
	}
	return authCopy, executor, nil
}

// withDirectSelectionCallerScope scopes the session bindings of a direct
// selection by its client key, as the handler execution paths do
// (CallerScopeMetadataKey from userApiKey), when its options carry no caller
// scope: Codex search, live and realtime, and Muse Code select an auth without
// the handler metadata. The scope goes into a copy of the metadata, so options
// the caller reuses for another client key do not carry this key's scope.
func withDirectSelectionCallerScope(ctx context.Context, opts cliproxyexecutor.Options) cliproxyexecutor.Options {
	if sessionMetadataString(opts.Metadata, cliproxyexecutor.CallerScopeMetadataKey) != "" {
		return opts
	}
	if callerScope := cliproxysession.CallerScope(clientAPIKeyFromContext(ctx)); callerScope != "" {
		opts.Metadata = cloneRequestMetadata(opts.Metadata)
		opts.Metadata[cliproxyexecutor.CallerScopeMetadataKey] = callerScope
	}
	return opts
}

// SelectAuth selects one credential through the configured scheduling strategy.
// It does not execute or alter the selected credential's result state.
func (m *Manager) SelectAuth(ctx context.Context, provider, model string, opts cliproxyexecutor.Options) (*Auth, error) {
	return m.SelectAuthExcluding(ctx, provider, model, opts, nil)
}

// SelectAuthExcluding selects one credential through the configured scheduling strategy
// while excluding any credential IDs present in tried.
func (m *Manager) SelectAuthExcluding(ctx context.Context, provider, model string, opts cliproxyexecutor.Options, tried map[string]struct{}) (*Auth, error) {
	if m != nil && m.HomeEnabled() {
		return nil, &Error{Code: "home_unavailable", Message: "legacy auth selection is unavailable while Home is enabled", HTTPStatus: http.StatusServiceUnavailable}
	}
	ctx, errDisabled := m.refuseDisabledSelection(ctx, provider, opts)
	if errDisabled != nil {
		return nil, errDisabled
	}
	opts = withDirectSelectionCallerScope(ctx, opts)
	ctx = m.withCodexClientRequest(ctx, isOpenAIImageExecutionOptions(opts), true, opts.Headers)
	selected, _, errPick := m.pickNextLegacy(ctx, provider, model, opts, tried)
	if errPick != nil {
		return nil, unwrapExecutionBoundaryError(errPick)
	}
	if m.HomeEnabled() {
		return nil, &Error{Code: "home_unavailable", Message: "legacy auth selection is unavailable while Home is enabled", HTTPStatus: http.StatusServiceUnavailable}
	}
	return selected, nil
}

// MaxRetryCredentials returns the configured per-request credential retry cap (0 means unlimited).
func (m *Manager) MaxRetryCredentials() int {
	if m == nil {
		return 0
	}
	return int(m.maxRetryCredentials.Load())
}

// SelectAuthByKind selects one credential of the required kind through the
// configured scheduling strategy. Credentials of other kinds are skipped.
func (m *Manager) SelectAuthByKind(ctx context.Context, provider, model, requiredKind string, opts cliproxyexecutor.Options) (*Auth, error) {
	if m != nil && m.HomeEnabled() {
		return nil, &Error{Code: "home_unavailable", Message: "legacy auth selection is unavailable while Home is enabled", HTTPStatus: http.StatusServiceUnavailable}
	}
	requiredKind = normalizeAuthKind(requiredKind)
	if requiredKind == "" {
		return nil, &Error{Code: "invalid_auth_kind", Message: "required auth kind is invalid", HTTPStatus: http.StatusBadRequest}
	}
	ctx, errDisabled := m.refuseDisabledSelection(ctx, provider, opts)
	if errDisabled != nil {
		return nil, errDisabled
	}
	opts = withDirectSelectionCallerScope(ctx, opts)

	selectionCtx := withRequiredAuthKind(m.withCodexClientRequest(ctx, isOpenAIImageExecutionOptions(opts), true, opts.Headers), requiredKind)
	selected, _, errPick := m.pickNextLegacy(selectionCtx, provider, model, opts, nil)
	if errPick != nil {
		return nil, unwrapExecutionBoundaryError(errPick)
	}
	if selected == nil {
		return nil, &Error{Code: "auth_not_found", Message: "selector returned no auth"}
	}
	if m.HomeEnabled() {
		return nil, &Error{Code: "home_unavailable", Message: "legacy auth selection is unavailable while Home is enabled", HTTPStatus: http.StatusServiceUnavailable}
	}
	return selected, nil
}

// SelectAuthWithCredentialPolicy selects one local credential allowed by a fixed policy.
func (m *Manager) SelectAuthWithCredentialPolicy(ctx context.Context, provider, model, policy string, opts cliproxyexecutor.Options) (*Auth, error) {
	if m != nil && m.HomeEnabled() {
		return nil, &Error{Code: "home_unavailable", Message: "legacy auth selection is unavailable while Home is enabled", HTTPStatus: http.StatusServiceUnavailable}
	}
	policy, valid := NormalizeCredentialPolicy(policy)
	if !valid || policy == "" {
		return nil, &Error{Code: "invalid_credential_policy", Message: "credential policy is invalid", HTTPStatus: http.StatusBadRequest}
	}
	ctx, errDisabled := m.refuseDisabledSelection(ctx, provider, opts)
	if errDisabled != nil {
		return nil, errDisabled
	}
	opts = withDirectSelectionCallerScope(ctx, opts)
	selectionCtx := withCredentialPolicy(m.withCodexClientRequest(ctx, isOpenAIImageExecutionOptions(opts), true, opts.Headers), policy)
	selected, _, errPick := m.pickNextLegacy(selectionCtx, provider, model, opts, nil)
	if errPick != nil {
		return nil, unwrapExecutionBoundaryError(errPick)
	}
	if selected == nil || !CredentialPolicyAllows(policy, selected) {
		return nil, &Error{Code: "auth_not_found", Message: "selector returned no eligible auth"}
	}
	if m.HomeEnabled() {
		return nil, &Error{Code: "home_unavailable", Message: "legacy auth selection is unavailable while Home is enabled", HTTPStatus: http.StatusServiceUnavailable}
	}
	return selected, nil
}

// SelectHomeAuthWithCredentialPolicy selects a policy-constrained Home dispatch while retaining its execution scope.
func (m *Manager) SelectHomeAuthWithCredentialPolicy(ctx context.Context, provider, model, policy string, opts cliproxyexecutor.Options) (*HomeDispatchSelection, error) {
	policy, valid := NormalizeCredentialPolicy(policy)
	if !valid || policy == "" {
		return nil, &Error{Code: "invalid_credential_policy", Message: "credential policy is invalid", HTTPStatus: http.StatusBadRequest}
	}
	if m == nil || !m.HomeEnabled() {
		return nil, &Error{Code: "home_unavailable", Message: "home control center unavailable", HTTPStatus: http.StatusServiceUnavailable}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	selectionCtx := withCredentialPolicy(m.withCodexClientRequest(ctx, isOpenAIImageExecutionOptions(opts), true, opts.Headers), policy)
	homeAuthCount := homeAuthCountFromMetadata(opts.Metadata)
	tried := make(map[string]struct{})
	for {
		selectionOpts := withHomeAuthCount(opts, homeAuthCount)
		selectionOpts = withHomeExcludedAuthIDs(selectionOpts, tried)
		selection, errSelection := m.pickHomeDispatchSelection(selectionCtx, model, selectionOpts)
		if errSelection != nil {
			return nil, errSelection
		}
		providerMatches := strings.TrimSpace(provider) == "" || strings.EqualFold(strings.TrimSpace(selection.Provider), strings.TrimSpace(provider))
		policyMatches := CredentialPolicyAllows(policy, selection.Auth)
		if providerMatches && policyMatches {
			return selection, nil
		}

		authID := ""
		if selection.Auth != nil {
			authID = strings.TrimSpace(selection.Auth.ID)
		}
		reason := "credential_policy_mismatch"
		if !providerMatches {
			reason = "provider_mismatch"
		}
		if errEnd := m.endHomeSelectionBeforeRedispatch(selectionCtx, selection, reason); errEnd != nil {
			return nil, errEnd
		}
		if authID == "" {
			return nil, &Error{Code: "auth_not_found", Message: "selected auth has no ID"}
		}
		if _, alreadyTried := tried[authID]; alreadyTried {
			return nil, &Error{Code: "auth_not_found", Message: "selector repeatedly returned an ineligible auth"}
		}
		tried[authID] = struct{}{}
		homeAuthCount++
	}
}

// SelectHomeAuthByKind selects a Home dispatch while retaining its execution scope.
func (m *Manager) SelectHomeAuthByKind(ctx context.Context, provider string, model string, requiredKind string, opts cliproxyexecutor.Options) (*HomeDispatchSelection, error) {
	requiredKind = normalizeAuthKind(requiredKind)
	if requiredKind == "" {
		return nil, &Error{Code: "invalid_auth_kind", Message: "required auth kind is invalid", HTTPStatus: http.StatusBadRequest}
	}
	if m == nil || !m.HomeEnabled() {
		return nil, &Error{Code: "home_unavailable", Message: "home control center unavailable", HTTPStatus: http.StatusServiceUnavailable}
	}
	ctx = m.withCodexClientRequest(ctx, isOpenAIImageExecutionOptions(opts), true, opts.Headers)

	homeAuthCount := homeAuthCountFromMetadata(opts.Metadata)
	tried := make(map[string]struct{})
	for {
		selectionOpts := withHomeAuthCount(opts, homeAuthCount)
		selectionOpts = withHomeExcludedAuthIDs(selectionOpts, tried)
		selection, errSelection := m.pickHomeDispatchSelection(ctx, model, selectionOpts)
		if errSelection != nil {
			return nil, errSelection
		}
		providerMatches := strings.TrimSpace(provider) == "" || strings.EqualFold(strings.TrimSpace(selection.Provider), strings.TrimSpace(provider))
		selectionAuth := selection.CloneAuth()
		kindMatches := selectionAuth != nil && selectionAuth.AuthKind() == requiredKind
		if providerMatches && kindMatches {
			return selection, nil
		}

		authID := ""
		if selectionAuth != nil {
			authID = strings.TrimSpace(selectionAuth.ID)
		}
		reason := "auth_kind_mismatch"
		if !providerMatches {
			reason = "provider_mismatch"
		}
		if errEnd := m.endHomeSelectionBeforeRedispatch(ctx, selection, reason); errEnd != nil {
			return nil, errEnd
		}
		if authID == "" {
			return nil, &Error{Code: "auth_not_found", Message: "selected auth has no ID"}
		}
		if _, alreadyTried := tried[authID]; alreadyTried {
			return nil, &Error{Code: "auth_not_found", Message: "selector repeatedly returned an ineligible auth"}
		}
		tried[authID] = struct{}{}
		homeAuthCount++
	}
}

func (m *Manager) pickNext(ctx context.Context, provider, model string, opts cliproxyexecutor.Options, tried map[string]struct{}) (*Auth, ProviderExecutor, error) {
	opts.EnsureMetadata()
	clearSchedulerSelectionID(opts.Metadata)
	if m.HomeEnabled() {
		auth, exec, _, err := m.pickNextViaHome(ctx, model, opts, tried)
		return auth, exec, err
	}
	if errKeepalive := m.rejectUnboundAntigravityKeepalive([]string{provider}, opts); errKeepalive != nil {
		return nil, nil, errKeepalive
	}
	opts.Metadata[cliproxyexecutor.SessionAffinityProviderMetadataKey] = provider
	opts.Metadata[cliproxyexecutor.SessionAffinityModelMetadataKey] = model
	ctx = m.ensureRoutingProfile(ctx)
	setAntigravityKeepaliveMetadata(&opts, !isCountTokensOperationMetadata(opts.Metadata) && cliproxysession.IsAntigravityPromptCacheKeepalivePayload(opts.OriginalRequest) && hasAntigravityProvider([]string{provider}))

	if opts.SourceFormat == translator.FormatOpenAIDecisions || m.hasPluginScheduler() || !m.useSchedulerFastPath(ctx) {
		return m.pickNextLegacy(ctx, provider, model, opts, tried)
	}
	eligibility := authSelectionEligibilityForRequest(ctx, opts)
	// The scheduler fast path does not know about route-aware models, request-aware
	// credential selection, or quota reserves.
	m.mu.RLock()
	targetKey := canonicalSchedulingProvider(provider)
	for _, candidate := range m.auths {
		if isAuthDisabled(candidate) || canonicalSchedulingProvider(executorKeyFromAuth(candidate)) != targetKey {
			continue
		}
		if !eligibility.allows(candidate, model) {
			continue
		}
		if _, used := tried[candidate.ID]; used {
			continue
		}
		if m.routeAwareSelectionRequired(candidate, model) || requestAwareCredSelectionRequired(ctx, candidate, opts.Headers) || anyQuotaReserveConfigured([]*Auth{candidate}) {
			m.mu.RUnlock()
			return m.pickNextLegacy(ctx, provider, model, opts, tried)
		}
	}
	m.mu.RUnlock()
	executor, okExecutor := m.Executor(provider)
	if !okExecutor {
		return nil, nil, &Error{Code: "executor_not_found", Message: "executor not registered"}
	}
	beforeVer := m.syncedVersion.Load()
	selected, errPick := m.scheduler.pickSingle(ctx, provider, model, opts, tried)
	if errPick != nil && model != "" && m.shouldRetrySchedulerPick(errPick, beforeVer) {
		selected, errPick = m.scheduler.pickSingle(ctx, provider, model, opts, tried)
	}
	if errPick != nil {
		m.warnLogAuthUnavailable(ctx, []string{provider}, model, opts, tried, errPick)
		return nil, nil, errPick
	}
	if selected == nil {
		return nil, nil, &Error{Code: "auth_not_found", Message: "selector returned no auth"}
	}
	authCopy := selected.Clone()
	if !selected.indexAssigned {
		m.mu.Lock()
		if current := m.auths[authCopy.ID]; current != nil && !current.indexAssigned {
			current.EnsureIndex()
			authCopy = current.Clone()
		}
		m.mu.Unlock()
	}
	return authCopy, executor, nil
}

// HasAlternativeTargetForModel reports whether at least one eligible credential
// other than excludedAuthID can serve model across providers. When no primary
// candidate exists, an available API fallback leg of the routing profile
// (fallback target api) counts too, because a fresh request would reach it.
// A replay that execution pins before selection runs on that credential
// (replayOwner): the owner of its continuation or the issuer of its Antigravity
// continuationToken. That rules out the fallback leg too: the owner is the only
// target, and none when it is excludedAuthID or the lookup fails, which fails the
// replay. A session that an Antigravity cross-account binding holds runs only on
// its bound credential (sessionCrossAccountBinding), so that credential is its
// only target too; the binding holds it only while an Antigravity credential other
// than excludedAuthID, which the attempt leaves out, is among Pick's candidates.
// The fallback leg runs only when no such binding holds the session after the
// primary leg, which execution reads with the excluded credential included
// (sessionCrossAccountPinned). An Antigravity keepalive runs only on the credential
// its existing binding names (keepaliveHasTarget), also when execution pins it to
// an owner. A session bound to an available credential other than excludedAuthID
// runs there, also when a hard reserve keeps a new selection off it
// (sessionBindingHasTarget). An active plugin scheduler receives the available
// candidates the reserve leaves before the session affinity selector and may serve
// any of them, so neither the hold nor the binding is applied to its selections, as
// selection inspects no unavailable binding for them either.
func (m *Manager) HasAlternativeTargetForModel(ctx context.Context, providers []string, model string, opts cliproxyexecutor.Options, excludedAuthID string) bool {
	if m == nil {
		return false
	}
	excludedAuthID = strings.TrimSpace(excludedAuthID)
	opts = ensureRequestedModelMetadata(opts, model)
	if m.HomeEnabled() {
		return m.hasAlternativeHomeTargetForModel(ctx, model, opts, excludedAuthID)
	}
	ctx = m.ensureRoutingProfile(ctx)
	req := cliproxyexecutor.Request{Model: model, Payload: opts.OriginalRequest}
	if pinnedAuthIDFromMetadata(opts.Metadata) == "" && len(opts.OriginalRequest) > 0 {
		owner, errOwner := m.replayOwner(ctx, providers, req, opts)
		if errOwner != nil {
			return false
		}
		keepalive := m.isAntigravityKeepaliveRequest(ctx, providers, opts)
		if owner != "" {
			if owner == excludedAuthID {
				return false
			}
			if keepalive {
				return m.keepaliveHasTarget(ctx, providers, model, pinnedOptions(opts, owner), excludedAuthID)
			}
			return m.authAvailableForModel(ctx, providers, owner, model, pinnedOptions(opts, owner))
		}
		if keepalive {
			return m.keepaliveHasTarget(ctx, providers, model, opts, excludedAuthID)
		}
	}
	if !m.hasPluginScheduler() {
		if boundID, held := m.sessionCrossAccountBinding(ctx, providers, req, opts, excludedAuthID); held {
			return boundID != excludedAuthID && m.authAvailableForModel(ctx, providers, boundID, model, opts)
		}
		if m.sessionBindingHasTarget(ctx, providers, req, opts, excludedAuthID) {
			return true
		}
	}
	if m.hasAvailableTargetForModel(ctx, providers, model, opts, excludedAuthID) {
		return true
	}
	fallback := m.providerFallbackFor(ctx, providers, req, opts)
	if fallback.target != internalconfig.ProviderFallbackAPI || m.sessionCrossAccountPinned(ctx, providers, req, opts) {
		return false
	}
	legCtx := withRoutingFallbackLeg(withRoutingProfile(ctx, routingProfileFromContext(ctx).apiFallbackProfile(fallback.provider)), fallback.target)
	return m.hasAvailableTargetForModel(legCtx, []string{fallback.provider}, model, opts, excludedAuthID)
}

// replayOwner returns the credential that execution pins the request to before
// selection, as execute does: the owner of its continuation (withContinuationAuth)
// or the issuer of its Antigravity continuationToken
// (withAntigravityContinuationAuth). The error is the one execution refuses the
// request with.
func (m *Manager) replayOwner(ctx context.Context, providers []string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (string, error) {
	normalized := m.normalizeProviders(providers)
	req, opts = cliproxysession.Enrich(req, opts)
	opts, errOwner := m.withContinuationAuth(ctx, normalized, req, opts)
	if errOwner != nil {
		return "", errOwner
	}
	if _, opts, errOwner = m.withAntigravityContinuationAuth(ctx, normalized, req, opts); errOwner != nil {
		return "", errOwner
	}
	return pinnedAuthIDFromMetadata(opts.Metadata), nil
}

// pinnedOptions returns a copy of opts pinned to authID.
func pinnedOptions(opts cliproxyexecutor.Options, authID string) cliproxyexecutor.Options {
	opts.Metadata = cloneRequestMetadata(opts.Metadata)
	opts.Metadata[cliproxyexecutor.PinnedAuthMetadataKey] = authID
	return opts
}

// keepaliveHasTarget reports whether selection serves the Antigravity keepalive in
// opts on a credential other than excludedAuthID. Session affinity serves a keepalive
// only on the credential its existing binding names, and refuses it unbound, without
// binding or reserving anything, so the check runs that Pick, unlogged
// (withSelectorProbe), on the route's candidates other than excludedAuthID (only the
// pinned one when opts carries a pin, as execution narrows a pinned request), on a
// copy of the metadata. Execution refuses a keepalive Pick serves on a credential of
// another provider, so only an Antigravity credential counts. excludedAuthID need not
// be the keepalive's credential: the turn-start policy check excludes the socket's pin.
func (m *Manager) keepaliveHasTarget(ctx context.Context, providers []string, model string, opts cliproxyexecutor.Options, excludedAuthID string) bool {
	providerSet := m.routeProviderSet(providers)
	eligibility := authSelectionEligibilityForRequest(ctx, opts)
	pinnedAuthID := pinnedAuthIDFromMetadata(opts.Metadata)
	opts.Metadata = cloneRequestMetadata(opts.Metadata)
	opts.Metadata[cliproxyexecutor.SessionAffinityProviderMetadataKey] = "mixed"
	setAntigravityKeepaliveMetadata(&opts, true)
	m.mu.RLock()
	affinity, ok := m.selector.(*SessionAffinitySelector)
	if !ok || affinity == nil {
		m.mu.RUnlock()
		return false
	}
	selectionModel := selectionArgForSelector(affinity, model)
	opts.Metadata[cliproxyexecutor.SessionAffinityModelMetadataKey] = selectionModel
	keep := func(id string) bool { return id != excludedAuthID && (pinnedAuthID == "" || id == pinnedAuthID) }
	var selectorAuths []*Auth
	if candidates := m.routeCandidatesLocked(providerSet, model, eligibility, keep); len(candidates) > 0 {
		_, selectorAuths, _, _ = m.availableAuthsForSelector(ctx, affinity, candidates, "mixed", model, opts, time.Now(), false, pinnedAuthID == "")
	}
	m.mu.RUnlock()
	picked, errPick := affinity.Pick(withSelectorProbe(selectorContextForAvailableAuths(ctx, affinity, model)), "mixed", selectionModel, opts, selectorAuths)
	return errPick == nil && picked != nil && canonicalSchedulingProvider(executorKeyFromAuth(picked)) == "antigravity"
}

// isAntigravityKeepaliveRequest reports whether selection treats the request as an
// Antigravity prompt-cache keepalive, as pickNextMixedLegacy marks it.
func (m *Manager) isAntigravityKeepaliveRequest(ctx context.Context, providers []string, opts cliproxyexecutor.Options) bool {
	return !isCountRequest(ctx) && !isCountTokensOperationMetadata(opts.Metadata) &&
		hasAntigravityProvider(m.normalizeProviders(providers)) &&
		cliproxysession.IsAntigravityPromptCacheKeepalivePayload(opts.OriginalRequest)
}

// authAvailableForModel reports whether selection can serve the request on the
// existing binding or pin to authID now: authID is one of its candidates
// (routeCandidatesLocked; a request pinned in opts skips the provider policy) and
// available without the quota reserve, which an existing binding skips, and Pick
// does not drop it by weight (weightSelectableLocked).
func (m *Manager) authAvailableForModel(ctx context.Context, providers []string, authID, model string, opts cliproxyexecutor.Options) bool {
	providerSet := m.routeProviderSet(providers)
	eligibility := authSelectionEligibilityForRequest(ctx, opts)
	pluginActive := m.hasPluginScheduler()
	m.mu.RLock()
	defer m.mu.RUnlock()
	candidates := m.routeCandidatesLocked(providerSet, model, eligibility, func(id string) bool { return id == authID })
	if len(candidates) == 0 {
		return false
	}
	available, _, _, errAvailable := m.availableAuthsForSelector(ctx, m.selector, candidates, "mixed", model, opts, time.Now(), false, false)
	return errAvailable == nil && len(m.weightSelectableLocked(ctx, available, pluginActive)) > 0
}

// weightSelectableLocked returns the credentials among auths, the credentials
// available now, that the selector's Pick may serve: while weighted round-robin is
// active it never serves a zero-weight credential that the routing profile does not
// prefer, for a binding, a pin, or a new selection
// (SessionAffinitySelector.availabilityCandidates, PipelineSelector.weightedCandidates).
// availableAuthsForSelector already drops them for a weighted selector. An active
// plugin scheduler (pluginActive, read before m.mu is taken: hasPluginScheduler calls
// the embedder) receives the available candidates without that filter and may serve
// any of them, so then every credential counts. m.mu must be held.
func (m *Manager) weightSelectableLocked(ctx context.Context, auths []*Auth, pluginActive bool) []*Auth {
	if pluginActive {
		return auths
	}
	switch s := m.selector.(type) {
	case *SessionAffinitySelector:
		return s.availabilityCandidates(ctx, "mixed", auths)
	case *PipelineSelector:
		return s.weightedCandidates(ctx, "mixed", auths)
	}
	return auths
}

// sessionBindingHasTarget reports whether Pick serves the request's session on its
// existing binding to a credential other than excludedAuthID that is among its
// candidates and available now (boundCandidateFor). A binding is validated without the
// quota reserve, so a hard-reserved credential the session is bound to serves it,
// though a new selection, which hasAvailableTargetForModel judges, would not take it.
// A token count reads no binding.
func (m *Manager) sessionBindingHasTarget(ctx context.Context, providers []string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, excludedAuthID string) bool {
	if m == nil || isCountRequest(ctx) || pinnedAuthIDFromMetadata(opts.Metadata) != "" {
		return false
	}
	req, opts = cliproxysession.Enrich(req, opts)
	model := authSelectionModelFromOptions(opts, req.Model)
	providerSet := m.routeProviderSet(providers)
	eligibility := authSelectionEligibilityForRequest(ctx, opts)
	m.mu.RLock()
	defer m.mu.RUnlock()
	affinity, ok := m.selector.(*SessionAffinitySelector)
	if !ok || affinity == nil {
		return false
	}
	candidates := m.routeCandidatesLocked(providerSet, model, eligibility, func(id string) bool { return id != excludedAuthID })
	if len(candidates) == 0 {
		return false
	}
	available, errAvailable := m.availableAuthsForRouteModelForRequest(ctx, candidates, "mixed", model, time.Now(), true, false, opts.Headers)
	if errAvailable != nil {
		return false
	}
	return affinity.boundCandidateFor(ctx, "mixed", selectionArgForSelector(m.selector, model), opts, available) != nil
}

// sessionCrossAccountPinned reports whether an Antigravity binding with
// cross-account history holds the request's session (sessionCrossAccountBinding).
func (m *Manager) sessionCrossAccountPinned(ctx context.Context, providers []string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) bool {
	_, pinned := m.sessionCrossAccountBinding(ctx, providers, req, opts, "")
	return pinned
}

// sessionCrossAccountBinding returns the credential that holds the request's
// session, and whether one does: an Antigravity binding with cross-account history,
// on which every further attempt is served or refused
// (SessionAffinitySelector.crossAccountPinned), so neither another credential nor a
// fallback leg may serve the session. Pick reads that binding only while an
// Antigravity credential is among its candidates, the credentials available now, so
// the check takes those: with every Antigravity credential cooling, Pick serves the
// session elsewhere, and nothing holds it. On a pool with nothing available,
// selection fails before Pick, and the session stays held until the pool recovers,
// so the check then takes every candidate of the route. It reads the bindings as they
// are now, after the results of the attempts made so far, so a failure that released
// the binding (the binding of a session without an explicit ID) no longer holds the
// request. A token count is never held: Pick serves it as a new selection.
// excludedAuthID, when set, is a credential the attempt the check is for leaves out
// of Pick's candidates (a failed credential, or a pin the profile rejects), so it
// takes no part in whether an Antigravity credential is among them.
func (m *Manager) sessionCrossAccountBinding(ctx context.Context, providers []string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, excludedAuthID string) (string, bool) {
	if m == nil || isCountRequest(ctx) || pinnedAuthIDFromMetadata(opts.Metadata) != "" {
		return "", false
	}
	normalized := m.normalizeProviders(providers)
	if !hasAntigravityProvider(normalized) {
		return "", false
	}
	req, opts = cliproxysession.Enrich(req, opts)
	model := authSelectionModelFromOptions(opts, req.Model)
	providerSet := m.routeProviderSet(normalized)
	eligibility := authSelectionEligibilityForRequest(ctx, opts)
	m.mu.RLock()
	defer m.mu.RUnlock()
	affinity, ok := m.selector.(*SessionAffinitySelector)
	if !ok || affinity == nil {
		return "", false
	}
	candidates := m.routeCandidatesLocked(providerSet, model, eligibility, func(id string) bool { return id != excludedAuthID })
	if len(candidates) == 0 {
		return "", false
	}
	if available, errAvailable := m.availableAuthsForRouteModelForRequest(ctx, candidates, "mixed", model, time.Now(), true, false, opts.Headers); errAvailable == nil {
		candidates = available
	}
	return affinity.crossAccountPinned(ctx, "mixed", selectionArgForSelector(m.selector, model), opts, candidates)
}

// routeProviderSet returns the canonical providers among providers that have an
// executor.
func (m *Manager) routeProviderSet(providers []string) map[string]struct{} {
	normalized := m.normalizeProviders(providers)
	providerSet := make(map[string]struct{}, len(normalized))
	for _, provider := range normalized {
		p := canonicalSchedulingProvider(provider)
		if p == "" {
			continue
		}
		if _, ok := m.Executor(p); !ok {
			continue
		}
		providerSet[p] = struct{}{}
	}
	return providerSet
}

// routeCandidatesLocked returns the credentials selection takes as candidates for
// model on providerSet under eligibility: enabled, admitted, of a listed provider
// with an executor, and serving the route model. keep, when set, narrows them by
// ID. m.mu must be held.
func (m *Manager) routeCandidatesLocked(providerSet map[string]struct{}, model string, eligibility authSelectionEligibility, keep func(authID string) bool) []*Auth {
	if len(providerSet) == 0 {
		return nil
	}
	modelKey := canonicalModelKey(model)
	registryRef := registry.GetGlobalRegistry()
	candidates := make([]*Auth, 0, len(m.auths))
	for _, candidate := range m.auths {
		if isAuthDisabled(candidate) {
			continue
		}
		candidateID := strings.TrimSpace(candidate.ID)
		if candidateID == "" || (keep != nil && !keep(candidateID)) {
			continue
		}
		if !eligibility.allows(candidate, model) {
			continue
		}
		providerKey := canonicalSchedulingProvider(executorKeyFromAuth(candidate))
		if providerKey == "" {
			continue
		}
		if _, ok := providerSet[providerKey]; !ok {
			continue
		}
		if _, ok := m.executorLocked(providerKey); !ok {
			continue
		}
		if modelKey != "" && !m.authSupportsRouteModel(registryRef, candidate, model) {
			continue
		}
		candidates = append(candidates, candidate)
	}
	return candidates
}

// hasAvailableTargetForModel reports whether a credential other than
// excludedAuthID is eligible under the routing profile in ctx, currently
// available for model across providers, and not dropped by weight
// (weightSelectableLocked).
func (m *Manager) hasAvailableTargetForModel(ctx context.Context, providers []string, model string, opts cliproxyexecutor.Options, excludedAuthID string) bool {
	providerSet := m.routeProviderSet(providers)
	eligibility := authSelectionEligibilityForRequest(ctx, opts)
	pluginActive := m.hasPluginScheduler()
	m.mu.RLock()
	defer m.mu.RUnlock()
	candidates := m.routeCandidatesLocked(providerSet, model, eligibility, func(id string) bool { return id != excludedAuthID })
	if len(candidates) == 0 {
		return false
	}
	// Pick gets the credentials available now across priority tiers and drops the ones
	// it never serves by weight before it narrows them to a tier or reserve level. So a
	// lower tier with a weight still serves when the highest one has none, and a
	// preferred credential that is cooling down takes no preference exception from an
	// available one.
	now := time.Now()
	available, errAvailable := m.availableAuthsForRouteModelForRequest(ctx, candidates, "mixed", model, now, true, false, opts.Headers)
	if errAvailable != nil {
		return false
	}
	if pipeline, bare := m.selector.(*PipelineSelector); bare && !pluginActive {
		// A bare pipeline removes the hard-reserved credentials before its Pick takes a
		// preferred one or drops zero weights (availableAuthsForPipeline), so a
		// hard-reserved preferred credential takes no preference exception either.
		_, kept, _, errKept := m.availableAuthsForSelector(ctx, pipeline, available, "mixed", model, opts, now, false, true)
		return errKept == nil && len(pipeline.weightedCandidates(ctx, "mixed", kept)) > 0
	}
	candidates = m.weightSelectableLocked(ctx, available, pluginActive)
	if len(candidates) == 0 {
		return false
	}
	// A failover target is a new selection, so the quota reserve applies.
	available, _, _, errAvailable = m.availableAuthsForSelector(ctx, m.selector, candidates, "mixed", model, opts, now, false, true)
	return errAvailable == nil && len(available) > 0
}

func (m *Manager) pickNextMixedLegacy(ctx context.Context, providers []string, model string, opts cliproxyexecutor.Options, tried map[string]struct{}) (*Auth, ProviderExecutor, string, error) {
	if m.HomeEnabled() {
		clearSchedulerSelectionID(opts.Metadata)
		return m.pickNextViaHome(ctx, model, opts, tried)
	}
	if errKeepalive := m.rejectUnboundAntigravityKeepalive(providers, opts); errKeepalive != nil {
		return nil, nil, "", errKeepalive
	}

	ctx = m.ensureRoutingProfile(ctx)
	opts.EnsureMetadata()
	clearSchedulerSelectionID(opts.Metadata)
	opts.Metadata[cliproxyexecutor.SessionAffinityProviderMetadataKey] = "mixed"
	setAntigravityKeepaliveMetadata(&opts, !isCountTokensOperationMetadata(opts.Metadata) && cliproxysession.IsAntigravityPromptCacheKeepalivePayload(opts.OriginalRequest) && hasAntigravityProvider(providers))

	pinnedAuthID := pinnedAuthIDFromMetadata(opts.Metadata)
	eligibility := authSelectionEligibilityForRequest(ctx, opts)

	providerSet := make(map[string]struct{}, len(providers))
	for _, provider := range providers {
		p := canonicalSchedulingProvider(provider)
		if p == "" {
			continue
		}
		providerSet[p] = struct{}{}
	}
	if len(providerSet) == 0 {
		return nil, nil, "", &Error{Code: "provider_not_found", Message: "no provider supplied"}
	}
	pluginScheduler, schedulerAcross := m.snapshotPluginScheduler()
	pluginSchedulerActive := isPluginSchedulerActive(pluginScheduler)
	sessionBindingAdvisor := snapshotSessionBindingAdvisor(pluginScheduler)
	sessionBindingRestorer := snapshotSessionBindingRestorer(pluginScheduler)

	m.mu.RLock()
	selector := m.selector
	selectorGen := m.selectorGeneration.Load()
	opts.Metadata[cliproxyexecutor.SessionAffinityModelMetadataKey] = selectionArgForSelector(selector, model)
	candidates := make([]*Auth, 0, len(m.auths))
	modelKey := strings.TrimSpace(model)
	// Always use base model name (without thinking suffix) for auth matching.
	if modelKey != "" {
		parsed := thinking.ParseSuffix(modelKey)
		if parsed.ModelName != "" {
			modelKey = strings.TrimSpace(parsed.ModelName)
		}
	}
	registryRef := registry.GetGlobalRegistry()
	affinitySelector, hasAffinity := selector.(*SessionAffinitySelector)
	trackTransientAffinity := hasAffinity && affinitySelector != nil && (affinitySelector.rebindOnQuotaOnly || affinitySelector.rebindNeverForModel(model))
	_, weighted := selector.(*WeightedRoundRobinSelector)
	if hasAffinity && affinitySelector != nil {
		_, weighted = affinitySelector.fallback.(*WeightedRoundRobinSelector)
	}
	trackPinnedAccounting := pinnedAuthID != "" && weighted
	var accountingCandidates, affinityCandidates []*Auth
	if trackTransientAffinity {
		affinityCandidates = make([]*Auth, 0, len(m.auths))
	}
	skippedImageGenDisabled := false
	for _, candidate := range m.auths {
		if isAuthDisabled(candidate) {
			continue
		}
		if !trackPinnedAccounting && pinnedAuthID != "" && candidate.ID != pinnedAuthID {
			continue
		}
		providerKey := canonicalSchedulingProvider(executorKeyFromAuth(candidate))
		if providerKey == "" {
			continue
		}
		if _, ok := providerSet[providerKey]; !ok {
			continue
		}
		if _, ok := m.executorLocked(providerKey); !ok {
			continue
		}
		if !eligibility.allows(candidate, model) {
			if eligibility.disallowsForImageGeneration(candidate) && (modelKey == "" || m.authSupportsRouteModel(registryRef, candidate, model)) {
				skippedImageGenDisabled = true
			}
			continue
		}
		if modelKey != "" && !m.authSupportsRouteModel(registryRef, candidate, model) {
			continue
		}
		_, used := tried[candidate.ID]
		// Pinning restricts selection, not the eligible pool used for accounting.
		if trackPinnedAccounting && !used {
			accountingCandidates = append(accountingCandidates, candidate)
		}
		if pinnedAuthID != "" && candidate.ID != pinnedAuthID {
			continue
		}
		if trackTransientAffinity {
			affinityCandidates = append(affinityCandidates, candidate)
		}
		if used {
			continue
		}
		candidates = append(candidates, candidate)
	}
	isAntigravityKeepalive := !isCountTokensOperationMetadata(opts.Metadata) && cliproxysession.IsAntigravityPromptCacheKeepalivePayload(opts.OriginalRequest) && hasAntigravityProvider(providers)
	canInspectUnavailableAffinity := hasAffinity && affinitySelector != nil && (affinitySelector.rebindNeverForModel(model) || isAntigravityKeepalive) && (!pluginSchedulerActive || isAntigravityKeepalive)
	if len(candidates) == 0 && !canInspectUnavailableAffinity {
		m.mu.RUnlock()
		return nil, nil, "", eligibility.noCandidateError(tried, skippedImageGenDisabled)
	}
	now := time.Now()
	var (
		available       []*Auth
		selectorAuths   []*Auth
		errNewSelection error
		errAvailable    error
	)
	if len(candidates) > 0 {
		available, selectorAuths, errNewSelection, errAvailable = m.availableAuthsForSelector(ctx, selector, candidates, "mixed", model, opts, now, schedulerAcross, pinnedAuthID == "")
		if errAvailable != nil && !canInspectUnavailableAffinity {
			m.mu.RUnlock()
			errAvailable = m.resolvePoolRecovery(errAvailable)
			m.warnLogAuthUnavailable(ctx, providers, model, opts, tried, errAvailable)
			return nil, nil, "", errAvailable
		}
	}
	var accountingAuths []*Auth
	if trackPinnedAccounting && len(candidates) > 0 && errAvailable == nil {
		// The accounting pool mirrors a pinned execution, which skips the quota reserve.
		fullAvailable, _, _, errAccounting := m.availableAuthsForSelector(ctx, selector, accountingCandidates, "mixed", model, opts, now, true, false)
		if errAccounting != nil {
			m.mu.RUnlock()
			return nil, nil, "", m.resolvePoolRecovery(errAccounting)
		}
		accountingAuths = fullAvailable
	}
	affinitySnapshots := cloneAuthSlice(affinityCandidates)
	m.mu.RUnlock()
	// The pool's recovery is replayed without m.mu (resolvePoolRecovery).
	replayed := isPendingPoolRecovery(errAvailable) || isPendingPoolRecovery(errNewSelection)
	errAvailable = m.resolvePoolRecovery(errAvailable)
	errNewSelection = m.resolvePoolRecovery(errNewSelection)

	var (
		selected *Auth
		handled  bool
		excluded map[string]struct{}
		errPick  error
	)
	if !isAntigravityKeepalive {
		selected, handled, excluded, errPick = m.pickViaPluginScheduler(ctx, pluginScheduler, "mixed", providers, model, opts, tried, available)
	}
	effectiveTried := mergeTriedAuthIDs(tried, excluded)
	if errPick != nil {
		m.warnLogAuthUnavailable(ctx, providers, model, opts, effectiveTried, errPick)
		return nil, nil, "", errPick
	}
	if !handled {
		if len(excluded) > 0 {
			candidates = filterAuthsExcluding(candidates, excluded)
			accountingCandidates = filterAuthsExcluding(accountingCandidates, excluded)
			affinityCandidates = filterAuthsExcluding(affinityCandidates, excluded)
			if len(candidates) == 0 {
				return nil, nil, "", &Error{Code: "auth_not_found", Message: "no auth available"}
			}
			now = time.Now()
			m.mu.RLock()
			_, selectorAuths, errNewSelection, errAvailable = m.availableAuthsForSelector(ctx, selector, candidates, "mixed", model, opts, now, schedulerAcross, pinnedAuthID == "")
			if errAvailable != nil {
				m.mu.RUnlock()
				errAvailable = m.resolvePoolRecovery(errAvailable)
				m.warnLogAuthUnavailable(ctx, providers, model, opts, effectiveTried, errAvailable)
				return nil, nil, "", errAvailable
			}
			if trackPinnedAccounting {
				fullAvailable, _, _, errAccounting := m.availableAuthsForSelector(ctx, selector, accountingCandidates, "mixed", model, opts, now, true, false)
				if errAccounting != nil {
					m.mu.RUnlock()
					return nil, nil, "", m.resolvePoolRecovery(errAccounting)
				}
				accountingAuths = fullAvailable
			} else {
				accountingAuths = nil
			}
			affinitySnapshots = cloneAuthSlice(affinityCandidates)
			m.mu.RUnlock()
			replayed = isPendingPoolRecovery(errNewSelection)
			errNewSelection = m.resolvePoolRecovery(errNewSelection)
		}
		transientAuthIDs := m.transientlyUnavailableSessionAffinityAuthIDs(ctx, selector, affinitySnapshots, model, opts, now)
		selectorCtx := selectorContextForAvailableAuths(ctx, selector, model)
		if pinnedAuthID != "" {
			// A pinned credential serves an existing binding, so the quota reserve does not apply.
			selectorCtx = withQuotaReserveSkipped(selectorCtx)
		}
		if errNewSelection != nil {
			selectorCtx = withQuotaReserveExhaustedError(selectorCtx, errNewSelection)
		}
		selectorCtx = withSessionAffinityTransientAuthIDs(selectorCtx, transientAuthIDs)
		if sessionBindingAdvisor != nil {
			selectorCtx = withSessionBindingAdvisor(selectorCtx, sessionBindingAdvisor)
		}
		if sessionBindingRestorer != nil {
			selectorCtx = withSessionBindingRestorer(selectorCtx, sessionBindingRestorer)
			selectorCtx = withSessionBindingRestoreLiveEvaluator(selectorCtx, &sessionBindingRestoreLiveEvaluator{
				isSelectorCurrent: func() bool {
					return m.selectorGeneration.Load() == selectorGen
				},
				refreshCandidates: func(checkNow time.Time) ([]*Auth, []*Auth, map[string]struct{}, error, error) {
					m.mu.RLock()
					liveCandidates := make([]*Auth, 0, len(m.auths))
					liveAffinity := make([]*Auth, 0, len(m.auths))
					for _, cand := range m.auths {
						if cand == nil || isAuthDisabled(cand) {
							continue
						}
						provKey := canonicalSchedulingProvider(executorKeyFromAuth(cand))
						if _, okProv := providerSet[provKey]; !okProv {
							continue
						}
						if _, okExec := m.executorLocked(provKey); !okExec {
							continue
						}
						if !eligibility.allows(cand, model) {
							continue
						}
						if modelKey != "" && !m.authSupportsRouteModel(registryRef, cand, model) {
							continue
						}
						liveAffinity = append(liveAffinity, cand)
						if _, used := effectiveTried[cand.ID]; used {
							continue
						}
						liveCandidates = append(liveCandidates, cand)
					}
					affinityCopy := cloneAuthSlice(liveAffinity)
					if len(liveCandidates) == 0 {
						m.mu.RUnlock()
						freshTransient := m.transientlyUnavailableSessionAffinityAuthIDs(ctx, selector, affinityCopy, model, opts, checkNow)
						return nil, affinityCopy, freshTransient, nil, &Error{Code: "auth_not_found", Message: "no auth available"}
					}
					_, freshSelectorAuths, freshNewSelection, errFresh := m.availableAuthsForSelector(ctx, selector, liveCandidates, "mixed", model, opts, checkNow, schedulerAcross, pinnedAuthID == "")
					m.mu.RUnlock()
					freshTransient := m.transientlyUnavailableSessionAffinityAuthIDs(ctx, selector, affinityCopy, model, opts, checkNow)
					if errFresh != nil {
						return nil, affinityCopy, freshTransient, nil, m.resolvePoolRecovery(errFresh)
					}
					return freshSelectorAuths, affinityCopy, freshTransient, m.resolvePoolRecovery(freshNewSelection), nil
				},
			})
		}
		if accountingAuths != nil {
			selectorCtx = context.WithValue(selectorCtx, weightedAccountingPoolKey{}, accountingAuths)
		}
		if _, bareWeighted := selector.(*WeightedRoundRobinSelector); bareWeighted {
			// Match the scheduler's single-provider transport preference after
			// excluding providers without an executor.
			singleProvider := ""
			for providerKey := range providerSet {
				if _, okExecutor := m.Executor(providerKey); !okExecutor {
					continue
				}
				if singleProvider != "" {
					singleProvider = ""
					break
				}
				singleProvider = providerKey
			}
			if singleProvider != "" {
				selectorCtx = context.WithValue(selectorCtx, weightedTransportProviderKey{}, singleProvider)
			}
		}
		selected, errPick = selector.Pick(selectorCtx, "mixed", selectionArgForSelector(selector, model), opts, selectorAuths)
		if errPick != nil {
			if isAuthNotFoundError(errPick) && !isUnboundKeepaliveError(errPick) {
				if errAvailable != nil {
					errPick = errAvailable
				} else if len(candidates) == 0 {
					errPick = &Error{Code: "auth_not_found", Message: "no auth available"}
				}
			} else if replayed {
				recovery := errAvailable
				if recovery == nil {
					recovery = errNewSelection
				}
				errPick = withSessionRecovery(errPick, recovery, now)
			}
			if isBuiltInSelector(selector) {
				errPick = restoreModelCooldownErrorModel(errPick, model)
			}
			m.warnLogAuthUnavailable(ctx, providers, model, opts, effectiveTried, errPick)
			return nil, nil, "", errPick
		}
	}
	if selected == nil {
		return nil, nil, "", &Error{Code: "auth_not_found", Message: "selector returned no auth"}
	}
	providerKey := canonicalSchedulingProvider(executorKeyFromAuth(selected))
	if isAntigravityKeepalive && providerKey != "antigravity" {
		return nil, nil, "", unboundKeepaliveError()
	}
	executor, okExecutor := m.Executor(providerKey)
	if !okExecutor {
		return nil, nil, "", &Error{Code: "executor_not_found", Message: "executor not registered"}
	}
	authCopy := selected.Clone()
	if !selected.indexAssigned {
		m.mu.Lock()
		if current := m.auths[authCopy.ID]; current != nil && !current.indexAssigned {
			current.EnsureIndex()
			authCopy = current.Clone()
		}
		m.mu.Unlock()
	}
	return authCopy, executor, providerKey, nil
}

// pickNextMixed selects the next credential for an execution and names the
// routing provider policy when it is why no credential is available.
func (m *Manager) pickNextMixed(ctx context.Context, providers []string, model string, opts cliproxyexecutor.Options, tried map[string]struct{}) (*Auth, ProviderExecutor, string, error) {
	// Home resolves no profile, so this leaves a Home request unchanged.
	ctx = m.ensureRoutingProfile(ctx)
	auth, executor, provider, errPick := m.selectNextMixed(ctx, providers, model, opts, tried)
	if errPick != nil {
		errPick = m.providerPolicySelectionError(ctx, providers, opts, errPick)
	}
	return auth, executor, provider, errPick
}

func (m *Manager) selectNextMixed(ctx context.Context, providers []string, model string, opts cliproxyexecutor.Options, tried map[string]struct{}) (*Auth, ProviderExecutor, string, error) {
	opts.EnsureMetadata()
	clearSchedulerSelectionID(opts.Metadata)
	if m.HomeEnabled() {
		return m.pickNextViaHome(ctx, model, opts, tried)
	}
	if errKeepalive := m.rejectUnboundAntigravityKeepalive(providers, opts); errKeepalive != nil {
		return nil, nil, "", errKeepalive
	}
	opts.Metadata[cliproxyexecutor.SessionAffinityProviderMetadataKey] = "mixed"
	opts.Metadata[cliproxyexecutor.SessionAffinityModelMetadataKey] = model
	setAntigravityKeepaliveMetadata(&opts, !isCountTokensOperationMetadata(opts.Metadata) && cliproxysession.IsAntigravityPromptCacheKeepalivePayload(opts.OriginalRequest) && hasAntigravityProvider(providers))

	if opts.SourceFormat == translator.FormatOpenAIDecisions || m.hasPluginScheduler() || !m.useSchedulerFastPath(ctx) {
		return m.pickNextMixedLegacy(ctx, providers, model, opts, tried)
	}

	eligibleProviders := make([]string, 0, len(providers))
	seenProviders := make(map[string]struct{}, len(providers))
	for _, provider := range providers {
		providerKey := canonicalSchedulingProvider(provider)
		if providerKey == "" {
			continue
		}
		if _, seen := seenProviders[providerKey]; seen {
			continue
		}
		if _, okExecutor := m.Executor(providerKey); !okExecutor {
			continue
		}
		seenProviders[providerKey] = struct{}{}
		eligibleProviders = append(eligibleProviders, providerKey)
	}
	if len(eligibleProviders) == 0 {
		return nil, nil, "", &Error{Code: "auth_not_found", Message: "no auth available"}
	}
	eligibility := authSelectionEligibilityForRequest(ctx, opts)
	// The scheduler fast path does not know about route-aware models, request-aware
	// credential selection, or quota reserves.
	providerSet := make(map[string]struct{}, len(eligibleProviders))
	for _, providerKey := range eligibleProviders {
		providerSet[providerKey] = struct{}{}
	}
	m.mu.RLock()
	for _, candidate := range m.auths {
		if isAuthDisabled(candidate) {
			continue
		}
		if _, ok := providerSet[canonicalSchedulingProvider(executorKeyFromAuth(candidate))]; !ok {
			continue
		}
		if !eligibility.allows(candidate, model) {
			continue
		}
		if _, used := tried[candidate.ID]; used {
			continue
		}
		if m.routeAwareSelectionRequired(candidate, model) || requestAwareCredSelectionRequired(ctx, candidate, opts.Headers) || anyQuotaReserveConfigured([]*Auth{candidate}) {
			m.mu.RUnlock()
			return m.pickNextMixedLegacy(ctx, providers, model, opts, tried)
		}
	}
	m.mu.RUnlock()

	beforeVer := m.syncedVersion.Load()
	selected, providerKey, errPick := m.scheduler.pickMixed(ctx, eligibleProviders, model, opts, tried)
	if errPick != nil && model != "" && m.shouldRetrySchedulerPick(errPick, beforeVer) {
		selected, providerKey, errPick = m.scheduler.pickMixed(ctx, eligibleProviders, model, opts, tried)
	}
	if errPick != nil {
		m.warnLogAuthUnavailable(ctx, eligibleProviders, model, opts, tried, errPick)
		return nil, nil, "", errPick
	}
	if selected == nil {
		return nil, nil, "", &Error{Code: "auth_not_found", Message: "selector returned no auth"}
	}
	executor, okExecutor := m.Executor(providerKey)
	if !okExecutor {
		return nil, nil, "", &Error{Code: "executor_not_found", Message: "executor not registered"}
	}
	authCopy := selected.Clone()
	if !selected.indexAssigned {
		m.mu.Lock()
		if current := m.auths[authCopy.ID]; current != nil && !current.indexAssigned {
			current.EnsureIndex()
			authCopy = current.Clone()
		}
		m.mu.Unlock()
	}
	return authCopy, executor, providerKey, nil
}

func isAuthNotFoundError(err error) bool {
	if err == nil {
		return false
	}
	var authErr *Error
	return errors.As(err, &authErr) && authErr != nil && authErr.Code == "auth_not_found"
}

func isAuthUnavailableError(err error) bool {
	if err == nil {
		return false
	}
	var cooldownErr *modelCooldownError
	if errors.As(err, &cooldownErr) && cooldownErr != nil {
		return true
	}
	var authErr *Error
	if errors.As(err, &authErr) && authErr != nil {
		return authErr.Code == "auth_unavailable" || authErr.Code == "model_cooldown"
	}
	return false
}

func authCoolingSummary(auth *Auth, model string, next time.Time, now time.Time) string {
	if auth == nil {
		return ""
	}
	ident := formatAuthIdentity(auth, auth.Provider)
	reason := ""
	if model != "" && len(auth.ModelStates) > 0 {
		if state := existingModelState(auth, model); state != nil {
			reason = cooldownReason(state.StatusMessage, state.Quota, state.LastError)
		}
	}
	if reason == "" {
		reason = cooldownReason(auth.StatusMessage, auth.Quota, auth.LastError)
	}
	if reason == "" {
		reason = "cooldown"
	}
	remaining := "0s"
	if !next.IsZero() && next.After(now) {
		remaining = next.Sub(now).Round(time.Second).String()
	}
	return fmt.Sprintf("[%s, reason=%s, remaining=%s]", ident, reason, remaining)
}

func selectorExcludesZeroWeight(selector Selector) bool {
	if _, weighted := selector.(*WeightedRoundRobinSelector); weighted {
		return true
	}
	if affinity, ok := selector.(*SessionAffinitySelector); ok && affinity != nil {
		_, weighted := affinity.fallback.(*WeightedRoundRobinSelector)
		return weighted
	}
	return false
}

type routeProvidersContextKey struct{}

func withRouteProviders(ctx context.Context, providers []string) context.Context {
	if ctx == nil || len(providers) == 0 {
		return ctx
	}
	cloned := append([]string(nil), providers...)
	return context.WithValue(ctx, routeProvidersContextKey{}, cloned)
}

func routeProvidersFromContext(ctx context.Context) []string {
	if ctx == nil {
		return nil
	}
	if providers, ok := ctx.Value(routeProvidersContextKey{}).([]string); ok && len(providers) > 0 {
		return providers
	}
	return nil
}

type poolAvailabilitySnapshot struct {
	earliest          time.Time
	hasUnblocked      bool
	hasOtherUnblocked bool
	hasQuotaCooldown  bool
	totalCandidates   int
	otherCandidates   int
}

func (m *Manager) inspectPoolAvailabilityForModelAt(
	ctx context.Context,
	providers []string,
	model string,
	opts cliproxyexecutor.Options,
	now time.Time,
	excluded map[string]struct{},
	ignorePinned bool,
) poolAvailabilitySnapshot {
	if m == nil {
		return poolAvailabilitySnapshot{}
	}
	excludeZeroWeight := selectorExcludesZeroWeight(m.Selector())
	m.mu.RLock()
	defer m.mu.RUnlock()
	eligibility := authSelectionEligibilityForRequest(ctx, opts)
	pinnedAuthID := ""
	if !ignorePinned {
		pinnedAuthID = pinnedAuthIDFromMetadata(opts.Metadata)
	}
	providerSet := make(map[string]struct{}, len(providers))
	for _, p := range providers {
		if norm := canonicalSchedulingProvider(p); norm != "" && norm != "mixed" {
			providerSet[norm] = struct{}{}
		}
	}
	registryRef := registry.GetGlobalRegistry()
	trimmedModel := strings.TrimSpace(model)
	hasExcluded := len(excluded) > 0

	var snap poolAvailabilitySnapshot
	for _, candidate := range m.auths {
		if isAuthDisabled(candidate) {
			continue
		}
		if excludeZeroWeight && authWeight(candidate) <= 0 {
			continue
		}
		rawProvider := executorKeyFromAuth(candidate)
		providerKey := canonicalSchedulingProvider(rawProvider)
		if providerKey == "" {
			continue
		}
		if len(providerSet) > 0 {
			if _, match := providerSet[providerKey]; !match {
				continue
			}
		}
		if _, hasExec := m.executorLocked(rawProvider); !hasExec {
			if _, hasNormExec := m.executorLocked(providerKey); !hasNormExec {
				continue
			}
		}
		if pinnedAuthID != "" && candidate.ID != pinnedAuthID {
			continue
		}
		if !eligibility.allows(candidate, model) {
			continue
		}
		if trimmedModel != "" && !m.authSupportsRouteModel(registryRef, candidate, model) {
			continue
		}
		snap.totalCandidates++
		isOther := false
		if hasExcluded {
			_, isExcluded := excluded[candidate.ID]
			isOther = !isExcluded
		}
		if isOther {
			snap.otherCandidates++
		}
		checkModel := m.selectionModelForAuth(candidate, model)
		blocked, reason, next := isAuthBlockedForModelForRequest(ctx, candidate, checkModel, now, opts.Headers)
		if isOther && pinnedAuthID == "" && !quotaReserveSkipped(ctx) {
			// A sibling is reached only by a new selection, which a hard reserve keeps
			// away until it recovers. The failed credentials are left alone: one served
			// despite its reserve is bound to the request, so the retry reaches it again.
			if until, held := hardQuotaReserveUntil(candidate, now); held && !blocked {
				blocked, reason, next = true, blockReasonCooldown, until
			} else if blocked && reason != blockReasonDisabled && next.After(now) {
				next = laterHardQuotaReserveDeadline(candidate, next, now)
			}
		}
		if !blocked {
			snap.hasUnblocked = true
			if !hasExcluded {
				return snap
			}
			if isOther {
				snap.hasOtherUnblocked = true
				return snap
			}
			continue
		}
		if reason == blockReasonCooldown {
			snap.hasQuotaCooldown = true
		}
		// Count every timed auto-recovery toward the pool's earliest reset,
		// including transient non-cooldown blocks (e.g. a short capacity 429
		// or 502/503 transient_error cooldown), matching how selection computes
		// the earliest availability.
		if reason != blockReasonDisabled && !next.IsZero() && next.After(now) {
			if snap.earliest.IsZero() || next.Before(snap.earliest) {
				snap.earliest = next
			}
		}
	}
	return snap
}

// earliestPoolCooldownForModelAt scans the model's candidate credentials with
// the same filters selection uses. It reports:
//   - earliest: the earliest active timed cooldown recovery instant
//   - hasUnblocked: true when at least one eligible candidate is still available
//   - ok: true when no candidate is available and at least one is in a timed cooldown
func (m *Manager) earliestPoolCooldownForModelAt(ctx context.Context, providers []string, model string, opts cliproxyexecutor.Options, now time.Time) (earliest time.Time, hasUnblocked bool, ok bool) {
	snap := m.inspectPoolAvailabilityForModelAt(ctx, providers, model, opts, now, nil, false)
	if snap.hasUnblocked {
		return time.Time{}, true, false
	}
	if snap.totalCandidates > 0 && snap.hasQuotaCooldown && !snap.earliest.IsZero() {
		return snap.earliest, false, true
	}
	return time.Time{}, false, false
}

func observeSelectionCooldownDeadline(dst *time.Time, err error, now time.Time) {
	if dst == nil || err == nil {
		return
	}
	var cooldown *modelCooldownError
	if !errors.As(err, &cooldown) || cooldown == nil || cooldown.resetIn <= 0 {
		return
	}
	candidate := now.Add(cooldown.resetIn)
	if dst.IsZero() || candidate.Before(*dst) {
		*dst = candidate
	}
}

func (m *Manager) annotatePoolCooldownTerminalError(ctx context.Context, providers []string, model string, opts cliproxyexecutor.Options, lastErr error, selectionCooldownDeadline time.Time) error {
	return m.annotatePoolCooldownTerminalErrorWithAttemptedAt(ctx, providers, model, opts, lastErr, selectionCooldownDeadline, nil, time.Now())
}

func (m *Manager) annotatePoolCooldownTerminalErrorWithAttempted(ctx context.Context, providers []string, model string, opts cliproxyexecutor.Options, lastErr error, selectionCooldownDeadline time.Time, attempted map[string]struct{}) error {
	return m.annotatePoolCooldownTerminalErrorWithAttemptedAt(ctx, providers, model, opts, lastErr, selectionCooldownDeadline, attempted, time.Now())
}

func (m *Manager) annotatePoolCooldownTerminalErrorAt(ctx context.Context, providers []string, model string, opts cliproxyexecutor.Options, lastErr error, selectionCooldownDeadline time.Time, now time.Time) error {
	return m.annotatePoolCooldownTerminalErrorWithAttemptedAt(ctx, providers, model, opts, lastErr, selectionCooldownDeadline, nil, now)
}

func (m *Manager) annotatePoolCooldownTerminalErrorWithAttemptedAt(ctx context.Context, providers []string, model string, opts cliproxyexecutor.Options, lastErr error, selectionCooldownDeadline time.Time, attempted map[string]struct{}, now time.Time) error {
	if m == nil || lastErr == nil {
		return lastErr
	}
	switch statusCodeFromError(lastErr) {
	case http.StatusTooManyRequests:
		var marker interface{ IsModelCooldown() bool }
		if errors.As(lastErr, &marker) && marker != nil && marker.IsModelCooldown() {
			return lastErr
		}
		var existing *poolCooldownTerminalError
		if errors.As(lastErr, &existing) && existing != nil {
			return lastErr
		}
		deadline, hasUnblocked, ok := m.earliestPoolCooldownForModelAt(ctx, providers, model, opts, now)
		if hasUnblocked {
			return lastErr
		}
		if !ok && !selectionCooldownDeadline.IsZero() && selectionCooldownDeadline.After(now) {
			deadline = selectionCooldownDeadline
			ok = true
		}
		if !ok {
			return lastErr
		}
		return &poolCooldownTerminalError{cause: lastErr, deadline: deadline}
	case http.StatusBadGateway, http.StatusServiceUnavailable:
		if isAuthUnavailableError(lastErr) {
			return lastErr
		}
		var existing *poolRetryAfterError
		if errors.As(lastErr, &existing) && existing != nil {
			return lastErr
		}
		if !errorHasRetryAfterSignal(lastErr) {
			return lastErr
		}
		snap := m.inspectPoolAvailabilityForModelAt(ctx, providers, model, opts, now, attempted, false)
		if snap.hasOtherUnblocked {
			// At least one eligible credential outside the failed attempt set is
			// currently available, so suppress the single failed credential's backoff.
			return &poolRetryAfterError{cause: lastErr}
		}
		if snap.hasUnblocked {
			return lastErr
		}
		deadline := snap.earliest
		if deadline.IsZero() && !selectionCooldownDeadline.IsZero() && selectionCooldownDeadline.After(now) {
			deadline = selectionCooldownDeadline
		}
		if deadline.IsZero() {
			return lastErr
		}
		return &poolRetryAfterError{cause: lastErr, deadline: deadline}
	default:
		return lastErr
	}
}

// AnnotateMidStreamOverloadRetryAfter reconciles a mid-stream 502/503 Retry-After
// against the credential pool. When another eligible credential for the model is
// currently unblocked across the routed providers, the failed credential's
// Retry-After is suppressed so the client can retry immediately instead of
// stalling on a single-account backoff. When all sibling credentials are blocked
// with timed recovery, Retry-After is clamped to the pool's earliest recovery
// deadline. The pool follows the request's routing profile, resolved here when
// ctx carries none, so a credential its provider policy excludes never counts.
func (m *Manager) AnnotateMidStreamOverloadRetryAfter(ctx context.Context, providers []string, model string, opts cliproxyexecutor.Options, failedAuthID string, err error) error {
	return m.annotateMidStreamOverloadRetryAfterAt(ctx, providers, model, opts, failedAuthID, err, time.Now())
}

func (m *Manager) annotateMidStreamOverloadRetryAfterAt(ctx context.Context, providers []string, model string, opts cliproxyexecutor.Options, failedAuthID string, err error, now time.Time) error {
	if m == nil || err == nil || m.HomeEnabled() {
		return err
	}
	status := statusCodeFromError(err)
	if status != http.StatusBadGateway && status != http.StatusServiceUnavailable {
		return err
	}
	if isAuthUnavailableError(err) {
		return err
	}
	var existing *poolRetryAfterError
	if errors.As(err, &existing) && existing != nil {
		return err
	}
	if !errorHasRetryAfterSignal(err) {
		return err
	}
	var excluded map[string]struct{}
	if trimmedFailed := strings.TrimSpace(failedAuthID); trimmedFailed != "" {
		excluded = map[string]struct{}{trimmedFailed: {}}
	}
	ctx = m.ensureRoutingProfile(ctx)
	snap := m.inspectPoolAvailabilityForModelAt(ctx, providers, model, opts, now, excluded, true)
	if snap.hasOtherUnblocked {
		return &poolRetryAfterError{cause: err}
	}
	if snap.otherCandidates > 0 && !snap.earliest.IsZero() && snap.earliest.After(now) {
		deadline := snap.earliest
		if hint := errorRetryAfterHintDuration(err, now); hint > 0 {
			if failedDeadline := now.Add(hint); failedDeadline.Before(deadline) {
				deadline = failedDeadline
			}
		}
		return &poolRetryAfterError{cause: err, deadline: deadline}
	}
	return err
}

func (m *Manager) warnLogAuthUnavailable(ctx context.Context, providers []string, model string, opts cliproxyexecutor.Options, tried map[string]struct{}, err error) {
	if m == nil || err == nil || !isAuthUnavailableError(err) {
		return
	}
	now := time.Now()
	m.mu.RLock()
	defer m.mu.RUnlock()
	eligibility := authSelectionEligibilityForRequest(ctx, opts)
	pinnedAuthID := pinnedAuthIDFromMetadata(opts.Metadata)
	providerSet := make(map[string]struct{}, len(providers))
	for _, p := range providers {
		if norm := canonicalSchedulingProvider(p); norm != "" && norm != "mixed" {
			providerSet[norm] = struct{}{}
		}
	}
	registryRef := registry.GetGlobalRegistry()

	coolingSummaries := make([]string, 0)
	totalCandidates := 0
	for _, candidate := range m.auths {
		if isAuthDisabled(candidate) {
			continue
		}
		providerKey := canonicalSchedulingProvider(executorKeyFromAuth(candidate))
		if providerKey == "" {
			continue
		}
		if len(providerSet) > 0 {
			if _, ok := providerSet[providerKey]; !ok {
				continue
			}
		}
		if _, ok := m.executorLocked(providerKey); !ok {
			continue
		}
		if pinnedAuthID != "" && candidate.ID != pinnedAuthID {
			continue
		}
		if !eligibility.allows(candidate, model) {
			continue
		}
		if tried != nil {
			if _, used := tried[candidate.ID]; used {
				continue
			}
		}
		if model != "" && !m.authSupportsRouteModel(registryRef, candidate, model) {
			continue
		}
		totalCandidates++
		checkModel := m.selectionModelForAuth(candidate, model)
		blocked, reason, next := isAuthBlockedForModelForRequest(ctx, candidate, checkModel, now, opts.Headers)
		if blocked && reason == blockReasonCooldown {
			coolingSummaries = append(coolingSummaries, authCoolingSummary(candidate, checkModel, next, now))
		}
	}

	if len(coolingSummaries) > 0 {
		sort.Strings(coolingSummaries)
		entry := logEntryWithRequestID(ctx)
		providerText := strings.Join(providers, ",")
		if len(providers) == 1 {
			entry.Warnf("auth unavailable: %d of %d candidate(s) for model %q (provider=%s) are in cooldown: %s", len(coolingSummaries), totalCandidates, model, providerText, strings.Join(coolingSummaries, ", "))
		} else {
			entry.Warnf("auth unavailable: %d of %d candidate(s) for model %q (providers=%s) are in cooldown: %s", len(coolingSummaries), totalCandidates, model, providerText, strings.Join(coolingSummaries, ", "))
		}
	}
}
