package auth

import (
	"context"
	"net/http"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"
)

// QuotaProbeIncompleteHeader marks a usage probe whose body carried a quota
// window that failed validation. The remaining windows then do not describe the
// whole credential, so the probe never counts as showing quota available.
const QuotaProbeIncompleteHeader = "X-Quota-Probe-Incomplete"

// QuotaProbeAdditionalLimitReachedHeader marks a Codex usage probe in which an
// additional, model-specific rate limit is reached or disallows requests.
// Without model-level cooling such a limit blocks the whole credential, and the
// probe cannot tell that block from one by the main limit, so the probe never
// counts as showing quota available.
const QuotaProbeAdditionalLimitReachedHeader = "X-Codex-Additional-Limit-Reached"

// ObserveQuotaProbe records a successful provider usage probe without treating it
// as a generation result. startedAt must be captured before sending the probe: a
// response that arrives late must not replace observations collected since that
// request began.
//
// When the probe shows quota left in every window it carries and the credential
// sits in an active auth-level credential_quota cooldown, the probe runs the same
// reset as Manager.ResetQuota, which also clears the credential's other model and
// forced cooldowns. The check and the reset run in one critical section, and are
// skipped for disabled or terminally unauthorized credentials, for a cooldown
// whose recorded cause the probe does not report, and for credentials that
// changed while the probe was in flight. Otherwise the probe only records the
// observation and never persists credential data.
func (m *Manager) ObserveQuotaProbe(base *Auth, headers http.Header, startedAt time.Time) bool {
	if m == nil || base == nil || base.ID == "" || startedAt.IsZero() {
		return false
	}
	provider := strings.ToLower(strings.TrimSpace(base.Provider))
	if provider != "codex" && provider != "claude" {
		return false
	}
	var observation QuotaState
	if !observation.ObserveResponseHeadersForProvider(provider, headers, startedAt) {
		return false
	}
	// The marker is synthetic, so generation responses never store it; only the
	// probe path carries it into the snapshot.
	if strings.EqualFold(strings.TrimSpace(headers.Get(QuotaProbeIncompleteHeader)), "true") {
		observation.Signals[QuotaProbeIncompleteHeader] = "true"
	}
	registeredModels := modelsForRegisteredAuth(base.ID)
	now := time.Now()

	releaseMutation := m.lockAuthMutation(base.ID)
	defer releaseMutation()
	m.mu.Lock()
	current := m.auths[base.ID]
	if current == nil || current.RegistrationEpoch != base.RegistrationEpoch ||
		!strings.EqualFold(strings.TrimSpace(current.Provider), provider) ||
		(provider == "codex" && authMetadataString(current, "account_id") != authMetadataString(base, "account_id")) ||
		CredentialsChanged(current, base) || current.Quota.ObservedAt.After(startedAt) {
		m.mu.Unlock()
		return false
	}
	shouldReset := quotaProbeShowsAvailable(provider, observation, now) &&
		current.Quota.Exceeded && current.Quota.Reason == "credential_quota" && current.Quota.NextRecoverAt.After(now) &&
		quotaProbeSeesCooldownCause(provider, current) &&
		!current.Disabled && current.Status != StatusDisabled && !hasUnauthorizedAuthFailure(current) &&
		!current.UpdatedAt.After(startedAt)
	current.Quota = mergeQuotaObservation(current.Quota, observation)
	current.Generation++
	if !shouldReset {
		snapshot := current.Clone()
		m.mu.Unlock()
		releaseMutation()
		if m.scheduler != nil {
			m.scheduler.upsertAuthResult(snapshot, nil, true)
		}
		return true
	}
	result := m.resetQuotaLocked(context.Background(), current, registeredModels, now)
	m.mu.Unlock()
	releaseMutation()

	m.finishQuotaReset(base.ID, result, now)
	log.WithFields(log.Fields{"auth_id": base.ID, "provider": provider, "models": result.models}).
		Info("usage probe shows quota available; released credential quota cooldown")
	if result.errPersist != nil {
		log.WithFields(log.Fields{"auth_id": base.ID, "provider": provider}).
			Warnf("persist credential after probe quota reset failed: %v", result.errPersist)
	}
	return true
}

// quotaProbeShowsAvailable reports whether a probe observation shows quota left
// in every window it carries. A Codex probe must also explicitly report that the
// limit is not reached and requests are allowed, and report no reached
// additional limit. An incomplete probe, or one without any window, never counts
// as available.
func quotaProbeShowsAvailable(provider string, q QuotaState, now time.Time) bool {
	if quotaSignal(q.Signals, QuotaProbeIncompleteHeader) != "" {
		return false
	}
	if provider == "codex" &&
		(!strings.EqualFold(quotaSignal(q.Signals, "X-Codex-Limit-Reached"), "false") ||
			!strings.EqualFold(quotaSignal(q.Signals, "X-Codex-Allowed"), "true") ||
			quotaSignal(q.Signals, QuotaProbeAdditionalLimitReachedHeader) != "") {
		return false
	}
	percent, ok := subscriptionRemainingForAuth(&Auth{Provider: provider, Quota: q}, now)
	if !ok && provider == "claude" {
		return claudeProbeWindowsUnstarted(q.Signals)
	}
	return ok && percent > 0
}

// quotaProbeSeesCooldownCause reports whether the recorded cause of the
// credential's credential_quota cooldown is a limit the usage probe reports. A
// Codex account-wide quota error (billing exhaustion or the Subscription Sharing
// limit) and a Claude rejection on a claim other than the shared 5h and 7d
// windows (a model-family weekly limit such as seven_day_opus, or an overage
// claim) block the whole credential while the probed windows still look
// available, so releasing such a block would only let the next request trip it
// again. A cooldown without a recorded cause counts as visible.
func quotaProbeSeesCooldownCause(provider string, current *Auth) bool {
	switch provider {
	case "codex":
		if current.LastError == nil {
			return true
		}
		cause := strings.ToLower(current.LastError.Code + " " + current.LastError.Message)
		for _, code := range []string{"insufficient_quota", "credit_balance_exhausted", "subscription_sharing_usage_limit_exceeded"} {
			if strings.Contains(cause, code) {
				return false
			}
		}
	case "claude":
		signals := current.Quota.cooldownSignals
		for key, value := range signals {
			window, ok := claudeUnifiedWindowName(key)
			if ok && window != "5h" && window != "7d" && strings.EqualFold(strings.TrimSpace(value), "rejected") {
				return false
			}
		}
		switch strings.ToLower(quotaSignal(signals, "Anthropic-Ratelimit-Unified-Representative-Claim")) {
		case "", "five_hour", "seven_day":
		default:
			return false
		}
	}
	return true
}

// claudeProbeWindowsUnstarted reports whether the probe carries at least one
// Claude window and every window it carries is unused and not yet started:
// utilization 0 without a reset. Routing skips such windows as unusable, so
// subscriptionRemainingForAuth finds none, yet the account is fully available.
func claudeProbeWindowsUnstarted(signals map[string]string) bool {
	found := false
	for _, prefix := range subscriptionWindowPrefixes("claude") {
		used := quotaSignal(signals, prefix+"utilization")
		if used == "" {
			continue
		}
		if used != "0" || quotaSignal(signals, prefix+"reset") != "" {
			return false
		}
		found = true
	}
	return found
}
