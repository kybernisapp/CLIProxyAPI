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

	releaseMutation := m.lockAuthMutation(base.ID)
	defer releaseMutation()
	m.mu.Lock()
	// Taken under the locks: a block that expired while this probe waited for
	// them must not authorize a reset of the credential's other cooldowns.
	now := time.Now()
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
		quotaProbeSeesCooldownCause(provider, current, observation, now) &&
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
// additional limit. An incomplete probe, one without any window, or one carrying
// a window routing cannot evaluate (an expired or unparseable reset) never
// counts as available: such a window may still be exhausted.
func quotaProbeShowsAvailable(provider string, q QuotaState, now time.Time) bool {
	if quotaSignal(q.Signals, QuotaProbeIncompleteHeader) != "" {
		return false
	}
	usedField := "used-percent"
	if provider == "claude" {
		usedField = "utilization"
	} else if !strings.EqualFold(quotaSignal(q.Signals, "X-Codex-Limit-Reached"), "false") ||
		!strings.EqualFold(quotaSignal(q.Signals, "X-Codex-Allowed"), "true") ||
		quotaSignal(q.Signals, QuotaProbeAdditionalLimitReachedHeader) != "" {
		return false
	}
	carried, unstarted := 0, 0
	for _, prefix := range subscriptionWindowPrefixes(provider) {
		used := quotaSignal(q.Signals, prefix+usedField)
		if used == "" {
			continue
		}
		// An unused Claude window that has not started carries no reset.
		// Routing skips it as unusable, yet it is fully available.
		if provider == "claude" && used == "0" && quotaSignal(q.Signals, prefix+"reset") == "" {
			unstarted++
			continue
		}
		carried++
	}
	windows := subscriptionWindows(&Auth{Provider: provider, Quota: q}, now)
	if carried+unstarted == 0 || len(windows) != carried {
		return false
	}
	for _, window := range windows {
		if window.remaining <= 0 {
			return false
		}
	}
	return true
}

// quotaProbeSeesCooldownCause reports whether the usage probe reports every
// cause of the credential's credential_quota cooldown that is still in force. A
// Codex account-wide quota error (billing exhaustion or the Subscription Sharing
// limit) and a Claude rejection on a claim other than the shared 5h and 7d
// windows (a model-family weekly limit such as seven_day_opus, or an overage
// claim) block the whole credential while the probed windows still look
// available, so releasing such a block would only let the next request trip it
// again. A Claude rejection of a shared window also needs that window in the
// probe. The causes come from the block's recorded mark, which survives later
// errors and rejections, and each counts only until its own deadline. A block
// without a recorded cause falls back to its LastError and cooldown signals,
// which then last as long as the block. A cooldown without any cause counts as
// visible.
func quotaProbeSeesCooldownCause(provider string, current *Auth, observation QuotaState, now time.Time) bool {
	cause := current.credQuotaProbeCause
	if cause.isZero() {
		cause = quotaProbeCauseOf(provider, current.LastError, current.Quota.cooldownSignals, current.Quota.NextRecoverAt)
	}
	if cause.hiddenUntil.After(now) {
		return false
	}
	for _, window := range cause.claudeWindowsAt(now) {
		if quotaSignal(observation.Signals, claudeUnifiedWindowHeader(window, "Utilization")) == "" {
			return false
		}
	}
	return true
}

// quotaProbeCause is what the causes of an auth-level credential_quota block
// require from a usage probe before the probe may release the block. Each
// requirement holds until the deadline of the latest cause that set it, so a
// cause that ended releases its requirement while a longer one keeps the block.
type quotaProbeCause struct {
	// hiddenUntil is the deadline of a limit no usage probe reports.
	hiddenUntil time.Time
	// claude5hUntil and claude7dUntil are the deadlines of a Claude rejection
	// that named that shared window, which the probe must then report.
	claude5hUntil, claude7dUntil time.Time
}

func (c quotaProbeCause) isZero() bool {
	return c.hiddenUntil.IsZero() && c.claude5hUntil.IsZero() && c.claude7dUntil.IsZero()
}

func (c quotaProbeCause) equal(other quotaProbeCause) bool {
	return c.hiddenUntil.Equal(other.hiddenUntil) && c.claude5hUntil.Equal(other.claude5hUntil) &&
		c.claude7dUntil.Equal(other.claude7dUntil)
}

// union keeps the later deadline of every requirement.
func (c quotaProbeCause) union(other quotaProbeCause) quotaProbeCause {
	return quotaProbeCause{
		hiddenUntil:   laterTime(c.hiddenUntil, other.hiddenUntil),
		claude5hUntil: laterTime(c.claude5hUntil, other.claude5hUntil),
		claude7dUntil: laterTime(c.claude7dUntil, other.claude7dUntil),
	}
}

func laterTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// claudeWindowsAt lists the shared Claude windows the probe must report at now.
func (c quotaProbeCause) claudeWindowsAt(now time.Time) []string {
	var windows []string
	if c.claude5hUntil.After(now) {
		windows = append(windows, "5h")
	}
	if c.claude7dUntil.After(now) {
		windows = append(windows, "7d")
	}
	return windows
}

// quotaProbeCauseOf derives what one cause of a credential_quota block requires
// from a usage probe until that cause ends: the error that armed or extended
// the block and, for Claude, the rejected rate limit signals of that response.
func quotaProbeCauseOf(provider string, err *Error, claudeSignals map[string]string, until time.Time) quotaProbeCause {
	var cause quotaProbeCause
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "codex":
		if quotaErrorHiddenFromProbe(err) {
			cause.hiddenUntil = until
		}
	case "claude":
		for key, value := range claudeSignals {
			window, ok := claudeUnifiedWindowName(key)
			if ok && strings.EqualFold(strings.TrimSpace(value), "rejected") {
				cause = cause.withClaudeWindow(window, until)
			}
		}
		switch claim := strings.ToLower(quotaSignal(claudeSignals, "Anthropic-Ratelimit-Unified-Representative-Claim")); claim {
		case "":
		case "five_hour":
			cause = cause.withClaudeWindow("5h", until)
		case "seven_day":
			cause = cause.withClaudeWindow("7d", until)
		default:
			cause.hiddenUntil = laterTime(cause.hiddenUntil, until)
		}
	}
	return cause
}

// withClaudeWindow adds a rejected Claude window lasting until the given time. A
// window other than the shared 5h and 7d ones is one no usage probe reports.
func (c quotaProbeCause) withClaudeWindow(window string, until time.Time) quotaProbeCause {
	switch window {
	case "5h":
		c.claude5hUntil = laterTime(c.claude5hUntil, until)
	case "7d":
		c.claude7dUntil = laterTime(c.claude7dUntil, until)
	default:
		c.hiddenUntil = laterTime(c.hiddenUntil, until)
	}
	return c
}

// quotaProbeCauseFromRecord restores the cause of a persisted auth-level
// credential_quota block whose deadline is recoverAt. A record that carries no
// cause falls back to its LastError and cooldown signals, which then last as
// long as the block.
func quotaProbeCauseFromRecord(record CooldownStateRecord, recoverAt time.Time) quotaProbeCause {
	cause := quotaProbeCause{
		hiddenUntil:   record.CredQuotaProbeHiddenUntil,
		claude5hUntil: record.CredQuotaProbeClaude5hUntil,
		claude7dUntil: record.CredQuotaProbeClaude7dUntil,
	}
	if cause.isZero() {
		cause = quotaProbeCauseOf(record.Provider, record.LastError, record.CooldownSignals, recoverAt)
	}
	return cause
}

// quotaErrorHiddenFromProbe reports whether err is a Codex account-wide quota
// error that no usage probe window reports. codexQuotaErrorScope keeps these
// credential-scoped even with model-level cooling.
func quotaErrorHiddenFromProbe(err *Error) bool {
	if err == nil {
		return false
	}
	cause := strings.ToLower(err.Code + " " + err.Message)
	for _, code := range []string{"insufficient_quota", "credit_balance_exhausted", "subscription_sharing_usage_limit_exceeded"} {
		if strings.Contains(cause, code) {
			return true
		}
	}
	return false
}

// noteCredentialQuotaProbeCause records, while err arms or extends the
// auth-level credential_quota block, what this cause requires from a usage
// probe until until, the deadline err set on its own; claudeSignals are the
// rejected Claude signals of that response. Causes accumulate while the block
// stays active, so a later error or a longer rejection that replaces LastError
// or the cooldown signals cannot hide an earlier cause before it ends.
func noteCredentialQuotaProbeCause(auth *Auth, err *Error, claudeSignals map[string]string, until time.Time, prevActive bool) {
	cause := quotaProbeCauseOf(auth.Provider, err, claudeSignals, until)
	if prevActive {
		cause = cause.union(auth.credQuotaProbeCause)
	}
	auth.credQuotaProbeCause = cause
}

// seedCredentialQuotaProbeCause records the cause of an active auth-level
// credential_quota block an auth carried in, from its LastError and cooldown
// signals, so a later error that replaces them cannot hide that cause. The
// cause then lasts as long as the block.
func seedCredentialQuotaProbeCause(auth *Auth) {
	if !auth.credQuotaProbeCause.isZero() || !auth.Quota.Exceeded || auth.Quota.Reason != "credential_quota" || auth.Quota.NextRecoverAt.IsZero() {
		return
	}
	auth.credQuotaProbeCause = quotaProbeCauseOf(auth.Provider, auth.LastError, auth.Quota.cooldownSignals, auth.Quota.NextRecoverAt)
}
