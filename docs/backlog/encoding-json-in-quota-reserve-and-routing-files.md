# Fork files still import Go's standard encoding/json

- found: 2026-12-14, plan: 20261213-probe-clears-quota-cooldown, phase: evaluation
- severity: minor
- area: sdk/cliproxy/auth/quota_reserve.go

AGENTS.md forbids Go's standard `encoding/json` in favor of `github.com/MoeForge/moego/json`, but several
files that the probe-clears-quota-cooldown branch does not touch still import it:

- `sdk/cliproxy/auth/quota_reserve.go`
- `internal/api/handlers/management/auth_files_quota_reserve_v8.go`
- tests: `sdk/cliproxy/auth/quota_reserve_test.go`, `quota_reserve_selector_test.go`,
  `quota_reserve_stages_test.go`, and in `internal/api/handlers/management/`:
  `auth_files_quota_reserve_test.go`, `auth_files_quota_reserve_v8_test.go`, `claude_fallback_test.go`,
  `routing_activity_test.go`, `routing_api_credentials_test.go`, `routing_profiles_test.go`

The probe branch switched `api_tools_quota.go` and its test only.

Suggested fix: swap the import for `github.com/MoeForge/moego/json` in each file. Its `RawMessage`,
`Number`, and error types alias the standard ones, and `Marshal`/`Unmarshal` have the same signatures, so
the swap needs no other changes. Then run `go test ./sdk/cliproxy/auth/... ./internal/api/handlers/management/...`.
Leave `examples/plugin/*` alone: those are standalone plugin modules.
