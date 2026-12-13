package auth

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

func TestManagerObserveQuotaProbePreservesRuntimeState(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	reset := time.Now().Add(time.Hour)
	base, errRegister := manager.Register(context.Background(), &Auth{
		ID: "probe-codex", Provider: "codex", Status: StatusError,
		Unavailable: true, NextRetryAfter: reset, Success: 12, Failed: 3,
		Metadata:  map[string]any{"access_token": "unchanged"},
		LastError: &Error{Code: "rate_limit", HTTPStatus: 429},
		Quota:     QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: reset, BackoffLevel: 2},
		ModelStates: map[string]*ModelState{
			"test-model": {Status: StatusError, Unavailable: true, NextRetryAfter: reset,
				Quota: QuotaState{Exceeded: true, NextRecoverAt: reset}},
		},
	})
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	startedAt := time.Now().Add(-time.Second)
	// Pin UpdatedAt before the probe and send an otherwise available probe, so
	// only the limit-reached flag keeps it from releasing the credential_quota
	// block.
	manager.auths[base.ID].UpdatedAt = startedAt.Add(-time.Hour)
	base = manager.auths[base.ID].Clone()
	resetAt := strconv.FormatInt(reset.Unix(), 10)
	headers := http.Header{
		"X-Codex-Allowed": {"true"}, "X-Codex-Limit-Reached": {"true"},
		"X-Codex-Primary-Used-Percent": {"25"}, "X-Codex-Primary-Reset-At": {resetAt},
		"Authorization": {"ignored"},
	}
	if !manager.ObserveQuotaProbe(base, headers, startedAt) {
		t.Fatal("expected observation to be recorded")
	}
	got, exists := manager.GetByID(base.ID)
	if !exists {
		t.Fatal("credential missing")
	}
	want := base.Clone()
	want.Generation++
	want.Quota.ObservedAt = startedAt
	want.Quota.Signals = map[string]string{
		"X-Codex-Allowed": "true", "X-Codex-Limit-Reached": "true",
		"X-Codex-Primary-Used-Percent": "25", "X-Codex-Primary-Reset-At": resetAt,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("probe changed unrelated state: got %+v, want %+v", got, want)
	}
	manager.scheduler.mu.Lock()
	scheduled := manager.scheduler.providers[base.Provider].auths[base.ID].auth.Clone()
	manager.scheduler.mu.Unlock()
	if !reflect.DeepEqual(scheduled, want) {
		t.Fatal("scheduler did not receive the current quota snapshot")
	}
	headers.Set("X-Codex-Primary-Used-Percent", "90")
	if got.Quota.Signals["X-Codex-Primary-Used-Percent"] != "25" {
		t.Fatal("observation retained mutable caller-owned headers")
	}
}

func TestManagerObserveQuotaProbeRejectsStaleAndUnrelatedObservations(t *testing.T) {
	for _, test := range []string{"newer snapshot", "replaced registration", "changed credentials", "changed account", "wrong provider", "removed", "zero timestamp", "empty headers"} {
		t.Run(test, func(t *testing.T) {
			manager := NewManager(nil, nil, nil)
			base, errRegister := manager.Register(context.Background(), &Auth{
				ID: "probe-stale", Provider: "codex", Metadata: map[string]any{"access_token": "original"},
			})
			if errRegister != nil {
				t.Fatal(errRegister)
			}
			startedAt := time.Unix(1700000000, 0)
			headers := http.Header{"X-Codex-Primary-Used-Percent": {"20"}}
			switch test {
			case "newer snapshot":
				manager.auths[base.ID].Quota = QuotaState{
					ObservedAt: startedAt.Add(time.Second), Signals: map[string]string{"X-Codex-Primary-Used-Percent": "95"},
				}
			case "replaced registration":
				manager.auths[base.ID].RegistrationEpoch++
			case "changed credentials":
				manager.auths[base.ID].Metadata["access_token"] = "replacement"
			case "changed account":
				manager.auths[base.ID].Metadata["account_id"] = "replacement"
			case "wrong provider":
				base.Provider = "claude"
			case "removed":
				delete(manager.auths, base.ID)
			case "zero timestamp":
				startedAt = time.Time{}
			case "empty headers":
				headers = nil
			}
			before := manager.auths[base.ID].Clone()
			if manager.ObserveQuotaProbe(base, headers, startedAt) {
				t.Fatal("unexpected observation")
			}
			if !reflect.DeepEqual(manager.auths[base.ID], before) {
				t.Fatal("rejected observation changed credential state")
			}
		})
	}
}

func TestQuotaProbeShowsAvailable(t *testing.T) {
	now := time.Unix(1700000000, 0)
	observedAt := now.Add(-time.Minute)
	reset := "1700003600"
	codex := func(overrides map[string]string, drop ...string) map[string]string {
		signals := map[string]string{
			"X-Codex-Allowed": "true", "X-Codex-Limit-Reached": "false",
			"X-Codex-Primary-Used-Percent": "0", "X-Codex-Primary-Reset-At": reset,
			"X-Codex-Secondary-Used-Percent": "40", "X-Codex-Secondary-Reset-At": reset,
		}
		for key, value := range overrides {
			signals[key] = value
		}
		for _, key := range drop {
			delete(signals, key)
		}
		return signals
	}
	claude := func(overrides map[string]string, drop ...string) map[string]string {
		signals := map[string]string{
			"Anthropic-Ratelimit-Unified-5h-Utilization": "0", "Anthropic-Ratelimit-Unified-5h-Reset": reset,
			"Anthropic-Ratelimit-Unified-7d-Utilization": "0.4", "Anthropic-Ratelimit-Unified-7d-Reset": reset,
		}
		for key, value := range overrides {
			signals[key] = value
		}
		for _, key := range drop {
			delete(signals, key)
		}
		return signals
	}
	incomplete := map[string]string{QuotaProbeIncompleteHeader: "true"}
	for _, test := range []struct {
		name, provider string
		signals        map[string]string
		want           bool
	}{
		{name: "codex available", provider: "codex", signals: codex(nil), want: true},
		{name: "codex limit reached", provider: "codex", signals: codex(map[string]string{"X-Codex-Limit-Reached": "true"})},
		{name: "codex not allowed", provider: "codex", signals: codex(map[string]string{"X-Codex-Allowed": "false"})},
		{name: "codex limit flag absent", provider: "codex", signals: codex(nil, "X-Codex-Limit-Reached")},
		{name: "codex allowed flag absent", provider: "codex", signals: codex(nil, "X-Codex-Allowed")},
		{name: "codex window exhausted", provider: "codex", signals: codex(map[string]string{"X-Codex-Secondary-Used-Percent": "100"})},
		{name: "codex no windows", provider: "codex", signals: codex(nil,
			"X-Codex-Primary-Used-Percent", "X-Codex-Primary-Reset-At", "X-Codex-Secondary-Used-Percent", "X-Codex-Secondary-Reset-At")},
		{name: "codex incomplete", provider: "codex", signals: codex(incomplete)},
		{name: "codex additional limit reached", provider: "codex",
			signals: codex(map[string]string{QuotaProbeAdditionalLimitReachedHeader: "true"})},
		{name: "codex primary only", provider: "codex", want: true,
			signals: codex(nil, "X-Codex-Secondary-Used-Percent", "X-Codex-Secondary-Reset-At")},
		// A window routing skips for its reset may still be exhausted.
		{name: "codex exhausted window with millisecond reset", provider: "codex",
			signals: codex(map[string]string{"X-Codex-Secondary-Used-Percent": "100", "X-Codex-Secondary-Reset-At": "1700003600000"})},
		{name: "codex window with expired reset", provider: "codex",
			signals: codex(map[string]string{"X-Codex-Secondary-Reset-At": "1699990000"})},
		{name: "claude available", provider: "claude", signals: claude(nil), want: true},
		{name: "claude window exhausted", provider: "claude", signals: claude(map[string]string{"Anthropic-Ratelimit-Unified-7d-Utilization": "1"})},
		{name: "claude no windows", provider: "claude", signals: claude(nil,
			"Anthropic-Ratelimit-Unified-5h-Utilization", "Anthropic-Ratelimit-Unified-5h-Reset",
			"Anthropic-Ratelimit-Unified-7d-Utilization", "Anthropic-Ratelimit-Unified-7d-Reset")},
		{name: "claude incomplete", provider: "claude", signals: claude(incomplete)},
		{name: "claude seven day only", provider: "claude", want: true,
			signals: claude(nil, "Anthropic-Ratelimit-Unified-5h-Utilization", "Anthropic-Ratelimit-Unified-5h-Reset")},
		{name: "claude exhausted window with expired reset", provider: "claude",
			signals: claude(map[string]string{"Anthropic-Ratelimit-Unified-7d-Utilization": "1", "Anthropic-Ratelimit-Unified-7d-Reset": "1699990000"})},
		{name: "claude window with unparseable reset", provider: "claude",
			signals: claude(map[string]string{"Anthropic-Ratelimit-Unified-7d-Reset": "soon"})},
		{name: "claude windows unstarted", provider: "claude", want: true,
			signals: claude(map[string]string{"Anthropic-Ratelimit-Unified-7d-Utilization": "0"},
				"Anthropic-Ratelimit-Unified-5h-Reset", "Anthropic-Ratelimit-Unified-7d-Reset")},
		{name: "claude unstarted window beside exhausted window", provider: "claude",
			signals: claude(map[string]string{"Anthropic-Ratelimit-Unified-7d-Utilization": "1"},
				"Anthropic-Ratelimit-Unified-5h-Reset")},
		{name: "claude unstarted window beside expired window", provider: "claude",
			signals: claude(map[string]string{"Anthropic-Ratelimit-Unified-7d-Reset": "1699990000"},
				"Anthropic-Ratelimit-Unified-5h-Reset")},
	} {
		t.Run(test.name, func(t *testing.T) {
			quota := QuotaState{ObservedAt: observedAt, Signals: test.signals}
			if got := quotaProbeShowsAvailable(test.provider, quota, now); got != test.want {
				t.Fatalf("quotaProbeShowsAvailable() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestManagerObserveQuotaProbeKeepsIncompleteMarker(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	base, errRegister := manager.Register(context.Background(), &Auth{
		ID: "probe-incomplete-marker", Provider: "codex", Metadata: map[string]any{"access_token": "token"},
	})
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	startedAt := time.Now().Add(-time.Second)
	manager.auths[base.ID].Quota.ObservedAt = startedAt.Add(-time.Minute)
	headers := http.Header{"X-Codex-Primary-Used-Percent": {"0"}, QuotaProbeIncompleteHeader: {"true"}}
	if !manager.ObserveQuotaProbe(base, headers, startedAt) {
		t.Fatal("expected observation to be recorded")
	}
	got, _ := manager.GetByID(base.ID)
	if got.Quota.Signals[QuotaProbeIncompleteHeader] != "true" {
		t.Fatalf("signals = %v, want the incomplete marker", got.Quota.Signals)
	}
	var generation QuotaState
	if !generation.ObserveResponseHeadersForProvider("codex", headers, startedAt) {
		t.Fatal("expected the generation observation to be recorded")
	}
	if generation.Signals[QuotaProbeIncompleteHeader] != "" {
		t.Fatal("generation responses must not store the probe marker")
	}
}

// registerQuotaBlockedAuth registers a credential in an active auth-level
// credential_quota cooldown with a quota-blocked model. UpdatedAt and the quota
// observation are pinned before startedAt, since Register stamps UpdatedAt.
func registerQuotaBlockedAuth(t *testing.T, manager *Manager, id, provider string, startedAt time.Time) *Auth {
	t.Helper()
	recoverAt := time.Now().Add(48 * time.Hour)
	base, errRegister := manager.Register(context.Background(), &Auth{
		ID: id, Provider: provider, Status: StatusError,
		Unavailable: true, NextRetryAfter: recoverAt,
		Metadata:  map[string]any{"access_token": "token"},
		LastError: &Error{Code: "rate_limit", HTTPStatus: 429},
		Quota:     QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: recoverAt},
		ModelStates: map[string]*ModelState{
			"test-model": {Status: StatusError, Unavailable: true, NextRetryAfter: recoverAt,
				Quota: QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: recoverAt}},
		},
	})
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	current := manager.auths[base.ID]
	current.UpdatedAt = startedAt.Add(-time.Hour)
	current.Quota.ObservedAt = startedAt.Add(-time.Hour)
	if !current.Quota.Exceeded || !current.Unavailable {
		t.Fatal("fixture lost its credential_quota block on Register")
	}
	return base
}

func availableProbeHeaders(provider string) http.Header {
	reset := strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10)
	if provider == "claude" {
		return http.Header{
			"Anthropic-Ratelimit-Unified-5h-Utilization": {"0"}, "Anthropic-Ratelimit-Unified-5h-Reset": {reset},
			"Anthropic-Ratelimit-Unified-7d-Utilization": {"0"}, "Anthropic-Ratelimit-Unified-7d-Reset": {reset},
		}
	}
	return http.Header{
		"X-Codex-Allowed": {"true"}, "X-Codex-Limit-Reached": {"false"},
		"X-Codex-Primary-Used-Percent": {"0"}, "X-Codex-Primary-Reset-At": {reset},
		"X-Codex-Secondary-Used-Percent": {"0"}, "X-Codex-Secondary-Reset-At": {reset},
	}
}

func assertQuotaCooldownCleared(t *testing.T, manager *Manager, id string) {
	t.Helper()
	got, exists := manager.GetByID(id)
	if !exists {
		t.Fatal("credential missing")
	}
	if got.Quota.Exceeded || got.Unavailable || !got.NextRetryAfter.IsZero() || got.Status != StatusActive {
		t.Fatalf("auth cooldown not cleared: quota=%+v unavailable=%v retry=%v status=%v",
			got.Quota, got.Unavailable, got.NextRetryAfter, got.Status)
	}
	if len(got.Quota.Signals) == 0 {
		t.Fatal("reset dropped the probe observation")
	}
	for model, state := range got.ModelStates {
		if state.Unavailable || state.Quota.Exceeded || !state.NextRetryAfter.IsZero() {
			t.Fatalf("model %s cooldown not cleared: %+v", model, state)
		}
	}
}

func TestManagerObserveQuotaProbeResetsCredentialQuotaCooldown(t *testing.T) {
	for _, test := range []struct {
		name, provider string
		headers        http.Header
	}{
		{name: "codex", provider: "codex", headers: availableProbeHeaders("codex")},
		{name: "claude", provider: "claude", headers: availableProbeHeaders("claude")},
		// Unused windows that have not started carry no reset.
		{name: "claude unstarted windows", provider: "claude", headers: http.Header{
			"Anthropic-Ratelimit-Unified-5h-Utilization": {"0"}, "Anthropic-Ratelimit-Unified-7d-Utilization": {"0"},
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			manager := NewManager(nil, nil, nil)
			startedAt := time.Now().Add(-time.Second)
			base := registerQuotaBlockedAuth(t, manager, "probe-reset-"+strings.ReplaceAll(test.name, " ", "-"), test.provider, startedAt)
			if !manager.ObserveQuotaProbe(base, test.headers, startedAt) {
				t.Fatal("expected observation to be recorded")
			}
			assertQuotaCooldownCleared(t, manager, base.ID)
			manager.scheduler.mu.Lock()
			scheduled := manager.scheduler.providers[test.provider].auths[base.ID].auth.Clone()
			manager.scheduler.mu.Unlock()
			if scheduled.Quota.Exceeded || scheduled.Unavailable {
				t.Fatal("scheduler kept the released cooldown")
			}
		})
	}
}

func TestManagerObserveQuotaProbeResetRefreshesRegistryAndStores(t *testing.T) {
	const authID = "probe-reset-stores"
	store := &countingStore{}
	cooldownStore := &recordingCooldownStateStore{}
	manager := NewManager(store, nil, nil)
	manager.SetCooldownStateStore(cooldownStore)
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(authID, "codex", []*registry.ModelInfo{{ID: "test-model"}})
	t.Cleanup(func() { reg.UnregisterClient(authID) })
	startedAt := time.Now().Add(-time.Second)
	base := registerQuotaBlockedAuth(t, manager, authID, "codex", startedAt)
	reg.SetModelQuotaExceeded(authID, "test-model")
	reg.SuspendClientModel(authID, "test-model", "quota")
	if !reg.IsModelSuspendedForClient(authID, "test-model") {
		t.Fatal("fixture model is not suspended in the registry")
	}

	// A probe that does not qualify only records the observation.
	limited := availableProbeHeaders("codex")
	limited.Set("X-Codex-Limit-Reached", "true")
	savesBefore := store.saveCount.Load()
	if !manager.ObserveQuotaProbe(base, limited, startedAt) {
		t.Fatal("expected observation to be recorded")
	}
	if got := store.saveCount.Load(); got != savesBefore {
		t.Fatalf("probe without reset saved the credential %d times", got-savesBefore)
	}
	if !reg.IsModelSuspendedForClient(authID, "test-model") {
		t.Fatal("probe without reset released the registry suspension")
	}

	cooldownSavesBefore := cooldownStore.saveCount.Load()
	if !manager.ObserveQuotaProbe(base, availableProbeHeaders("codex"), startedAt) {
		t.Fatal("expected observation to be recorded")
	}
	assertQuotaCooldownCleared(t, manager, authID)
	if got := store.saveCount.Load(); got != savesBefore+1 {
		t.Fatalf("auth store saves after reset = %d, want 1", got-savesBefore)
	}
	if reg.IsModelSuspendedForClient(authID, "test-model") {
		t.Fatal("reset kept the registry suspension")
	}
	if cooldownStore.saveCount.Load() == cooldownSavesBefore {
		t.Fatal("reset did not persist the cooldown store")
	}
	for _, record := range cooldownStore.savedRecords() {
		if record.AuthID == authID {
			t.Fatalf("cooldown store kept a record for the released credential: %+v", record)
		}
	}
}

func TestManagerObserveQuotaProbeResetKeepsReleaseWhenPersistFails(t *testing.T) {
	manager := NewManager(&mockFailingAuthStoreForResetQuota{saveErr: errors.New("simulated disk write failure")}, nil, nil)
	startedAt := time.Now().Add(-time.Second)
	base := registerQuotaBlockedAuth(t, manager, "probe-reset-persist-error", "codex", startedAt)
	// The persist error is only logged: the probe still reports the observation
	// and the release stays in memory.
	if !manager.ObserveQuotaProbe(base, availableProbeHeaders("codex"), startedAt) {
		t.Fatal("expected observation to be recorded")
	}
	assertQuotaCooldownCleared(t, manager, base.ID)
}

func TestManagerObserveQuotaProbeResetClearsNonQuotaModelCooldowns(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	startedAt := time.Now().Add(-time.Second)
	base := registerQuotaBlockedAuth(t, manager, "probe-reset-transient", "codex", startedAt)
	manager.auths[base.ID].ModelStates["other-model"] = &ModelState{
		Status: StatusError, Unavailable: true, NextRetryAfter: time.Now().Add(10 * time.Minute),
		LastError: &Error{Code: "transient_error", HTTPStatus: 502},
	}
	if !manager.ObserveQuotaProbe(base, availableProbeHeaders("codex"), startedAt) {
		t.Fatal("expected observation to be recorded")
	}
	// Accepted side effect: the reset matches /routing/cooldown/reset, so the
	// transient model cooldown is released together with the quota block.
	assertQuotaCooldownCleared(t, manager, base.ID)
	got, _ := manager.GetByID(base.ID)
	if state := got.ModelStates["other-model"]; state.LastError != nil || state.Status != StatusActive {
		t.Fatalf("transient model state not reset: %+v", state)
	}
}

func TestManagerObserveQuotaProbeKeepsCooldownWithoutReset(t *testing.T) {
	for _, test := range []string{"model-only quota block", "expired credential quota", "updated during probe", "disabled", "status disabled", "unauthorized"} {
		t.Run(test, func(t *testing.T) {
			manager := NewManager(nil, nil, nil)
			startedAt := time.Now().Add(-time.Second)
			base := registerQuotaBlockedAuth(t, manager, "probe-keep-"+strings.ReplaceAll(test, " ", "-"), "codex", startedAt)
			current := manager.auths[base.ID]
			switch test {
			case "model-only quota block":
				// A model quota block aggregates onto the auth as reason "quota".
				current.Quota.Reason = "quota"
				current.ModelStates["test-model"].Quota.Reason = "quota"
			case "expired credential quota":
				current.Quota.NextRecoverAt = startedAt.Add(-time.Minute)
			case "updated during probe":
				current.UpdatedAt = startedAt.Add(time.Millisecond)
			case "disabled":
				current.Disabled = true
			case "status disabled":
				current.Status = StatusDisabled
			case "unauthorized":
				current.NextRetryAfter = time.Time{}
				current.NextRefreshAfter = time.Time{}
				current.LastError = &Error{Code: "unauthorized", HTTPStatus: 401}
				if !hasUnauthorizedAuthFailure(current) {
					t.Fatal("fixture is not a terminal unauthorized failure")
				}
			}
			if !hasActiveModelQuotaBlock(current) {
				t.Fatal("fixture has no model quota block before probing")
			}
			if !manager.ObserveQuotaProbe(base, availableProbeHeaders("codex"), startedAt) {
				t.Fatal("expected observation to be recorded")
			}
			got, _ := manager.GetByID(base.ID)
			if state := got.ModelStates["test-model"]; !state.Unavailable || !state.Quota.Exceeded {
				t.Fatalf("model quota block released: %+v", state)
			}
			if !got.Quota.Exceeded {
				t.Fatalf("auth quota block released: %+v", got.Quota)
			}
			if got.Quota.Signals["X-Codex-Limit-Reached"] != "false" {
				t.Fatal("probe observation not recorded")
			}
		})
	}
}

func TestManagerObserveQuotaProbeKeepsCooldownCausedOutsideProbe(t *testing.T) {
	claudeFiveHourOnly := availableProbeHeaders("claude")
	claudeFiveHourOnly.Del("Anthropic-Ratelimit-Unified-7d-Utilization")
	claudeFiveHourOnly.Del("Anthropic-Ratelimit-Unified-7d-Reset")
	claudeSevenDayOnly := availableProbeHeaders("claude")
	claudeSevenDayOnly.Del("Anthropic-Ratelimit-Unified-5h-Utilization")
	claudeSevenDayOnly.Del("Anthropic-Ratelimit-Unified-5h-Reset")
	causeUntil := time.Now().Add(time.Hour)
	for _, test := range []struct {
		name, provider string
		lastError      *Error
		cause          quotaProbeCause
		signals        map[string]string
		headers        http.Header
	}{
		// The mark outlives a later error that replaced LastError.
		{name: "codex account quota mark", provider: "codex", cause: quotaProbeCause{hiddenUntil: causeUntil},
			lastError: &Error{Code: "transient_error", HTTPStatus: 502}},
		// The mark outlives a longer rejection that replaced the cooldown signals.
		{name: "claude model family mark", provider: "claude", cause: quotaProbeCause{hiddenUntil: causeUntil},
			signals: map[string]string{
				"Anthropic-Ratelimit-Unified-Status":    "rejected",
				"Anthropic-Ratelimit-Unified-7d-Status": "rejected",
			}},
		{name: "claude seven day mark missing from probe", provider: "claude", headers: claudeFiveHourOnly,
			cause: quotaProbeCause{claude7dUntil: causeUntil}, signals: map[string]string{
				"Anthropic-Ratelimit-Unified-Status":    "rejected",
				"Anthropic-Ratelimit-Unified-5h-Status": "rejected",
			}},
		{name: "codex insufficient quota", provider: "codex",
			lastError: &Error{HTTPStatus: 429, Message: `{"error":{"type":"insufficient_quota","message":"You exceeded your current quota."}}`}},
		{name: "codex credit balance exhausted", provider: "codex",
			lastError: &Error{HTTPStatus: 429, Message: `{"error":{"code":"credit_balance_exhausted","message":"Credits exhausted."}}`}},
		{name: "codex subscription sharing limit", provider: "codex",
			lastError: &Error{HTTPStatus: 429, Message: `{"error":{"code":"subscription_sharing_usage_limit_exceeded","message":"The ChatGPT user has reached their Subscription Sharing usage limit."}}`}},
		{name: "claude model family claim", provider: "claude", signals: map[string]string{
			"Anthropic-Ratelimit-Unified-Status":               "rejected",
			"Anthropic-Ratelimit-Unified-5h-Status":            "allowed",
			"Anthropic-Ratelimit-Unified-7d-Status":            "allowed",
			"Anthropic-Ratelimit-Unified-Representative-Claim": "seven_day_opus",
		}},
		{name: "claude model family window", provider: "claude", signals: map[string]string{
			"Anthropic-Ratelimit-Unified-Status":         "rejected",
			"Anthropic-Ratelimit-Unified-7d_opus-Status": "rejected",
		}},
		// A rejected shared window the probe leaves out may still be exhausted.
		{name: "claude rejected seven day missing from probe", provider: "claude", headers: claudeFiveHourOnly,
			signals: map[string]string{
				"Anthropic-Ratelimit-Unified-Status":    "rejected",
				"Anthropic-Ratelimit-Unified-7d-Status": "rejected",
			}},
		{name: "claude five hour claim missing from probe", provider: "claude", headers: claudeSevenDayOnly,
			signals: map[string]string{
				"Anthropic-Ratelimit-Unified-Status":               "rejected",
				"Anthropic-Ratelimit-Unified-Representative-Claim": "five_hour",
			}},
	} {
		t.Run(test.name, func(t *testing.T) {
			manager := NewManager(nil, nil, nil)
			startedAt := time.Now().Add(-time.Second)
			base := registerQuotaBlockedAuth(t, manager, "probe-keep-cause-"+strings.ReplaceAll(test.name, " ", "-"), test.provider, startedAt)
			current := manager.auths[base.ID]
			if test.lastError != nil {
				current.LastError = test.lastError
			}
			current.credQuotaProbeCause = test.cause
			current.Quota.cooldownSignals = test.signals
			headers := test.headers
			if headers == nil {
				headers = availableProbeHeaders(test.provider)
			}
			if !manager.ObserveQuotaProbe(base, headers, startedAt) {
				t.Fatal("expected observation to be recorded")
			}
			got, _ := manager.GetByID(base.ID)
			if !got.Quota.Exceeded || !hasActiveModelQuotaBlock(got) {
				t.Fatalf("probe released a cooldown it cannot see: quota=%+v", got.Quota)
			}
			if len(got.Quota.Signals) == 0 {
				t.Fatal("probe observation not recorded")
			}
		})
	}
}

func TestManagerObserveQuotaProbeResetsClaudeSharedWindowRejection(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	startedAt := time.Now().Add(-time.Second)
	base := registerQuotaBlockedAuth(t, manager, "probe-reset-claude-7d-rejection", "claude", startedAt)
	manager.auths[base.ID].Quota.cooldownSignals = map[string]string{
		"Anthropic-Ratelimit-Unified-Status":               "rejected",
		"Anthropic-Ratelimit-Unified-7d-Status":            "rejected",
		"Anthropic-Ratelimit-Unified-Representative-Claim": "seven_day",
	}
	if !manager.ObserveQuotaProbe(base, availableProbeHeaders("claude"), startedAt) {
		t.Fatal("expected observation to be recorded")
	}
	assertQuotaCooldownCleared(t, manager, base.ID)
}

func hasActiveModelQuotaBlock(auth *Auth) bool {
	state := auth.ModelStates["test-model"]
	return state != nil && state.Unavailable && state.Quota.Exceeded
}

// TestManagerObserveQuotaProbeAfterLaterModelError arms a Codex block, lets a
// later 502 on another model replace LastError, and probes the live manager, a
// restarted one restored from the cooldown store, and one after a credential
// reload. An account-wide quota block must survive all three.
func TestManagerObserveQuotaProbeAfterLaterModelError(t *testing.T) {
	for _, test := range []struct {
		name    string
		cause   *Error
		release bool
	}{
		{name: "account quota kept", cause: &Error{HTTPStatus: http.StatusTooManyRequests,
			Message: `{"error":{"type":"insufficient_quota","message":"You exceeded your current quota."}}`}},
		{name: "usage limit released", release: true,
			cause: &Error{HTTPStatus: http.StatusTooManyRequests, Code: "usage_limit_reached", Message: "usage limit reached"}},
	} {
		for _, via := range []string{"live", "restart", "reload"} {
			t.Run(test.name+" "+via, func(t *testing.T) {
				withQuotaCooldownEnabled(t)
				ctx := context.Background()
				authID := "probe-later-error-" + strings.ReplaceAll(test.name+" "+via, " ", "-")
				newAuth := func() *Auth {
					return &Auth{ID: authID, Provider: "codex", Status: StatusActive, Metadata: map[string]any{"access_token": "token"}}
				}
				manager := NewManager(nil, nil, nil)
				if _, errRegister := manager.Register(ctx, newAuth()); errRegister != nil {
					t.Fatal(errRegister)
				}
				for _, model := range []string{"model-a", "model-b"} {
					manager.MarkResult(ctx, Result{AuthID: authID, Provider: "codex", Model: model, Success: true})
				}
				retry := 48 * time.Hour
				manager.MarkResult(ctx, Result{AuthID: authID, Provider: "codex", Model: "model-a",
					Error: test.cause, RetryAfter: &retry, CredentialScope: true})
				// An in-flight request on another model fails after the block was
				// armed and replaces LastError.
				manager.MarkResult(ctx, Result{AuthID: authID, Provider: "codex", Model: "model-b",
					Error: &Error{Code: "transient_error", HTTPStatus: http.StatusBadGateway, Message: "bad gateway"}})
				switch via {
				case "restart":
					store := NewFileCooldownStateStore(t.TempDir())
					if errSave := store.Save(ctx, manager.cooldownStateRecordsSnapshot()); errSave != nil {
						t.Fatal(errSave)
					}
					manager = NewManager(nil, nil, nil)
					if _, errRegister := manager.Register(ctx, newAuth()); errRegister != nil {
						t.Fatal(errRegister)
					}
					manager.SetCooldownStateStore(store)
					if errRestore := manager.RestoreCooldownStates(ctx); errRestore != nil {
						t.Fatal(errRestore)
					}
				case "reload":
					// A fresh snapshot of the credential carries no runtime state.
					if _, errUpdate := manager.Update(ctx, newAuth()); errUpdate != nil {
						t.Fatal(errUpdate)
					}
				}
				current := manager.auths[authID]
				// The reload carries no LastError; elsewhere it is the later 502.
				if quotaErrorHiddenFromProbe(current.LastError) || (via != "reload" && current.LastError.HTTPStatus != http.StatusBadGateway) {
					t.Fatalf("fixture LastError = %+v, want one that hides the account quota cause", current.LastError)
				}
				if !current.Quota.Exceeded || current.Quota.Reason != "credential_quota" || !current.Quota.NextRecoverAt.After(time.Now()) {
					t.Fatalf("fixture has no active credential_quota block: %+v", current.Quota)
				}
				startedAt := time.Now().Add(-time.Second)
				current.UpdatedAt = startedAt.Add(-time.Hour)
				current.Quota.ObservedAt = startedAt.Add(-time.Hour)
				if !manager.ObserveQuotaProbe(current.Clone(), availableProbeHeaders("codex"), startedAt) {
					t.Fatal("expected observation to be recorded")
				}
				if test.release {
					assertQuotaCooldownCleared(t, manager, authID)
					return
				}
				got, _ := manager.GetByID(authID)
				if !got.Quota.Exceeded || got.Quota.Reason != "credential_quota" {
					t.Fatalf("probe released an account quota block after a later error: %+v", got.Quota)
				}
			})
		}
	}
}

func TestNoteCredentialQuotaProbeCause(t *testing.T) {
	billing := &Error{HTTPStatus: http.StatusTooManyRequests, Message: `{"error":{"code":"credit_balance_exhausted"}}`}
	usage := &Error{HTTPStatus: http.StatusTooManyRequests, Code: "usage_limit_reached"}
	now := time.Now()
	day, threeDays := now.Add(24*time.Hour), now.Add(72*time.Hour)
	auth := &Auth{Provider: "codex"}
	noteCredentialQuotaProbeCause(auth, billing, nil, day, false)
	if !auth.credQuotaProbeCause.hiddenUntil.Equal(day) {
		t.Fatalf("account quota error marked the block until %v, want %v", auth.credQuotaProbeCause.hiddenUntil, day)
	}
	noteCredentialQuotaProbeCause(auth, usage, nil, threeDays, true)
	if !auth.credQuotaProbeCause.hiddenUntil.Equal(day) {
		t.Fatalf("a later usage limit moved the mark of the still active block to %v, want %v", auth.credQuotaProbeCause.hiddenUntil, day)
	}
	noteCredentialQuotaProbeCause(auth, usage, nil, threeDays, false)
	if !auth.credQuotaProbeCause.isZero() {
		t.Fatalf("a new block kept the mark of an expired one: %+v", auth.credQuotaProbeCause)
	}

	claude := &Auth{Provider: "claude"}
	noteCredentialQuotaProbeCause(claude, billing, nil, day, false)
	if !claude.credQuotaProbeCause.isZero() {
		t.Fatalf("a Claude block got a cause from a Codex error code: %+v", claude.credQuotaProbeCause)
	}
	noteCredentialQuotaProbeCause(claude, usage, map[string]string{
		"Anthropic-Ratelimit-Unified-Status":               "rejected",
		"Anthropic-Ratelimit-Unified-Representative-Claim": "seven_day_opus",
	}, day, false)
	noteCredentialQuotaProbeCause(claude, usage, map[string]string{
		"Anthropic-Ratelimit-Unified-Status":               "rejected",
		"Anthropic-Ratelimit-Unified-5h-Status":            "rejected",
		"Anthropic-Ratelimit-Unified-Representative-Claim": "seven_day",
	}, threeDays, true)
	// Each requirement keeps the deadline of its own cause.
	want := quotaProbeCause{hiddenUntil: day, claude5hUntil: threeDays, claude7dUntil: threeDays}
	if !claude.credQuotaProbeCause.equal(want) {
		t.Fatalf("overlapping Claude rejections = %+v, want %+v", claude.credQuotaProbeCause, want)
	}
	if got := claude.credQuotaProbeCause.claudeWindowsAt(day.Add(time.Hour)); len(got) != 2 {
		t.Fatalf("shared windows after the model-family limit ended = %v, want 5h and 7d", got)
	}
}

// TestManagerObserveQuotaProbeClaudeOverlappingRejections arms a Claude block
// with a 24-hour model-family rejection; a 72-hour shared seven_day rejection
// then replaces the cooldown signals. A healthy probe of the shared windows must
// keep the block while the model-family limit lasts, and release it once that
// limit has ended.
func TestManagerObserveQuotaProbeClaudeOverlappingRejections(t *testing.T) {
	for _, familyEnded := range []bool{false, true} {
		t.Run("model family ended "+strconv.FormatBool(familyEnded), func(t *testing.T) {
			withQuotaCooldownEnabled(t)
			manager := NewManager(nil, nil, nil)
			authID := "probe-claude-overlapping-rejections-" + strconv.FormatBool(familyEnded)
			if _, errRegister := manager.Register(context.Background(), &Auth{
				ID: authID, Provider: "claude", Status: StatusActive, Metadata: map[string]any{"access_token": "token"},
			}); errRegister != nil {
				t.Fatal(errRegister)
			}
			manager.MarkResult(context.Background(), Result{AuthID: authID, Provider: "claude", Model: "test-model", Success: true})
			reject := func(retry time.Duration, headers http.Header) {
				ctx := internallogging.WithResponseHeadersHolder(context.Background())
				internallogging.SetResponseHeaders(ctx, headers)
				manager.MarkResult(ctx, Result{AuthID: authID, Provider: "claude", Model: "test-model", RetryAfter: &retry,
					CredentialScope: true, Error: &Error{HTTPStatus: http.StatusTooManyRequests, Message: "rate limited"}})
			}
			armedAt := time.Now()
			reject(24*time.Hour, http.Header{
				"Anthropic-Ratelimit-Unified-Status":               {"rejected"},
				"Anthropic-Ratelimit-Unified-Representative-Claim": {"seven_day_opus"},
			})
			reject(72*time.Hour, http.Header{
				"Anthropic-Ratelimit-Unified-Status":               {"rejected"},
				"Anthropic-Ratelimit-Unified-7d-Status":            {"rejected"},
				"Anthropic-Ratelimit-Unified-Representative-Claim": {"seven_day"},
			})
			current := manager.auths[authID]
			if claim := quotaSignal(current.Quota.cooldownSignals, "Anthropic-Ratelimit-Unified-Representative-Claim"); claim != "seven_day" {
				t.Fatalf("fixture cooldown signals kept claim %q, want the later seven_day rejection", claim)
			}
			if !current.Quota.Exceeded || current.Quota.Reason != "credential_quota" {
				t.Fatalf("fixture has no credential_quota block: %+v", current.Quota)
			}
			cause := current.credQuotaProbeCause
			assertNearTime(t, "model-family deadline", cause.hiddenUntil, armedAt.Add(24*time.Hour))
			assertNearTime(t, "seven_day deadline", cause.claude7dUntil, armedAt.Add(72*time.Hour))
			if familyEnded {
				current.credQuotaProbeCause.hiddenUntil = time.Now().Add(-time.Second)
			}
			startedAt := time.Now().Add(-time.Second)
			current.UpdatedAt = startedAt.Add(-time.Hour)
			current.Quota.ObservedAt = startedAt.Add(-time.Hour)
			if !manager.ObserveQuotaProbe(current.Clone(), availableProbeHeaders("claude"), startedAt) {
				t.Fatal("expected observation to be recorded")
			}
			if familyEnded {
				assertQuotaCooldownCleared(t, manager, authID)
				return
			}
			got, _ := manager.GetByID(authID)
			if !got.Quota.Exceeded || got.Quota.Reason != "credential_quota" {
				t.Fatalf("probe released a block whose model-family rejection is still active: %+v", got.Quota)
			}
		})
	}
}

// TestManagerObserveQuotaProbeReleasesAfterAccountQuotaEnds arms a Codex block
// with a 72-hour usage limit; a 24-hour billing error then becomes LastError.
// Once the billing limit has ended, a healthy probe releases the block, also
// after a restart restored it from the cooldown store.
func TestManagerObserveQuotaProbeReleasesAfterAccountQuotaEnds(t *testing.T) {
	for _, via := range []string{"live", "restart"} {
		t.Run(via, func(t *testing.T) {
			withQuotaCooldownEnabled(t)
			ctx := context.Background()
			authID := "probe-account-quota-ended-" + via
			newAuth := func() *Auth {
				return &Auth{ID: authID, Provider: "codex", Status: StatusActive, Metadata: map[string]any{"access_token": "token"}}
			}
			manager := NewManager(nil, nil, nil)
			if _, errRegister := manager.Register(ctx, newAuth()); errRegister != nil {
				t.Fatal(errRegister)
			}
			manager.MarkResult(ctx, Result{AuthID: authID, Provider: "codex", Model: "model-a", Success: true})
			usageRetry, billingRetry := 72*time.Hour, 24*time.Hour
			armedAt := time.Now()
			manager.MarkResult(ctx, Result{AuthID: authID, Provider: "codex", Model: "model-a", RetryAfter: &usageRetry, CredentialScope: true,
				Error: &Error{HTTPStatus: http.StatusTooManyRequests, Code: "usage_limit_reached", Message: "usage limit reached"}})
			manager.MarkResult(ctx, Result{AuthID: authID, Provider: "codex", Model: "model-a", RetryAfter: &billingRetry, CredentialScope: true,
				Error: &Error{HTTPStatus: http.StatusTooManyRequests, Message: `{"error":{"type":"insufficient_quota","message":"You exceeded your current quota."}}`}})
			current := manager.auths[authID]
			if !quotaErrorHiddenFromProbe(current.LastError) {
				t.Fatalf("fixture LastError = %+v, want the billing error", current.LastError)
			}
			assertNearTime(t, "block deadline", current.Quota.NextRecoverAt, armedAt.Add(usageRetry))
			assertNearTime(t, "billing deadline", current.credQuotaProbeCause.hiddenUntil, armedAt.Add(billingRetry))
			current.credQuotaProbeCause.hiddenUntil = time.Now().Add(-time.Second)
			if via == "restart" {
				store := NewFileCooldownStateStore(t.TempDir())
				if errSave := store.Save(ctx, manager.cooldownStateRecordsSnapshot()); errSave != nil {
					t.Fatal(errSave)
				}
				manager = NewManager(nil, nil, nil)
				if _, errRegister := manager.Register(ctx, newAuth()); errRegister != nil {
					t.Fatal(errRegister)
				}
				manager.SetCooldownStateStore(store)
				if errRestore := manager.RestoreCooldownStates(ctx); errRestore != nil {
					t.Fatal(errRestore)
				}
				current = manager.auths[authID]
				if !quotaErrorHiddenFromProbe(current.LastError) || !current.Quota.Exceeded || current.Quota.Reason != "credential_quota" {
					t.Fatalf("restored fixture lost its block or billing LastError: quota=%+v err=%+v", current.Quota, current.LastError)
				}
			}
			startedAt := time.Now().Add(-time.Second)
			current.UpdatedAt = startedAt.Add(-time.Hour)
			current.Quota.ObservedAt = startedAt.Add(-time.Hour)
			if !manager.ObserveQuotaProbe(current.Clone(), availableProbeHeaders("codex"), startedAt) {
				t.Fatal("expected observation to be recorded")
			}
			assertQuotaCooldownCleared(t, manager, authID)
		})
	}
}

// TestManagerObserveQuotaProbeKeepsAdoptedAccountQuotaBlock registers a Codex
// credential that already carries an active credential_quota block; a later 502
// on another model then replaces LastError. A block the credential carried in
// from an account-wide quota error must survive a healthy probe.
func TestManagerObserveQuotaProbeKeepsAdoptedAccountQuotaBlock(t *testing.T) {
	for _, test := range []struct {
		name      string
		lastError *Error
		release   bool
	}{
		{name: "account quota kept", lastError: &Error{HTTPStatus: http.StatusTooManyRequests,
			Message: `{"error":{"type":"insufficient_quota","message":"You exceeded your current quota."}}`}},
		{name: "usage limit released", release: true,
			lastError: &Error{HTTPStatus: http.StatusTooManyRequests, Code: "usage_limit_reached", Message: "usage limit reached"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			withQuotaCooldownEnabled(t)
			ctx := context.Background()
			manager := NewManager(nil, nil, nil)
			authID := "probe-adopted-" + strings.ReplaceAll(test.name, " ", "-")
			recoverAt := time.Now().Add(48 * time.Hour)
			if _, errRegister := manager.Register(ctx, &Auth{
				ID: authID, Provider: "codex", Status: StatusError, Unavailable: true, NextRetryAfter: recoverAt,
				Metadata: map[string]any{"access_token": "token"}, LastError: test.lastError,
				Quota: QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: recoverAt},
			}); errRegister != nil {
				t.Fatal(errRegister)
			}
			manager.MarkResult(ctx, Result{AuthID: authID, Provider: "codex", Model: "model-b",
				Error: &Error{Code: "transient_error", HTTPStatus: http.StatusBadGateway, Message: "bad gateway"}})
			current := manager.auths[authID]
			if current.LastError == nil || current.LastError.HTTPStatus != http.StatusBadGateway {
				t.Fatalf("fixture LastError = %+v, want the later 502", current.LastError)
			}
			if !current.Quota.Exceeded || current.Quota.Reason != "credential_quota" || !current.Quota.NextRecoverAt.After(time.Now()) {
				t.Fatalf("fixture has no active credential_quota block: %+v", current.Quota)
			}
			startedAt := time.Now().Add(-time.Second)
			current.UpdatedAt = startedAt.Add(-time.Hour)
			current.Quota.ObservedAt = startedAt.Add(-time.Hour)
			if !manager.ObserveQuotaProbe(current.Clone(), availableProbeHeaders("codex"), startedAt) {
				t.Fatal("expected observation to be recorded")
			}
			if test.release {
				assertQuotaCooldownCleared(t, manager, authID)
				return
			}
			got, _ := manager.GetByID(authID)
			if !got.Quota.Exceeded || got.Quota.Reason != "credential_quota" {
				t.Fatalf("probe released an adopted account quota block after a later error: %+v", got.Quota)
			}
		})
	}
}

func assertNearTime(t *testing.T, name string, got, want time.Time) {
	t.Helper()
	if diff := got.Sub(want); diff < -time.Minute || diff > time.Minute {
		t.Fatalf("%s = %v, want about %v", name, got, want)
	}
}

func TestManagerObserveQuotaProbeChecksExpiryUnderLocks(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	startedAt := time.Now().Add(-time.Second)
	base := registerQuotaBlockedAuth(t, manager, "probe-expiry-under-locks", "codex", startedAt)
	otherRetry := time.Now().Add(10 * time.Minute)
	manager.auths[base.ID].ModelStates["other-model"] = &ModelState{
		Status: StatusError, Unavailable: true, NextRetryAfter: otherRetry,
		LastError: &Error{Code: "transient_error", HTTPStatus: http.StatusBadGateway},
	}
	release := manager.lockAuthMutation(base.ID)
	waiting := manager.metadataPersistPreempt(base.ID)
	done := make(chan bool)
	go func() { done <- manager.ObserveQuotaProbe(base, availableProbeHeaders("codex"), startedAt) }()
	for {
		waiting.mu.Lock()
		waiters := waiting.waiters
		waiting.mu.Unlock()
		if waiters > 0 {
			break
		}
		runtime.Gosched()
	}
	// The block expires while the probe waits for the mutation lock.
	manager.mu.Lock()
	manager.auths[base.ID].Quota.NextRecoverAt = time.Now()
	manager.mu.Unlock()
	release()
	if !<-done {
		t.Fatal("expected observation to be recorded")
	}
	got, _ := manager.GetByID(base.ID)
	if state := got.ModelStates["other-model"]; !state.Unavailable || !state.NextRetryAfter.Equal(otherRetry) {
		t.Fatalf("probe reset the cooldowns of a credential whose quota block had expired: %+v", state)
	}
}
