package auth

import (
	"context"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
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
	// Pin UpdatedAt before the probe so only the limit-reached flag keeps the
	// probe from releasing the credential_quota block.
	manager.auths[base.ID].UpdatedAt = startedAt.Add(-time.Hour)
	base = manager.auths[base.ID].Clone()
	headers := http.Header{
		"X-Codex-Primary-Used-Percent": {"25"}, "X-Codex-Limit-Reached": {"true"}, "Authorization": {"ignored"},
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
	want.Quota.Signals = map[string]string{"X-Codex-Primary-Used-Percent": "25", "X-Codex-Limit-Reached": "true"}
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
		{name: "claude available", provider: "claude", signals: claude(nil), want: true},
		{name: "claude window exhausted", provider: "claude", signals: claude(map[string]string{"Anthropic-Ratelimit-Unified-7d-Utilization": "1"})},
		{name: "claude no windows", provider: "claude", signals: claude(nil,
			"Anthropic-Ratelimit-Unified-5h-Utilization", "Anthropic-Ratelimit-Unified-5h-Reset",
			"Anthropic-Ratelimit-Unified-7d-Utilization", "Anthropic-Ratelimit-Unified-7d-Reset")},
		{name: "claude incomplete", provider: "claude", signals: claude(incomplete)},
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
	if generation.ObserveResponseHeadersForProvider("codex", headers, startedAt) &&
		generation.Signals[QuotaProbeIncompleteHeader] != "" {
		t.Fatal("generation responses must not store the probe marker")
	}
}

// The persist-error warn path of the probe reset is not unit-tested: a manager
// from NewManager(nil, nil, nil) has no store, so persistLocked never fails.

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
	for _, provider := range []string{"codex", "claude"} {
		t.Run(provider, func(t *testing.T) {
			manager := NewManager(nil, nil, nil)
			startedAt := time.Now().Add(-time.Second)
			base := registerQuotaBlockedAuth(t, manager, "probe-reset-"+provider, provider, startedAt)
			if !manager.ObserveQuotaProbe(base, availableProbeHeaders(provider), startedAt) {
				t.Fatal("expected observation to be recorded")
			}
			assertQuotaCooldownCleared(t, manager, base.ID)
			manager.scheduler.mu.Lock()
			scheduled := manager.scheduler.providers[provider].auths[base.ID].auth.Clone()
			manager.scheduler.mu.Unlock()
			if scheduled.Quota.Exceeded || scheduled.Unavailable {
				t.Fatal("scheduler kept the released cooldown")
			}
		})
	}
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
	for _, test := range []string{"model-only quota block", "updated during probe", "disabled", "status disabled", "unauthorized"} {
		t.Run(test, func(t *testing.T) {
			manager := NewManager(nil, nil, nil)
			startedAt := time.Now().Add(-time.Second)
			base := registerQuotaBlockedAuth(t, manager, "probe-keep-"+strings.ReplaceAll(test, " ", "-"), "codex", startedAt)
			current := manager.auths[base.ID]
			switch test {
			case "model-only quota block":
				current.Quota = QuotaState{ObservedAt: current.Quota.ObservedAt}
				current.ModelStates["test-model"].Quota.Reason = "quota"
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
			if test != "model-only quota block" && !got.Quota.Exceeded {
				t.Fatalf("auth quota block released: %+v", got.Quota)
			}
			if got.Quota.Signals["X-Codex-Limit-Reached"] != "false" {
				t.Fatal("probe observation not recorded")
			}
		})
	}
}

func hasActiveModelQuotaBlock(auth *Auth) bool {
	state := auth.ModelStates["test-model"]
	return state != nil && state.Unavailable && state.Quota.Exceeded
}
