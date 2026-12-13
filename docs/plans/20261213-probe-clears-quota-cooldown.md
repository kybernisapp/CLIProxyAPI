# Clear stale quota cooldown after a successful usage probe

## Overview
- **Problem.** When Codex or Claude credentials get a 429 usage limit, CPA puts them in a `credential_quota` cooldown. The cooldown lasts until the reset time from the error, which can be days away. When the provider restores quota early (a used reset credit, an early weekly reset), the usage probe records the new observation. That probe is a GET to `wham/usage` / `api/oauth/usage`, sent through `POST /v8/management/requests/api-call`. It does not touch the cooldown (`docs/management-api-v8.md:200`).
- **Result.** The panel shows 100% remaining while the router still skips the credential.
- **Live example, 2026-12-13.** The probe at 11:18 showed andreas/maria/eirini with `Used-Percent: 0` and `Limit-Reached: false`. Their cooldowns still ran until 13.12 16:00 and 15.12 09:51, so three Pro accounts sat idle until someone called `/routing/cooldown/reset` by hand.
- **Change.** A successful probe that shows every probed quota window available, on a credential with an active auth-level `credential_quota` block, runs the same reset as `POST /v8/management/routing/cooldown/reset` (`Manager.ResetQuota`). The check and the reset run inside one critical section.

## Decisions
- **Context**: the probe already parses the quota windows (`internal/api/handlers/management/api_tools_quota.go`, `quotaProbeHeaders` / `addCodexProbeWindow`) and records them via `Manager.ObserveQuotaProbe` (`sdk/cliproxy/auth/quota_probe.go`). The only question is what to clear and when.
- **Chosen approach** (user's choice, 2026-12-13): reuse the reset logic of `Manager.ResetQuota` (`sdk/cliproxy/auth/conductor_cooldown.go:1656`), the same action as the manual cooldown reset button.
  - Trigger only on an active **auth-level** `credential_quota` block: `Quota.Exceeded && Quota.Reason == "credential_quota" && Quota.NextRecoverAt.After(now)`. This is the condition `devinQuotaObservationRestored` uses (`conductor_refresh.go:1173`). It is narrower than `hasActiveQuotaBlock`, which also fires on model-scoped blocks the probe cannot see.
  - The trigger covers both Codex and Claude.
- **Accepted side effect**: `ResetQuota` clears every model state through `resetModelState`, not only quota ones, and also clears forced cooldown deadlines (`clearCooldownStateForAuth`). When it fires, it also drops `transient_error` (502), `model_not_supported` (400), forced and similar cooldowns on that credential. The router may then hit those errors once more and cool the model down again.
- **Rejected alternatives**:
  - release only `quota`/`credential_quota` states, following `applyDevinQuotaRestoration` (`sdk/cliproxy/auth/conductor_refresh.go:1209`). It is more precise, but it is a new code path. The user preferred reusing the manual reset.
  - Codex only. The Claude probe already yields 5h/7d utilization, so the same criterion covers it at no extra cost.
- **Sequencing**: the upstream merge `20261212-merge-upstream-v8-1-23` has landed on `main` (`6fcec6c72`). The references below are against the merged code.
- **Verified facts**:
  - Normal successful responses deliberately keep an active `credential_quota` (`sdk/cliproxy/auth/conductor_cooldown.go:2325`). This change applies only to probes.
  - A probe already rejects stale observations: `current.Quota.ObservedAt.After(startedAt)`, registration epoch, account id and credentials changed (`quota_probe.go`). `markResult` bumps both `UpdatedAt` and `Quota.ObservedAt` on a 429.
  - `ResetQuota` takes `lockAuthMutation(authID)` and then `m.mu`. It resets all model states and cooldowns, persists, then outside `m.mu` refreshes registry projections, the cooldown store and the scheduler. It does not re-check anything, so the decision must be made under the same locks.
  - `ObserveQuotaProbe` currently takes only `m.mu`, not the mutation lock.
  - `registerLocked` sets `UpdatedAt = time.Now()` (`conductor_lifecycle.go:252`), and `Register` clears cooldowns of disabled auths. Test fixtures must set these fields directly on `manager.auths[id]` after `Register`.
  - The Codex probe yields `X-Codex-Limit-Reached` / `X-Codex-Allowed` only when the JSON fields are present. `addCodexProbeWindow` silently drops a present but invalid window. The Claude probe yields `Anthropic-Ratelimit-Unified-{5h,7d}-Utilization` as a 0-1 fraction.
  - `subscriptionRemainingForAuth` (`sdk/cliproxy/auth/quota_reserve.go:322`) already reads the Codex primary/secondary and Claude 5h/7d signals and returns the most constrained remaining percent.
  - `TestManagerObserveQuotaProbePreservesRuntimeState` (`sdk/cliproxy/auth/quota_probe_test.go:11`) asserts that a probe at 25% used keeps a `credential_quota` cooldown. It must be adjusted.

## Context (from discovery)
- Files/components involved:
  - `sdk/cliproxy/auth/quota_probe.go`: `ObserveQuotaProbe`, where the trigger goes
  - `sdk/cliproxy/auth/conductor_cooldown.go`: `ResetQuota`, split into a locked core plus the post-unlock refresh
  - `sdk/cliproxy/auth/quota_reserve.go`: `subscriptionRemainingForAuth`, reused for the predicate
  - `sdk/cliproxy/auth/conductor_persistence.go:17`: `lockAuthMutation`
  - `internal/api/handlers/management/api_tools_quota.go`: `addCodexProbeWindow` / Claude window parsing, which must mark an incomplete probe
  - `docs/management-api-v8.md`: :153, :200, :1007, :1133
- Related patterns: the Devin restoration (`conductor_refresh.go:1173-1257`) releases quota only on a fresh observation and an auth-level `credential_quota` block.
- Tests:
  - `sdk/cliproxy/auth/quota_probe_test.go`
  - `internal/api/handlers/management/api_tools_quota_test.go`: `TestQuotaProbeHeaders`, `TestAPICallV8ObservesQuotaWithoutChangingLegacyAPICall`, which uses a TLS server and swaps `http.DefaultTransport`
  - `conductor_availability_test.go`: `ResetQuota`

## Development Approach
- **Testing approach**: Regular (code first, then tests)
- Complete each task fully before moving to the next
- Make small, focused changes
- **CRITICAL: every task MUST include new/updated tests** for code changes in that task
  - tests are not optional - they are a required part of the checklist
  - write unit tests for new functions/methods
  - write unit tests for modified functions/methods
  - add new test cases for new code paths
  - update existing test cases if behavior changes
  - tests cover both success and error scenarios
- **CRITICAL: all tests must pass before starting next task** - no exceptions
- **CRITICAL: update this plan file when scope changes during implementation**
- Run tests after each change
- Maintain backward compatibility
- Follow `AGENTS.md`: `gofmt -w`, compile check, English comments, `errX` naming, no `time.Sleep` in tests (inject times, set fields on `manager.auths[...]` directly)

## Testing Strategy
- **Unit tests**: required for every task (see Development Approach above)
- **E2E tests**: none in this repo for this area; the management handler test with a TLS server covers the HTTP path

## Progress Tracking
- Mark completed items with `[x]` immediately when done
- Add newly discovered tasks with ➕ prefix
- Document issues/blockers with ⚠️ prefix
- Update plan if implementation deviates from original scope
- Keep plan in sync with actual work done

## What Goes Where
- **Implementation Steps** (`[ ]` checkboxes): code changes, tests, documentation updates in this repo
- **Post-Completion** (no checkboxes): deploy and live verification

## Decision Log
- 2026-12-13 grill: **accepted** - trigger narrowed from `hasActiveQuotaBlock` to an auth-level `credential_quota` block (Decisions, Task 2). The probe does not see model-scoped Codex additional limits or short Claude 429s (`quota_signals.go:186-240`, `api_tools_quota.go` Claude parsing).
- 2026-12-13 grill: **accepted** - the check and the reset now run in one critical section under `lockAuthMutation` + `m.mu`, via a `resetQuotaLocked` core extracted from `ResetQuota` (Task 2, Technical Details); the "accepted race" bullet was removed - decided by grill: `ResetQuota` re-checks nothing after re-locking (`conductor_cooldown.go:1656-1750`), so a 429, a disable or a credential replacement landing between unlock and reset would be wiped.
- 2026-12-13 grill: **accepted** - Codex predicate requires `X-Codex-Limit-Reached: false` and `X-Codex-Allowed: true` explicitly present (Task 1) - decided by grill: the parser emits them only when present (`api_tools_quota.go`), so absent flags would read as "available".
- 2026-12-13 grill: **accepted** - a present but invalid window marks the probe incomplete and blocks the reset (Task 1) - decided by grill: `addCodexProbeWindow` silently drops invalid windows, so a healthy primary plus a broken secondary would look fully available.
- 2026-12-13 grill: **accepted** - Task 1 reuses `subscriptionRemainingForAuth` instead of a second window parser; unreachable garbage-value test cases dropped - decided by grill: `quota_reserve.go:322` already parses the same signals.
- 2026-12-13 grill: **accepted** - disabled guard extended to `Status == StatusDisabled` and terminal unauthorized failure, fixtures set disable after `Register` (Task 2) - decided by grill: `Register` clears cooldowns of disabled auths, `conductor_cooldown.go` treats both flags as disabled.
- 2026-12-13 grill: **accepted** - test fixtures pin `UpdatedAt`/`Quota.ObservedAt` before `startedAt`, Task 3 gets a full valid probe body and a `newCodexUsageTLSServer` helper, plus a test pinning the accepted side effect (Tasks 2-3) - decided by grill: `registerLocked` sets `UpdatedAt = now` (`conductor_lifecycle.go:252`), `addCodexProbeWindow` drops windows without `limit_window_seconds`/reset, the existing TLS server is fixed to `limit_reached: true`.
- 2026-12-13 grill: **accepted** - line references refreshed against the merged `main`, the "run after merge" gate replaced by a note that the merge landed (`6fcec6c72`); Task 4 trimmed to the mechanical checks; CLIProxyAPIHome note moved to Post-Completion - decided by grill: the merge plan sits in `docs/plans/completed/`, and no code here connects Home to probes.
- 2026-12-13 grill: **accepted** - forced cooldown deadlines added to the documented side effect - decided by grill: `clearCooldownStateForAuth` clears forced deadlines.

## Implementation Steps

### Task 1: Add the "quota available" predicate for probe observations
- [x] in `internal/api/handlers/management/api_tools_quota.go`, when a Codex `primary_window`/`secondary_window` or a Claude `five_hour`/`seven_day` object is present in the body but fails validation, set a marker header (e.g. `X-Quota-Probe-Incomplete: true`) instead of only dropping it. Absent windows stay absent.
- [x] add an unexported helper in `sdk/cliproxy/auth/quota_probe.go`, `quotaProbeShowsAvailable(provider string, q QuotaState, now time.Time) bool`, that returns false on the incomplete marker and otherwise uses `subscriptionRemainingForAuth(&Auth{Provider: provider, Quota: q}, now)`. The result must be `ok && percent > 0`.
- [x] Codex additionally requires `X-Codex-Limit-Reached == "false"` and `X-Codex-Allowed == "true"` to be present
- [x] write table tests for the helper, for both providers: available, limit reached, allowed=false, flags absent, one window at 100% / utilization 1.0, no windows, incomplete marker
- [x] extend `TestQuotaProbeHeaders` with a body that has a valid primary and an invalid secondary window, and assert the marker is set
- [x] run `go test ./sdk/cliproxy/auth/... ./internal/api/handlers/management/...` - must pass before task 2
- ➕ implementation notes: the marker is `coreauth.QuotaProbeIncompleteHeader`. `quotaProbeHeaders` sets it only next to usable signals, so a probe with nothing valid still yields no observation. `ObserveQuotaProbe` copies it into the observation explicitly, so `collectQuotaSignals` and generation responses never store it. A Claude window with utilization 0 and `resets_at: null` (an unused window that has not started) is valid, not incomplete; with utilization above 0 and no reset it marks the probe incomplete.
- ➕ review fix: an unused Claude window is recorded as `Utilization: 0` without a reset (routing skips it as unusable), and `quotaProbeShowsAvailable` treats a Claude probe whose windows are all unused as available (`claudeProbeWindowsUnstarted`). Otherwise a weekly-limited Claude account after an early reset, with both windows not yet started, produced no observation and kept its cooldown.
- ➕ review fix: with `model-level-cooling` off (the default), `codexQuotaErrorScope` makes every `usage_limit_reached` credential-scoped, including a model-specific additional limit such as Spark. The Codex probe now reads `additional_rate_limits[].rate_limit.{allowed,limit_reached}`: a reached or disallowed entry sets `coreauth.QuotaProbeAdditionalLimitReachedHeader` (`X-Codex-Additional-Limit-Reached: true`), which `quotaProbeShowsAvailable` rejects, and a list that is not an array of limits marks the probe incomplete. Otherwise every quota refresh released a live Spark block, wiped the credential's other cooldowns, and the next Spark request blocked the credential again.


### Task 2: Reset the quota cooldown from `ObserveQuotaProbe` in one critical section
- [x] in `conductor_cooldown.go`, split `ResetQuota`:
  - `resetQuotaLocked(ctx, auth, registeredModels, now)` runs with the mutation lock and `m.mu` held, and returns snapshot, models, the persist error and the cooldown-changed flag
  - a shared post-unlock helper does the registry projections, the cooldown store and the scheduler upsert
  - `ResetQuota` keeps its behavior and signature on top of the two
- [x] in `ObserveQuotaProbe`, take `m.lockAuthMutation(base.ID)` before `m.mu.Lock()`, keep the existing identity/freshness checks and the observation merge, then compute `shouldReset` under the same locks:
  - `quotaProbeShowsAvailable(provider, observation, now)`
  - auth-level `Quota.Exceeded && Quota.Reason == "credential_quota" && Quota.NextRecoverAt.After(now)`
  - `!Disabled && Status != StatusDisabled && !hasUnauthorizedAuthFailure(current)`
  - `!UpdatedAt.After(startedAt)`, a conservative pre-filter that also skips when a token refresh landed during the probe
- [x] when `shouldReset`, call `resetQuotaLocked` in that critical section, then run the post-unlock helper instead of the plain scheduler upsert. Log one info line (auth id, provider, released models). Log a persist error at `warn`; the function still returns true.
- [x] update the doc comment of `ObserveQuotaProbe` to describe the conditional reset
- [x] tests (fixtures: after `Register`, set `manager.auths[id].UpdatedAt` and `Quota.ObservedAt` to fixed times before `startedAt`, set `NextRecoverAt` relative to `time.Now()`, use a unique auth id per test):
  - adjust `TestManagerObserveQuotaProbePreservesRuntimeState` by adding `X-Codex-Limit-Reached: true` to the headers and expected signals, and pinning `UpdatedAt`, so only the predicate blocks the reset
  - available Codex probe on a `credential_quota`-blocked credential clears auth and model cooldowns (`Quota.Exceeded` false, `Unavailable` false, `NextRetryAfter` zero)
  - Claude variant of the clearing case
  - an extra `transient_error` model state on that credential is also cleared (pins the accepted side effect)
  - a model-only `quota` block without an auth-level `credential_quota` is not reset
  - `UpdatedAt` after `startedAt` does not reset
  - `Disabled`, `StatusDisabled` and unauthorized-failure credentials are not reset (disable after `Register`, assert the block exists before probing)
- [x] the persist-error `warn` path is not unit-tested (`NewManager(nil, nil, nil)` has no store); state that in the test file comment
- ➕ review fix: the persist-error path is tested with `mockFailingAuthStoreForResetQuota`, and a probe-path test checks the registry suspension, the cooldown store and the auth store save
- ➕ review fix: some credential-level blocks come from limits no probe window reports, so `ObserveQuotaProbe` also requires `quotaProbeSeesCooldownCause`. It skips the reset when the Codex `LastError` names an account-wide quota error (`insufficient_quota`, `credit_balance_exhausted`, `subscription_sharing_usage_limit_exceeded`; `codexQuotaErrorScope` keeps these credential-scoped even with model-level cooling). It also skips when the Claude cooldown signals reject a window other than 5h/7d or name another representative claim (for example `seven_day_opus` without overage headers, which `ClaudeHeadersIndicateUnifiedRateLimitRejection` treats as credential-scoped). A cooldown with no recorded cause still qualifies.
- ➕ external review fix: a later error on another model replaces `LastError` but leaves the block, so the Codex account-wide cause is also kept in a runtime-only mark (`Auth.credQuotaProbeHidden`). `noteCredentialQuotaProbeHidden` sets it where `markResult` arms or extends the auth-level `credential_quota` block, and the mark sticks while that block stays active. A block restored from the cooldown store has no mark and falls back to its persisted `LastError`. A Claude `5h`/`7d` rejection (window status or representative claim) also requires the probe to report that window. `quotaProbeShowsAvailable` requires every window the probe carries to be one routing can evaluate, so an expired or unparseable reset (for example a millisecond `reset_at`) no longer drops an exhausted window. `now` is read after both locks are taken, so a block that expired while the probe waited does not authorize the reset. An `additional_rate_limits` entry without a `rate_limit` that carries both flags marks the probe incomplete. `api_tools_quota.go` and its test use `github.com/MoeForge/moego/json`.
- ➕ external review fix: the mark became `Auth.credQuotaProbeCause` (`quotaProbeCause`: hidden, Claude `5h`/`7d`), covering both providers. `noteCredentialQuotaProbeCause` derives it from the error and the response's rejected Claude signals and accumulates it while the block stays active, so a longer Claude rejection that replaces the cooldown signals (an active `seven_day_opus` followed by a longer `seven_day`) cannot hide an earlier cause. The auth-level cooldown record persists it (`CredQuotaProbeHidden`, `CredQuotaProbeWindows`), the restore merges it (a legacy record falls back to its `LastError` and cooldown signals), and the credential update paths and `mergeRuntimeCooldownSaveDelta` carry it, so a restart or a file-watcher reload after a billing 429 and a later 502 keeps the block.
- ➕ external review fix: each cause of the mark carries its own deadline (`hiddenUntil`, `claude5hUntil`, `claude7dUntil`): the deadline the error set on its own (`credentialNext`, or the retry hint on the auth-level path), so an ended cause stops holding the block while a longer one still runs (a 24h `seven_day_opus` under a 72h `seven_day`, a 24h billing error under a 72h usage limit). The record persists the deadlines (`CredQuotaProbeHiddenUntil`, `CredQuotaProbeClaude5hUntil`, `CredQuotaProbeClaude7dUntil`). `LastError` and the cooldown signals are read only when the block has no recorded cause, on the live auth and on restore, so an ended cause is not revived from them. `seedInitialForceCooldownDeadlines` seeds the mark (`seedCredentialQuotaProbeCause`) when an auth carries an active block in at registration, update or restore, so a later 502 cannot hide a billing block the credential arrived with. A lone `allowed: false` or `limit_reached: true` of an additional limit still sets `X-Codex-Additional-Limit-Reached` beside the incomplete marker.
- [x] run `go test -race ./sdk/cliproxy/auth/...` - must pass before task 3
- ➕ implementation notes: `registeredModels` (`modelsForRegisteredAuth`) is read before taking the locks in both `ResetQuota` and `ObserveQuotaProbe`, so no registry lock is taken under `m.mu`. The reset keeps the probe observation (`applyCooldownFields` touches only cooldown fields). The persist uses `context.Background()` because `ObserveQuotaProbe` has no context parameter.

### Task 3: Cover the management API path
- [x] in `api_tools_quota_test.go`, extract `newCodexUsageTLSServer(t, body string)`. It handles the `http.DefaultTransport` swap and cleanup. Make the existing test use it, and do not use `t.Parallel`.
- [x] add a test that drives `APICallV8` against that server for a Codex credential in a `credential_quota` cooldown, with body `{"rate_limit":{"allowed":true,"limit_reached":false,"primary_window":{"used_percent":0,"limit_window_seconds":18000,"reset_after_seconds":120},"secondary_window":{"used_percent":0,"limit_window_seconds":604800,"reset_after_seconds":3600}}}`, and asserts through `GetByID` that the cooldown is gone
- [x] add the negative case: the same body with an invalid `secondary_window` (e.g. no reset fields) keeps the cooldown
- [x] run `go test ./internal/api/handlers/management/...` - must pass before task 4

### Task 4: Verify acceptance criteria
- [x] run `gofmt -l .` (no output) and the compile check from `AGENTS.md`
- [x] run `go vet ./sdk/cliproxy/auth/... ./internal/api/handlers/management/...`
- [x] run `go test ./...`

### Task 5: [Final] Update documentation
- [x] `docs/management-api-v8.md:200`: replace "Probes update observations without clearing cooldowns" with the new rule. An available probe on an auth-level `credential_quota` block triggers the same reset as `/routing/cooldown/reset`, including the non-quota and forced model cooldowns it clears.
- [x] `docs/management-api-v8.md:153` and `:1133`: adjust the wording so it stays consistent
- [x] check `:1007` (quota reserve "never writes cooldown state") still reads correctly; the reserve itself is unchanged (still accurate, now at :1022)

## Technical Details
- Lock order in `ObserveQuotaProbe`: `lockAuthMutation(base.ID)`, then `m.mu`. This matches `ResetQuota` and `markResult`, so it cannot deadlock against them.
- Trigger, evaluated in that critical section on the current auth: `available(observation) && authLevelCredentialQuota(now) && notDisabled && !UpdatedAt.After(startedAt)`.
- Incomplete-probe marker: a synthetic header produced only by `quotaProbeHeaders`. It is stored with the other signals; check that it does not change reserve or selector output, since they ignore unknown keys. Being a stored signal, it also shows up in `quota.signals` of `GET /v8/management/credentials`.
- The probe response format is unchanged. The panel sees the effect through `quota_blocked` / `cooldowns` in `GET /v8/management/credentials` on its next refresh.

## Post-Completion
**Deploy** (see the local deploy notes): build from `main`, smoke on a copy, back up, then replace `local.clipproxyapi` and kickstart it. Check first that no request is in flight.

**Live verification**:
- When a Codex account next hits a usage-limit 429 and the provider resets it early, press Refresh on the Quota page. `GET /v8/management/credentials` should show `quota_blocked: false` and no `credential_quota` cooldowns, and `logs/main.log` should contain the info line.
- Check that a Refresh on healthy accounts leaves their `transient_error` cooldowns in place.

**Open question**: whether CLIProxyAPIHome (cluster mode) needs a matching change if it ever proxies usage probes. Nothing in this repo connects it today.
