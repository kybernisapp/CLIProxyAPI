package auth

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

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
		{name: "claude available", provider: "claude", signals: claude(nil), want: true},
		{name: "claude window exhausted", provider: "claude", signals: claude(map[string]string{"Anthropic-Ratelimit-Unified-7d-Utilization": "1"})},
		{name: "claude no windows", provider: "claude", signals: claude(nil,
			"Anthropic-Ratelimit-Unified-5h-Utilization", "Anthropic-Ratelimit-Unified-5h-Reset",
			"Anthropic-Ratelimit-Unified-7d-Utilization", "Anthropic-Ratelimit-Unified-7d-Reset")},
		{name: "claude incomplete", provider: "claude", signals: claude(incomplete)},
		{name: "claude seven day only", provider: "claude", want: true,
			signals: claude(nil, "Anthropic-Ratelimit-Unified-5h-Utilization", "Anthropic-Ratelimit-Unified-5h-Reset")},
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
	for _, test := range []struct {
		name, provider string
		lastError      *Error
		signals        map[string]string
	}{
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
	} {
		t.Run(test.name, func(t *testing.T) {
			manager := NewManager(nil, nil, nil)
			startedAt := time.Now().Add(-time.Second)
			base := registerQuotaBlockedAuth(t, manager, "probe-keep-cause-"+strings.ReplaceAll(test.name, " ", "-"), test.provider, startedAt)
			current := manager.auths[base.ID]
			if test.lastError != nil {
				current.LastError = test.lastError
			}
			current.Quota.cooldownSignals = test.signals
			if !manager.ObserveQuotaProbe(base, availableProbeHeaders(test.provider), startedAt) {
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
