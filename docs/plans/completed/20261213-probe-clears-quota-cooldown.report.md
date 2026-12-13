# Report: Clear stale quota cooldown after a successful usage probe
plan: `/Users/echeg/Projects/CPA/CLIProxyAPI-migration/.loopai/worktrees/probe-clears-quota-cooldown/docs/plans/20261213-probe-clears-quota-cooldown.md` · branch: `probe-clears-quota-cooldown` · base: `main` · mode: full · executor: claude · task model: claude:opus:high · review model: claude:opus:xhigh · started: 2026-12-13T10:14:08Z · finished: 2026-12-13T23:37:34Z

## Summary
**Task (from the plan):**

> - **Problem.** When Codex or Claude credentials get a 429 usage limit, CPA puts them in a `credential_quota` cooldown. The cooldown lasts until the reset time from the error, which can be days away. When the provider restores quota early (a used reset credit, an early weekly reset), the usage probe records the new observation. That probe is a GET to `wham/usage` / `api/oauth/usage`, sent through `POST /v8/management/requests/api-call`. It does not touch the cooldown (`docs/management-api-v8.md:200`).
> - **Result.** The panel shows 100% remaining while the router still skips the credential.
> - **Live example, 2026-12-13.** The probe at 11:18 showed andreas/maria/eirini with `Used-Percent: 0` and `Limit-Reached: false`. Their cooldowns still ran until 13.12 16:00 and 15.12 09:51, so three Pro accounts sat idle until someone called `/routing/cooldown/reset` by hand.
> - **Change.** A successful probe that shows every probed quota window available, on a credential with an active auth-level `credential_quota` block, runs the same reset as `POST /v8/management/routing/cooldown/reset` (`Manager.ResetQuota`). The check and the reset run inside one critical section.

**Result:**

A successful Codex or Claude usage probe sent through `POST /v8/management/requests/api-call` now releases an active auth-level `credential_quota` cooldown. It does this by running the same reset as `POST /v8/management/routing/cooldown/reset`. `ResetQuota` was split into `resetQuotaLocked`, which runs under the locks, and `finishQuotaReset`, which runs after unlock for the registry, scheduler and cooldown store. `ObserveQuotaProbe` now takes `lockAuthMutation` and then `m.mu`. It reads `now` under those locks and makes the decision and the reset in one critical section.

The reset runs only when all of these hold:
- **The probe shows quota in every window it reports.** Every reported window must be one routing can evaluate. Probes with no windows, malformed windows or a malformed `additional_rate_limits` list are marked with the synthetic `X-Quota-Probe-Incomplete` header. For Codex the probe must also report `limit_reached: false` and `allowed: true`, and no additional limit may be reached (`X-Codex-Additional-Limit-Reached`).
- **The block is active and auth-level.**
- **The credential is usable and unchanged.** It is not disabled, not terminally unauthorized, and did not change while the probe was in flight.
- **The probe can see every cause of the block that is still running.** Each cause is recorded with its own deadline. A Codex account-wide quota error and a Claude claim other than 5h/7d (such as `seven_day_opus`) are causes no probe reports. A Claude 5h/7d rejection requires the probe to report that window.

These causes are kept in `Auth.credQuotaProbeCause`. They survive a later error that replaces `LastError`, a credential reload, a save-delta merge and a restart: the cooldown record gains three deadline fields. They are also seeded when an auth enters the manager with an active block.

Run outcome:
- **Tasks:** all 5 plan tasks are checked off, none blocked or skipped. 5 task iterations, 0 failed retries.
- **Internal review:** 3 loop iterations, ended by `review_done`.
- **External review:** 4 iterations. 12 findings, all fixed, one of them partly filed to backlog. The final round found no issues.
- **Post-review:** 1 iteration, no line changes.

Phase durations:
| phase | duration_ms | approx. |
|---|---:|---|
| tasks | 758383 | 12m 38s |
| internal review | 4391803 | 1h 13m |
| evaluation | 2952081 | 49m 12s |
| external review | 40104451 | 11h 08m |
| other | 59 | <1s |

Together the phases take 48206777 ms (about 13h 23m), which matches the start-to-finish window. External review took about 83% of that time. Finalize did not run, so there was no base sync. The diff is against local `main` via the merge base `f05058568`.

## Change scope
| stage | code | tests | docs | other | added | deleted | vs tasks |
|---|---:|---:|---:|---:|---:|---:|---:|
| tasks | +147 | +360 | +47 | +0 | +554 | -72 | 100% |
| internal review | +120 | +213 | +38 | +0 | +371 | -44 | +67% |
| codex:gpt-6.3-astra:high | +264 | +462 | +43 | +0 | +769 | -65 | +139% |
| post-review | +0 | +0 | +0 | +0 | +0 | -0 | +0% |

- **Size:** 13 files, +1593 / −80, in 9 commits.
- **Task commits (5):**
  - `77726fc34`: predicate and incomplete marker
  - `1cbe58e0f`: reset from the probe
  - `92b794519`: management API coverage
  - `56ed59dc8`: acceptance checks (plan file only)
  - `0fdabfc44`: docs
- **Internal-review fix commits (3):** `1e139f8d7`, `75b28fb37`, `c8ca6fd39`.
- **External-review fixes:** one commit holding all four Codex rounds (`f98952d27`, 13 files, +769 / −65).
- **Production code:**
  - `sdk/cliproxy/auth/quota_probe.go`: predicate, cause type, trigger
  - `internal/api/handlers/management/api_tools_quota.go`: window validity, additional limits, switch to `moego/json`
  - `sdk/cliproxy/auth/conductor_cooldown.go`: `ResetQuota` split, cause noted at both `markResult` arming sites, record build/equality/restore
  - small carry-through edits in `types.go` (+6), `cooldown_state.go` (+12), `conductor_lifecycle.go` (+2) and `conductor_persistence.go` (+4)
- **Tests:**
  - `quota_probe_test.go`: about 819 changed lines
  - `api_tools_quota_test.go`: about 197 changed lines
  - an 8-line flake fix in `sdk/cliproxy/antigravity_models_timeout_test.go`
- **Docs:** `docs/management-api-v8.md`, the plan file, and one new backlog file.
- **Stage table:**
  - The external review stage changed more lines than the tasks stage: +769 / −65, or +139% of the tasks stage. Internal review added +67%.
  - The stage totals (+1694 / −181) are larger than the net diff because later stages rewrote lines added earlier.

## Evidence
loopai recorded no validation runs (see Validation). The before/after evidence below comes from the external-review evaluator responses in the supplied facts, plus the diff. None of it was re-run for this report.

- **Old behavior, per the plan and the pre-change docs:** `docs/management-api-v8.md` said "Probes update observations without clearing cooldowns". On 2026-12-13 three Pro accounts showed `Used-Percent: 0` and `Limit-Reached: false` but stayed in cooldown until someone reset them by hand.
- **New behavior, per the diff:**
  - `TestAPICallV8ProbeReleasesCredentialQuotaCooldown` sends `APICallV8` to a TLS usage server and checks through `GetByID` that the cooldown is gone.
  - Its negative case, with an invalid `secondary_window`, checks that the cooldown stays.
  - These tests are new, and no run against the pre-change code is recorded.
- **Mutation checks reported by the evaluator (fail with the fix removed, pass with it):**
  - Iteration 1:
    - `TestManagerObserveQuotaProbeAfterLaterModelError`: a billing 429, then a 502, then a probe.
    - `TestManagerObserveQuotaProbeChecksExpiryUnderLocks`: uses the lock's waiter count, not a sleep.
  - Iteration 2:
    - the restart mode, through a real `FileCooldownStateStore`
    - the reload mode, through `Manager.Update`
    - the overlapping Claude rejection test. It was named `...KeepsClaudeCauseAfterLongerRejection` that round; the final file has `TestManagerObserveQuotaProbeClaudeOverlappingRejections`.
  - Iteration 3:
    - `TestManagerObserveQuotaProbeKeepsAdoptedAccountQuotaBlock` fails without `seedCredentialQuotaProbeCause`.
    - Both expiry tests fail when expired deadlines still count. These are the Claude 24h-under-72h case and `TestManagerObserveQuotaProbeReleasesAfterAccountQuotaEnds`.
- **Pre-existing flake:** `TestAntigravityColdStart_RefreshesExpiredTokenUsingAuthProxy` failed with "TempDir RemoveAll cleanup: directory not empty" and also failed at HEAD without the branch's changes. Before the fix, 2 of 4 batches of 10 runs failed. After switching to `StopAutoRefreshContext`, it passed 60 runs in a row.
- **Final checks reported by the evaluator before commit `f98952d27`:** `gofmt` clean, the server builds, `go vet` passes, and `go test -race` passes for `sdk/cliproxy/auth` and `internal/api/handlers/management`. `go test ./...` exited 0. The Codex reviewer could not re-run tests itself because its sandbox blocked Go's temp directory.

## Risk
**medium**

- **Behavior:** A management probe can now clear every cooldown on a credential. That includes `transient_error`, `model_not_supported`, forced and model-scoped quota cooldowns. This is the accepted side effect of reusing the manual reset.
  - A wrong release costs one more upstream error, and then the cooldown arms again.
  - A wrong hold leaves things as they were before, with manual reset still available.
  - Most review rounds closed fail-open gaps, which shows the decision is subtle.
- **Public APIs:**
  - The Go SDK gains two exported constants (`QuotaProbeIncompleteHeader`, `QuotaProbeAdditionalLimitReachedHeader`) and three exported fields on `CooldownStateRecord`. All are additive.
  - The management API response format is unchanged. `GET /v8/management/credentials` can now show `X-Quota-Probe-Incomplete` / `X-Codex-Additional-Limit-Reached` in `quota.signals`. `/requests/api-call` has a new side effect.
- **Data schemas:** Persisted cooldown records gain `cred_quota_probe_hidden_until`, `cred_quota_probe_claude_5h_until` and `cred_quota_probe_claude_7d_until`, all `omitempty`.
  - Older records restore through the `LastError` / cooldown-signal fallback.
  - The auth package and store code have no `DisallowUnknownFields`, so an older binary ignores the new fields.
- **Configuration:** No new keys. The behavior follows the existing `upstream.<provider>.model-level-cooling`.
- **Concurrency:**
  - `ObserveQuotaProbe` now takes the per-auth mutation lock before `m.mu`. This is the same order `ResetQuota` and `markResult` use, so it cannot deadlock against them.
  - `registeredModels` is read before the locks.
  - On a reset, the probe now persists under `m.mu` as `ResetQuota` does, and it serializes with other mutations of the same credential.
  - The new runtime field is carried through both update branches and `mergeRuntimeCooldownSaveDelta`. Any future copy path must carry it too.
- **Migrations:** None needed.

## Merge danger
**Door:** two-way
A revert restores the old probe behavior and manual-only reset. Any new record fields already written stay in the store as unknown `omitempty` JSON, which the older code ignores.

**Blast radius:** routing
This affects which Codex/Claude OAuth credentials are available while they sit in `credential_quota` cooldown, and the release can also wipe their non-quota cooldowns. Checked for this report, outside the run facts: local `main` and `origin/main` (`73fefaa9e`) are 9 commits past the branch point. That work is the Codex client-version-gate plan, mostly `conductor_request_scoped_errors.go` and tests. It touches none of this branch's files, and `git merge-tree` reports a clean merge.

## Migrations and operational steps
No database, configuration or data migration is needed. The three new cooldown-record fields are optional, and existing records fall back to `LastError` and cooldown signals.

Operational steps from the plan's Post-Completion:
- **Deploy:**
  - Build from `main` and smoke-test on a copy.
  - Back up, then replace `local.clipproxyapi` and kickstart it.
  - First check that no request is in flight.
- **Live verification:**
  - The next time a Codex account hits a usage-limit 429 and is reset early, press Refresh on the Quota page. `GET /v8/management/credentials` should show `quota_blocked: false` with no `credential_quota` cooldowns, and `logs/main.log` should contain "usage probe shows quota available; released credential quota cooldown".
  - Check that a Refresh on healthy accounts leaves their `transient_error` cooldowns in place.
- **Open question:** whether CLIProxyAPIHome needs a matching change if it ever proxies usage probes. Nothing in this repo connects it today.

## Plan deviation
All five tasks are checked off. Blocked: none. Skipped: none. The nine added items are all done and listed in the plan:

1. **Implementation notes, Task 1:** the marker is `QuotaProbeIncompleteHeader`. It is set only next to usable signals, copied into the observation by `ObserveQuotaProbe`, and an unstarted Claude window counts as valid.
2. **Review fix:** an unused Claude window is recorded as `Utilization: 0` without a reset and counts as available. This was first a separate `claudeProbeWindowsUnstarted` helper, later folded into `quotaProbeShowsAvailable`.
3. **Review fix:** the Codex probe now reads `additional_rate_limits` and sets `X-Codex-Additional-Limit-Reached`, so a Spark-type block is no longer released.
4. **Review fix:** the persist-error path is tested with `mockFailingAuthStoreForResetQuota`. This replaces the plan's Task 2 bullet saying it would stay untested. A probe-path test now covers the registry, cooldown store and auth store.
5. **Review fix:** `quotaProbeSeesCooldownCause` skips the reset when the cause is a Codex account-wide quota error or a Claude claim the probe does not report.
6. **External fix, iteration 1:**
   - a runtime cause mark that survives a later `LastError`
   - a Claude 5h/7d rejection requires that window in the probe
   - every reported window must be one routing can evaluate. This replaces the plan's `subscriptionRemainingForAuth` `ok && percent > 0` rule with a per-window check through `subscriptionWindows`.
   - `now` is read under the locks
   - additional-limit entries without both flags mark the probe incomplete
   - `moego/json` in the handler and its test
7. **External fix, iteration 2:** the mark became `quotaProbeCause` for both providers. It is persisted in the cooldown record, merged on restore, and carried through the update paths and `mergeRuntimeCooldownSaveDelta`. The record and the update paths were outside the plan's file list.
8. **External fix, iteration 3:**
   - each cause has its own deadline
   - `LastError` and cooldown signals are read only when no cause is recorded
   - causes are seeded in `seedInitialForceCooldownDeadlines`
   - a lone additional-limit flag still sets the reached header
9. **Implementation notes, Task 2:** `registeredModels` is read before the locks, the reset keeps the probe observation, and the persist uses `context.Background()`.

Two changes are not in the plan's drift list:
- The fix for the pre-existing flaky `TestAntigravityColdStart_RefreshesExpiredTokenUsingAuthProxy`, which is outside the plan's scope.
- The new backlog file.

## Backlog
- `docs/backlog/encoding-json-in-quota-reserve-and-routing-files.md`, "Fork files still import Go's standard encoding/json" (added, severity minor). It is filed and still open. It comes from the external-review JSON finding: this branch fixed only its own files (`api_tools_quota.go` and its test). The entry lists two production files and nine test files the branch does not touch, starting with `sdk/cliproxy/auth/quota_reserve.go` and `internal/api/handlers/management/auth_files_quota_reserve_v8.go`. The suggested fix is a mechanical import swap.

## External review
### codex:gpt-6.3-astra:high
- label: codex
- iterations: 4
- duration_ms: 43056421
- ended by: done
- had findings: true
- truncated: false in every iteration

**Iteration 1**
- P1: a Codex billing cooldown can be cleared after an unrelated 502 replaces `LastError` -> fixed
- P2: a Claude probe can release a cooldown without reporting the rejected 5h/7d window -> fixed
- P2: an exhausted window with an expired or unparseable reset is silently ignored -> fixed
- P2: cooldown expiry is evaluated before the locks are taken -> fixed
- P3: malformed additional-limit entries fail open -> fixed
- P3: new `encoding/json` imports break the AGENTS.md rule -> fixed in the branch's files; the other files were filed to backlog

**Iteration 2**
- P1: Codex billing protection is lost after a restart, because the cooldown store omitted the flag -> fixed
- P2: credential reloads drop the protection -> fixed
- P2: overlapping Claude rejections can lose an active cause -> fixed

**Iteration 3**
- P2: expired causes block early recovery -> fixed
- P2: a billing cooldown carried in at registration loses its protection -> fixed
- P3: incomplete additional limits drop explicit rejection signals -> fixed

**Iteration 4**
- NO ISSUES FOUND. The reviewer could not re-run tests because its sandbox blocked Go's temporary build directory.

## Validation
loopai recorded no validation commands.
- duration_ms: 0
- runs: 0

The gofmt, build, vet, race and full-suite checks listed under Evidence were reported by the review agents during the loop. They are not loopai validation runs and have no recorded timings.