package auth

import (
	"net/http"
	"strings"
	"time"
)

// QuotaProbeIncompleteHeader marks a usage probe whose body carried a quota
// window that failed validation. The remaining windows then do not describe the
// whole credential, so the probe never counts as showing quota available.
const QuotaProbeIncompleteHeader = "X-Quota-Probe-Incomplete"

// ObserveQuotaProbe records a successful provider usage probe without treating it
// as a generation result, resetting cooldowns, or persisting credential data.
// startedAt must be captured before sending the probe: a response that arrives
// late must not replace observations collected since that request began.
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
	m.mu.Lock()
	current := m.auths[base.ID]
	if current == nil || current.RegistrationEpoch != base.RegistrationEpoch ||
		!strings.EqualFold(strings.TrimSpace(current.Provider), provider) ||
		(provider == "codex" && authMetadataString(current, "account_id") != authMetadataString(base, "account_id")) ||
		CredentialsChanged(current, base) || current.Quota.ObservedAt.After(startedAt) {
		m.mu.Unlock()
		return false
	}
	current.Quota = mergeQuotaObservation(current.Quota, observation)
	current.Generation++
	snapshot := current.Clone()
	m.mu.Unlock()
	if m.scheduler != nil {
		m.scheduler.upsertAuthResult(snapshot, nil, true)
	}
	return true
}

// quotaProbeShowsAvailable reports whether a probe observation shows quota left
// in every window it carries. A Codex probe must also explicitly report that the
// limit is not reached and requests are allowed. An incomplete probe, or one
// without any usable window, never counts as available.
func quotaProbeShowsAvailable(provider string, q QuotaState, now time.Time) bool {
	if quotaSignal(q.Signals, QuotaProbeIncompleteHeader) != "" {
		return false
	}
	if provider == "codex" &&
		(!strings.EqualFold(quotaSignal(q.Signals, "X-Codex-Limit-Reached"), "false") ||
			!strings.EqualFold(quotaSignal(q.Signals, "X-Codex-Allowed"), "true")) {
		return false
	}
	percent, ok := subscriptionRemainingForAuth(&Auth{Provider: provider, Quota: q}, now)
	return ok && percent > 0
}
