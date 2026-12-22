# v8 Management API

The base path is `/v8/management`. Configuration endpoints follow the structure in
[config.example.yaml](../config.example.yaml); operational endpoints are grouped
by function. The existing `/v0/management` API remains supported. Its reference is
available in the [management API guide](https://help.router-for.me/management/api).

## Access

The v8 endpoints use the same management key and remote-access policy as v0.
Send `Authorization: Bearer <management-key>` or `X-Management-Key: <management-key>`.
OAuth callbacks validate a pending login state and do not require a management-key
header. Home mode disables local management endpoints for both versions.

Authenticated management responses include `X-CPA-SERVER-ID` when an identity
is available, including on v0 routes that use the management key. Cross-origin
clients can read the header. Authentication failures, CORS preflights, OAuth
callbacks without key authentication, and non-management routes do not expose it.

`GET /v8/management/server/server-id` returns the active server identity:

```json
{"server-id":"20fb88e4-73ab-44db-b5b5-4e7120ba3368"}
```

The endpoint and its header use the same authenticated request snapshot. The
identity is distinct from the Home node identifier: Home config updates do not
replace the local runtime identity.

## Configuration endpoints

All paths below are relative to `/v8/management`.

| Path | Methods | Description |
| --- | --- | --- |
| `/config` | GET, PUT, PATCH | Read, replace, or merge the complete configuration as JSON. |
| `/config.yaml` | GET, PUT | Read or replace the complete configuration as YAML. Pass `?raw=true` on GET to read the exact stored file bytes untouched. |
| `/config/<section>/<field>` | GET, PUT, PATCH, DELETE | Read or modify a section or field using its path in the v8 tree. |

GET renders the persisted configuration in the v8 layout without migrating the
file or adding omitted runtime defaults. Pass `raw=true` (or `raw=1`) to
`GET /config.yaml` to return the exact stored configuration file bytes without
v8 projection, migration, comment rewriting, or YAML re-encoding. Successful v8
configuration writes save the latest layout; reads and rejected writes leave the
file unchanged. Historical v8 paths and request bodies remain accepted as
aliases.

`server.server-id` is a nonzero, hyphenated UUID. Successful v8 writes trim and
lowercase an explicit UUID. If the resulting identity is missing, null, blank,
or invalid, the write saves a fresh UUIDv4. For example, deleting
`/config/server/server-id` rotates the identity, while an unrelated PATCH keeps
an existing valid ID. Include the current ID when using a full replacement if
clients should continue to see the same deployment. Successful writes return
`status`, `config-version`, and the saved `server-id`; the response header matches
the saved value. A read-only configuration without an explicit ID can show its
process-local ID in the read view without persisting it. Set an explicit UUID
if a read-only deployment needs the same ID across restarts.

Only the first YAML document supplies runtime settings. JSON and path writes
preserve the remaining documents byte-for-byte; YAML PUT replaces the complete
stream and preserves the trailing documents supplied in that request. Invalid
YAML in any document rejects the write without modifying the file.

Configuration GET responses and successful writes return a strong `ETag` for
the exact stored bytes. Use it as `If-Match` to guard against lost updates. A
stale conditional write returns `412 Precondition Failed`; an unconditional
write whose file snapshot changes during processing returns `409 Conflict`.
Re-read the configuration before retrying either response.

JSON writes accept the value directly, without a `{ "value": ... }` envelope.
PUT replaces its target. PATCH merges objects and replaces lists and scalars.
Scalar field updates retain existing comments; complete replacements use the submitted document.
DELETE removes a field. Paths identify mapping keys, not array indexes; replace
an entire list to change its entries. Optional per-key `null` overrides inherit
the corresponding group value. Legacy field names are rejected by v8 writes.

| Example path | Value or purpose |
| --- | --- |
| `/config/access/api-keys` | Client authentication keys, for example `["client-key"]`. |
| `/config/api-keys` | All upstream provider groups. |
| `/config/api-keys/codex` | Codex upstream groups. |
| `/config/client/codex/optimize-multi-agent-v2` | Boolean, default `false`; applies to Codex clients across OAuth and API-key routes. |
| `/config/observability/logs/debug` | A boolean, for example `true`. |
| `/config/routing/retry/request-retry` | A number, for example `0`. |
| `/config/plugins/configs/<id>` | A plugin configuration object. |

For example, `PATCH /v8/management/config` with this body disables additional
request retries while preserving other settings:

```json
{
  "routing": {
    "retry": {
      "request-retry": 0
    }
  }
}
```

JSON reads omit TURN usernames and credentials under
`oauth.providers.codex.live-media-relay.ice-servers`; YAML reads include them.
The Home-owned revision fields
`credentials.concurrency.lifecycle-config-revision`,
`credentials.concurrency.observation-barrier-revision`, and `plugins.auth-revision`
cannot be changed through these endpoints.

### ETag and If-Match

Successful reads and writes of `/config`, `/config.yaml`, and
`/config/<section>/<field>` carry an `ETag`: a strong tag holding the SHA-256 of
the whole configuration file, so it is the same for every path. A write
(`PUT`, `PATCH`, `DELETE`) may send that tag in `If-Match`; when the file has
changed since, the write returns `412` `{"error": "precondition_failed"}` with
the `ETag` of the current file and leaves the file unchanged. `If-Match: *`
matches any version, and a write without `If-Match` skips the version check.
When the file changes while a write is being processed, the write leaves the
file unchanged and returns the `ETag` of the current file with `409`
`{"error": "config_changed"}` (without `If-Match`) or `412` (with it). The
comparison is strong: a list of tags matches when one of them does, while a
weak tag (`W/"..."`, as a compressing proxy may send) or a malformed tag never
matches, and an `If-Match` header that is present but blank returns `412`.

A successful write answers with the tag of the bytes it wrote (after layout
and comment normalization), not of a second read of the file. Chain that tag
into the next `If-Match`: if another writer replaced the file in between, the
next write returns `412` instead of overwriting a file the client never saw. A
failed write (`500` `write_failed`) carries no `ETag`.

### Subscription priority and session affinity

To prefer Codex and Claude accounts whose subscription quotas reset soonest,
send `PATCH /v8/management/config/routing` with:

```json
{
  "strategy": "earliest-reset",
  "session-affinity": true,
  "session-affinity-ttl": "24h"
}
```

Without an explicit `routing.selection`, `strategy` only feeds the derived
selection `{primary: reserves, tiebreak: <strategy>}` (see
[Per-key routing profiles and selection pipeline](#per-key-routing-profiles-and-selection-pipeline)).
For `earliest-reset` the selector first applies availability, model eligibility,
and quota reserves (see below) across every credential priority tier. It then
chooses the earliest future reset of a shared subscription window with remaining
quota: Codex primary and secondary windows, or Claude five-hour and seven-day
windows. Manual credential priority applies only when `priority` is one of the
selection slots, for example `{primary: priority, tiebreak: earliest-reset}`.
Equal reset times rotate round-robin. Unknown, malformed, exhausted, and expired
observations do not provide a ranking; credentials without a usable reset are
skipped only while another candidate has one, and when no candidate has one the
selector uses round-robin. Other providers use the same round-robin fallback.
Model-specific additional limits, code-review limits, and paid overage do not
influence this strategy. Existing quota cooldowns still govern availability; an
available usage probe can release a credential-level quota cooldown early (see
below).

Established sessions keep their credential even when another account gains an
earlier reset or higher manual priority. An unavailable, disabled, or removed
credential triggers failover. The affinity TTL measures inactivity and refreshes
on access; bindings are held in memory and are lost on restart, when session
affinity is switched on or off for every profile at once, or when
`session-affinity-ttl` or `session-affinity-subagents` changes. Strategy,
selection, and preference changes keep them. Stable client session IDs give the most reliable affinity;
content-based inference remains available for clients without them. Affinity
preserves the account choice but cannot guarantee an upstream cache hit.

To prefer a particular subscription for new threads, use its `auth_index` from
`GET /v8/management/credentials`:

```json
{
  "preferred-accounts": {
    "codex": "codex-account-index",
    "claude": "claude-account-index"
  }
}
```

Send this body to `PATCH /v8/management/config/routing`. A usable preferred
account takes precedence over automatic ordering, numeric credential priority,
and soft quota reserve levels: it is taken even at soft levels 1-3. Existing
session bindings remain intact when preferences change or are cleared.
Unavailable, disabled, removed, model-ineligible, or hard-reserved preferred
accounts fall back to the configured selection. With affinity disabled,
preferences apply to each request. To restore automatic selection for one
provider, patch its value to `null`; to clear both, patch `preferred-accounts` to
`null`. Other providers are not supported by this setting. These fields form the
shared profile; a client key can replace them with its own profile. Home and
plugin schedulers remain authoritative.

`GET /v8/management/routing/activity` returns
`{"accounts":[{"auth_index":"...","provider":"codex","last_selected_at":"2026-10-02T12:00:00Z"}]}`.
It records actual credential selections in memory, resets on restart, and excludes
removed credentials. An empty `accounts` array means no selections have been
recorded. These timestamps describe the most recent selections, not in-flight
requests or a single globally active subscription: concurrent threads can use
different accounts. Quota refresh probes do not update this activity.

Quota observations come from normal upstream responses and successful Codex or
Claude usage probes through `POST /v8/management/requests/api-call`. Refresh quotas
in CPAMC after adding accounts or restarting to initialize accounts that have
not yet served requests. Probes update observations without counting as model
requests. A probe does not clear cooldowns, with one exception: when the
credential sits in an active credential-level `credential_quota` cooldown (a usage
limit `429` that blocks the whole account) and the probe reports at least one
quota window and shows quota left in every window it reports, the probe runs the
same reset as `POST /v8/management/routing/cooldown/reset`. A Claude window that
has not started yet (utilization `0` without `resets_at`) counts as unused. For
Codex the probe must also report `limit_reached: false` and `allowed: true`, and
no entry of `additional_rate_limits` may report `limit_reached: true` or
`allowed: false`: without model-level cooling a model-specific limit (for example
Spark) blocks the whole credential like the main one, so a reached additional
limit keeps the cooldown and its observation carries
`X-Codex-Additional-Limit-Reached: true`. A probe whose body carries a malformed
window, an `additional_rate_limits` list that is not an array, or an entry
without a `rate_limit` carrying both flags never qualifies (a lone
`allowed: false` or `limit_reached: true` still sets
`X-Codex-Additional-Limit-Reached: true`); its observation
carries the synthetic signal `X-Quota-Probe-Incomplete: true` in `quota.signals`
of `GET /v8/management/credentials` until the next observation replaces it. A
probe whose window routing cannot evaluate (a reset that has already passed or
is not a Unix timestamp in seconds) never qualifies either. Like
the manual reset, this clears every cooldown on the credential, including
model-scoped quota blocks held alongside the credential-level one, non-quota model
cooldowns (for example `transient_error` or `model_not_supported`), and forced
cooldowns. The reset is skipped for disabled or terminally unauthorized
credentials, when the only quota block is model-scoped (the probe cannot tell
which model a block belongs to), when the credential changed while the probe was in
flight, and when the recorded cause of the block is a limit the probe does not
report: a Codex account-wide quota error (`insufficient_quota`,
`credit_balance_exhausted`, or `subscription_sharing_usage_limit_exceeded`, which
stay credential-level even with model-level cooling) or a Claude rejection on a
claim other than the shared 5h and 7d windows (for example `seven_day_opus` or an
overage claim). A Claude rejection of the 5h or 7d window also needs that window
in the probe. Each such cause holds until the deadline its own `429` set, even
after a later error on another model or a longer rejection on another claim, and
across restarts (the cooldown state record keeps the deadlines in
`cred_quota_probe_hidden_until`, `cred_quota_probe_claude_5h_until` and
`cred_quota_probe_claude_7d_until`) and credential reloads. Once a cause has
ended, a probe may release the block even while a longer cause still runs. A
credential registered with an active block takes its cause from the `LastError`
and cooldown signals it carries, held until the block ends. With
`upstream.codex.model-level-cooling` or `upstream.claude.model-level-cooling`
enabled, other usage-limit `429`s produce
model-scoped blocks, so probes do not release them early. The probe response
format is unchanged; the release shows up in `quota_blocked` and `cooldowns` of
`GET /v8/management/credentials`. No background token consumption is generated:
the strategy routes incoming work. It does not initiate traffic to spend a
balance.

For a local CPAMC build, copy its generated `dist/index.html` to the server's
`static/management.html` and set `management.disable-auto-update-panel: true`
to retain the custom panel. The source checkout can remain alongside CLIProxyAPI;
it has its own build and version control. This strategy is implemented for
standalone CLIProxyAPI. Home mode uses a separate control-plane selector and
disables these local management endpoints. CLIProxyAPIHome needs corresponding
selector, quota observation, and configuration support before using this strategy
in a cluster.

### Claude -> Codex subscription fallback

`routing.providers.claude.fallback` with `target: codex` sends selected Claude
models to a Codex subscription:

```yaml
routing:
  providers:
    claude:
      fallback:
        target: codex       # off (default), codex, or api
        mode: auto          # auto (default) or always
        mappings:
          - from: "claude-opus-*"
            to: "gpt-6-astra"
```

The legacy spelling `routing.claude-fallback: {enabled, mode, mappings}` is
still accepted in the shared profile and in key profiles. `enabled: true`
means `target: codex` and `enabled: false` means `target: off`; `mode` and
`mappings` are kept. When a profile carries both blocks and
`providers.claude.fallback` is not empty, it wins and the legacy block is
ignored with a warning on every load; an empty node (`{}`, `null`, or all
fields empty) counts as unset, so the legacy block applies. A file that is only loaded keeps its legacy block. A
configuration write that sends the legacy block converts it into
`providers.claude.fallback` and removes the legacy node (see
[Writing profiles](#writing-profiles)); delete an ignored legacy block by hand
to stop the warning.
See [Per-provider mode and API fallback](#per-provider-mode-and-api-fallback)
for the `api` target.

- A `from` that matches the model exactly wins; otherwise the longest matching
  trailing-`*` prefix wins. Unmapped models stay on Claude. A thinking suffix
  such as `(high)` is kept on the target model.
- `auto` tries Claude first and switches to Codex after a failed Claude round
  instead of waiting out Claude cooldowns. It reacts to 401, 403, 408, 429, and
  5xx responses, to no available Claude credential, and to transient connection
  failures. It never reacts to invalid requests or a canceled client request.
- `always` sends mapped models straight to Codex.
- The Codex leg uses Codex OAuth credentials only. Pinned requests and requests
  that require a non-OAuth credential are never rerouted.
- A profile with `providers.codex.disabled: true` never runs the Codex leg, in
  `auto` or `always` mode, and a profile with `providers.claude.disabled: true`
  refuses Claude requests instead of rerouting them (see
  [Runtime rules](#runtime-rules)). The fallback settings are kept, and the
  legacy `enabled` view below still reports `true`.

`GET /v8/management/routing/claude-fallback` returns
`{"supported": bool, "settings": {...}, "models": {"claude": [...], "codex": [...]}}`
with `Cache-Control: no-store`. `settings` is the legacy
`{enabled, mode, mappings}` view derived from the shared
`providers.claude.fallback`; `enabled` is `true` only for `target: codex`.
`models` lists the model IDs of enabled Claude credentials and Codex OAuth
credentials. `supported` is `false` in Home mode and with a scheduler plugin.
Write the settings through `PATCH /v8/management/config`. A key profile can
carry its own `providers` block (see below).

### Per-provider mode and API fallback

> **Default change.** Upstream API keys of Claude and Codex
> (`api-keys.claude`, `api-keys.codex`) no longer join the primary selection
> pool. Without a `providers` block every profile runs both providers in
> `subscription` mode, which selects OAuth subscriptions only. To use an API
> key, name it in `providers.<provider>.api-credential` and set
> `mode: api`, or set `fallback.target: api` to use it only after the
> subscriptions fail. With no subscription credential at all, a request fails
> with `auth_not_found` and the message
> `no subscription credentials for claude; set routing providers.claude.mode: api`.
>
> Every `api-keys.claude` and `api-keys.codex` entry counts as an API key here,
> including Claude setup tokens (`sk-ant-oat...`) and entries with a custom
> `base-url` gateway. A model or alias served only by such entries returns
> `auth_not_found` until a profile selects the entry (the hint above appears only
> when the provider has no enabled subscription credential at all). A profile
> uses one API key per provider, so `priority`, `weight`, and `prefix` no longer
> choose between several Claude or Codex keys. Other providers' API keys are not
> affected.

Every routing profile (the shared `routing.*` profile and each
`routing.key-profiles.<key>`) can carry a `providers` block with a `claude` and a
`codex` sub-block:

```yaml
routing:
  providers:
    claude:
      disabled: false                  # default false; true refuses requests that need claude
      mode: subscription               # subscription (default) or api
      api-credential: "<auth_index>"   # required for mode: api or fallback.target: api
      fallback:
        target: codex                  # off (default), codex, or api
        mode: auto                     # auto or always; target codex only
        mappings: [{from: "claude-opus-*", to: "gpt-6-astra"}]  # target codex only
    codex:
      disabled: false                  # default false; true refuses requests that need codex
      mode: subscription
      api-credential: "<auth_index>"
      fallback:
        target: api                    # off or api
      speed: fast                      # standard (default), fast, or ultrafast; codex only
      ignore-client-tier: false        # default false; codex only
  key-profiles:
    "client-key-a":
      providers:
        claude: {mode: api, api-credential: "<auth_index>"}
        codex: {api-credential: "<auth_index>", fallback: {target: api}, speed: ultrafast, ignore-client-tier: true}
    "client-key-b":
      providers:
        claude: {disabled: true}       # Claude refused; Codex and other providers stay available
```

`api-credential` is the `auth_index` of an `api-keys.claude` or `api-keys.codex`
entry of the same provider; take it from `api_credentials` in
`GET /v8/management/routing/profiles`. A key profile replaces the shared profile
completely: a key profile without `providers` runs both providers enabled in
`subscription` mode with fallback `off`, and Codex at speed `standard` with the
client tier respected. A shared `disabled: true` therefore does not apply to a key
with its own profile unless that profile sets it too.

#### Validation

Invalid settings fail the load and return `422 invalid_config` on a write. Key
profile paths use the 12-hex key hash, for example
`routing.key-profiles.3f2a9c1b7d4e.providers.claude.api-credential`.

- `mode` must be `subscription` or `api`; `fallback.target` must be `off`,
  `codex`, or `api`. Values are trimmed and lower-cased.
- `mode: api` or `fallback.target: api` without `api-credential` is an error.
- `codex.fallback.target: codex` is an error.
- `mode: api` with a `fallback.target` other than `off` is an error.
- `target: codex` keeps the Claude -> Codex rules: at least one mapping, a `*`
  only at the end of `from`, no duplicate `from`.
- `fallback.mode` and `mappings` under `target: api` are kept but ignored; the
  load logs a warning.
- `speed` must be empty, `standard`, `fast`, or `ultrafast` (trimmed and
  lower-cased). A non-empty `speed` or `ignore-client-tier: true` under
  `providers.claude` is an error; an empty `speed` and `ignore-client-tier: false`
  are accepted there, so a profile read from `GET /v8/management/routing/profiles`
  can be written back unchanged.
- `disabled` is a boolean, valid under both `providers.claude` and
  `providers.codex`. The other fields of a disabled provider are kept and still
  validated, so re-enabling restores them; an invalid `mode` or `fallback` fails
  the load even while the provider is disabled. Disabling both providers is
  allowed: the key then serves no Claude or Codex request.
- `claude.fallback.target: codex` (including one converted from a legacy
  `claude-fallback` block) together with `codex.disabled: true` is not an error,
  so disabling Codex never blocks a save. The fallback is inactive while Codex is
  disabled, and the load logs a warning that names the fallback path, for example
  `routing.providers.claude.fallback: target codex is inactive while routing.providers.codex.disabled is true`.
- An `api-credential` that matches no enabled API-key credential of that provider
  is not an error, because the key may be added later. A successful
  configuration write logs one warning per such profile with the fields
  `profile` (`shared` or the key hash) and `claude_api_credential` /
  `codex_api_credential` (the `auth_index`).

#### Runtime rules

- **`disabled: true`.** A request that needs only the disabled provider is
  refused with `403` before any credential is selected, and no credential is
  put into cooldown. `error.message` is exactly
  `claude is disabled by the routing profile of this API key` when the key's own
  profile disables the provider, and
  `claude is disabled by the routing profile` when the shared profile does (the
  same with `codex`). The message never contains the key or its hash. OpenAI-format
  error bodies, including the realtime routes (`/v1/realtime/...`), carry
  `type: permission_error` and `code: provider_disabled`. Streaming (the error
  arrives before the stream starts), non-streaming, and count-tokens requests,
  and every other endpoint that executes through the proxy (images, compact,
  speech, videos), are refused the same way. When a pre-first-token keep-alive
  (`streaming.send-keepalive-before-ft`) has already started the stream, the
  refusal arrives as the stream's error event with the same type and code.
- A model served by both providers drops the disabled one and runs on the other
  without an error. When every provider of the request is disabled, the 403
  names the first disabled provider of the request. A Claude Thread continuation
  (`thread.previous_message_id`) bound to a Claude credential is refused with the
  Claude 403 instead, because another provider would run it without the
  conversation history; a new Thread runs on the enabled provider. The same holds
  for a continuation with `model: auto` that resolved to a model of another
  provider while Claude is disabled.
- A disabled Codex turns off the Claude -> Codex fallback in both `auto` and
  `always` modes: a Claude request runs on Claude only and a failed primary
  returns its own error. A disabled Claude refuses Claude requests even when a
  Claude -> Codex fallback is configured; the fallback settings are kept but
  inactive.
- A request pinned to a credential of a disabled provider is refused with the
  same 403. A Responses websocket checks its pinned credential at the start of
  every turn: the pin is released as described below when another credential
  can serve the turn; otherwise the turn gets an `error` event with status `403`
  and the refusal message, and never reaches upstream.
- Codex Alpha Search (`/v1/alpha/search`) and Codex live and realtime
  (`/v1/live`) select a Codex credential directly and are refused with the same
  403 when the profile disables Codex. On `/v1/alpha/search` and `/v1/live` the
  body is `{"error": "<message>"}`, a plain string without `type` or `code`, as
  their other errors are; the `/v1/realtime/...` routes use the OpenAI error
  object described above.
- A disable applies to new requests and connections after a hot reload. An open
  Codex duplex websocket forwards follow-up creates and steering frames inside
  its existing upstream stream, so it keeps running until it closes. The hangup
  of an open realtime call (`/v1/realtime/calls/{id}/hangup`) still selects its
  pinned Codex OAuth credential, so the call can be ended; it is not logged as a
  refusal.
- `/v1/models` is global and still lists every model, including models of a
  disabled provider. `model: auto` resolves, with the request's profile, to the
  newest model that has an available credential of an enabled provider, so it
  skips a model whose only available credentials belong to disabled providers.
  When there is none, it resolves to the newest model an enabled provider
  serves, so the request gets that provider's own error (for example a `429`
  while its credentials cool down), and to the newest model of a disabled
  provider only when no enabled provider serves any model, so the request gets
  the 403 whatever the state of the disabled provider's credentials. A
  Responses websocket resolves `auto` the same
  way when it matches its pinned credential to a turn, and ignores credentials of
  disabled providers when it decides how to replay a turn.
- **Primary leg.** Each candidate credential is filtered by the mode of its own
  provider, so a request that selects from a mixed Claude and Codex pool applies
  both modes. `subscription` excludes API-key credentials; `api` allows only the
  API-key credential whose `auth_index` equals `api-credential`. Other providers
  are not affected.
- **`mode: api`.** Subscriptions are skipped. Session affinity works as usual
  within the one credential. A cooling-down key returns its cooldown error with
  `Retry-After`; no other API key is ever substituted. A missing or disabled
  credential returns `auth_not_found` with
  `no enabled claude API key matches routing providers.claude.api-credential`
  (the message does not include the `auth_index`).
- **`fallback.target: api`.** After a failed primary round the same model runs
  again on the same provider with only the profile's API key. The triggers match
  the Codex fallback in `auto` mode: 401, 403, 408, 429, and 5xx responses, no
  available credential, and transient connection failures; never invalid
  requests, a canceled client request, or a request stop. `fallback.mode` does
  not apply: the API target is always `auto`.
- The API leg runs only on the provider that owns the fallback: other providers
  of the request are not retried in it.
- The API leg neither reads nor writes session bindings (also under
  `rebind-on: never` or for a model listed in `rebind-on-models`), so the next
  request of the session starts from the subscriptions again. A Responses
  websocket connection whose turn was served by
  a Codex API key over an upstream websocket pins that key, because the upstream
  websocket holds the conversation state. The pin is kept while no subscription
  is available, so incremental turns continue on the key without a replay. At
  the first turn after a subscription becomes available, the pin is released: an
  incremental turn (`previous_response_id` or `type: append`) closes the socket
  with code `1012` ("upstream requires HTTP replay") so the client replays the
  transcript on a new connection, and a full `response.create` is selected again
  and served by the subscription on the same socket.
- When the API key cannot be selected (cooldown, disabled, removed, unknown
  index), the client gets the primary error with its status and `Retry-After`.
- Fallbacks do not chain: a fallback leg never falls back again. Streaming
  requests fall back only before the response starts.
- A request that can use both providers checks the `claude` fallback first.
- A completed primary round goes to the fallback instead of waiting for a
  cooldown, for both targets.
- The policy is skipped for executions pinned to a credential (Codex websocket
  continuations) and for requests that require their own credential kind or
  policy (the Codex leg of the Claude -> Codex fallback, Codex Alpha Search with
  an API key). `disabled` is the exception: it still refuses those requests
  (see `disabled: true` above). The Responses websocket handler checks a pinned credential
  against the key's current policy at the start of every turn, so a pin the
  policy rejects (an API fallback key, or a credential after a hot-reload `mode`
  change) is released as described above once another eligible credential is
  available. A pin in HTTP upstream mode (after a local compaction turn) needs no
  replay close: the handler rebuilds an incremental turn from its own transcript
  and selects a credential again. The same check applies to the credential that
  produced a compaction the connection replays, so a compaction served by the API
  key does not keep later turns on it.
- A Responses websocket turn pinned to a Codex subscription in native websocket
  passthrough mode reaches the `api` fallback when the subscription fails and no
  other subscription is available: a full `response.create` that fails with 401
  or 429 fails over to the API key on the same socket, and an incremental turn
  that fails with 429 or a quota error gets the `1012` replay close. When the API
  key is also unavailable or `fallback.target` is `off`, the client gets the
  original error.
- Remaining limits: successor turns forwarded by the Codex duplex executor under
  `codex.response-steering` stay on the pinned credential without the turn-start
  check, and a pin in HTTP upstream mode after a local compaction turn returns the
  error for the failing turn instead of reaching the `api` fallback. Under
  `rebind-on: never` (or for a model listed in `rebind-on-models`) the
  turn-start check does not consider the session's binding: while the bound
  subscription cools down and another one is
  available, each incremental turn on an upstream websocket gets the `1012`
  replay close and the replay lands on the API key again.
- Home mode and scheduler plugins keep their own selection: the provider policy,
  `disabled`, and both fallback targets do not apply there. CLIProxyAPIHome does not
  implement the provider policy, so a cluster deployment needs matching selector
  support in Home before using these settings.

#### Codex speed

`providers.codex.speed` and `providers.codex.ignore-client-tier` choose the
`service_tier` of Codex subscription (OAuth) requests. They replace the removed
`oauth.providers.codex.fast-mode` flag. Codex API-key credentials are never
changed, also with `ignore-client-tier: true`.

For each request the executor reads both fields from the profile of the request
and then:

1. If the request carries a `service_tier` and `ignore-client-tier` is `false`,
   the client tier is sent unchanged.
2. If the request carries a `service_tier` and `ignore-client-tier` is `true`,
   the client tier is removed.
3. A request without a tier gets the tier of the profile speed. `standard` sends
   no tier. `fast` sends `priority` when the model's Codex catalog entry
   advertises it. `ultrafast` sends `ultrafast` when the model advertises it,
   otherwise `priority` when advertised, otherwise no tier.

| Path | Client tier removed under `ignore-client-tier` | Speed applied |
| --- | --- | --- |
| `response.create` over HTTP and websocket, plain and streaming, including duplex follow-up turns | yes | yes |
| `/responses/compact` | yes | yes |
| `response.steer` control frames | yes | no |
| Codex API-key credentials, any path | no | no |

- The tier is resolved after protocol translation. The OpenAI Responses
  translator maps `fast` to `priority` and drops tiers it does not know, such as
  `auto` and `flex`. A dropped tier counts as absent, so the profile speed applies
  to it even with `ignore-client-tier: false`. A `null` or empty `service_tier`
  counts as absent too.
- `/responses/compact` is not translated, so its client tier is used as sent: an
  `auto` there is a client tier and is kept unless `ignore-client-tier` is `true`.
- Plugin request normalizers run during translation, so a tier a plugin sets
  (for example the `codex-service-tier` example plugin) counts as the client tier:
  `ignore-client-tier: true` removes it. To force a tier regardless of the
  profile, use a payload rule.
- Payload rules run afterwards and keep precedence over the profile. On
  `/responses/compact` they see the protocol `openai-response`, not `codex`, so a
  rule meant to override or filter the tier on both create and compact requests
  must omit `protocol`.
- An upstream rejection of `ultrafast` (for example, an account without the
  entitlement) is handled like any other upstream error; the proxy never lowers
  the tier and retries. Usage records keep the requested, effective, and response service tier.
- `X-Codex-Routing-Hint` follows the tier of the final upstream body. On a
  websocket it is a handshake header, so it describes the first turn of the
  connection.
- The Claude -> Codex fallback leg uses the Codex settings of the same profile.
- An open Codex duplex websocket session keeps the profile it started with; a
  changed profile applies after the client reconnects. HTTP requests and new
  connections pick up a changed profile on hot reload without a restart.
- Home mode ignores key profiles: every request uses the Codex settings of the
  shared profile in the configuration Home delivers. Under a scheduler plugin
  every request uses the shared profile too.
- A config file that still contains `oauth.providers.codex.fast-mode` keeps
  loading. The value is ignored and not migrated, and the next management write
  comments the key out. A write to `/config/oauth/providers/codex/fast-mode`
  returns 400.

Write the fields through `PATCH /v8/management/config` like any other profile
field:

```json
{"routing": {"providers": {"codex": {"speed": "ultrafast", "ignore-client-tier": true}}}}
```

- A PATCH that names a key without a profile creates a profile that holds only
  the written fields. Because a key profile replaces the shared profile
  completely, that key loses the shared selection, preferred accounts, session
  affinity, and `providers` settings. Send the full profile when you create one,
  for example the key's entry from `GET /v8/management/routing/profiles` with the
  new fields set.
- A PATCH of one field of an existing profile keeps the other fields of that
  profile.
- A PATCH with `null` for `speed` or `ignore-client-tier` stores `null` in the
  file, which is read as the default (`standard`, `false`).
  `DELETE /v8/management/config/routing/providers/codex/speed` (or the
  `ignore-client-tier` path, or the same path under a key profile) removes the
  field from the file.
- `disabled` is written the same way, for example
  `{"routing": {"key-profiles": {"client-key-b": {"providers": {"claude": {"disabled": true}}}}}}`.
  A PATCH with `"disabled": false` re-enables the provider and keeps an explicit
  `disabled: false` in the file.
  `DELETE /v8/management/config/routing/providers/claude/disabled` (or the
  `codex` path, or the same path under a key profile) removes the field. The
  other settings of the provider are not touched by either write, and disabling
  Codex while a Claude -> Codex fallback is configured succeeds (see
  [Validation](#validation)).

#### Logging

`Routing profile selection` lines (see
[Home mode, plugins, and logging](#home-mode-plugins-and-logging)) report
`routing_stage=api` for a credential selected under `mode: api`. Inside a
fallback leg `routing_stage` is `fallback`, `fallback_stage` records the stage
that chose the credential, and `fallback_target` is `codex` or `api`. The
fallback itself logs `Routing <provider> request to API key fallback`
(`claude` or `codex`; fields
`provider`, `source_model`, `fallback_target`, `primary_status`) or
`Routing Claude request to Codex fallback` (fields `source_model`,
`fallback_model`, `fallback_mode`, `fallback_target`, `primary_status`). The
Responses websocket handler logs
`responses websocket: releasing pinned auth rejected by routing policy` (fields
`id`, the websocket session, and `auth_index`, the released credential) when it
releases a credential the policy rejects at the start of a turn. A request
refused because its provider is disabled logs one info line
`Refusing request: provider disabled by routing profile` with the fields
`provider` and `profile` (`shared`, or the 12-hex key hash for a key's own
profile). The
configuration diff reports `routing.providers: updated` for the shared block and
`updated (redacted)` for key profiles; raw keys and API keys are never logged.

### Per-key routing profiles and selection pipeline

Every client key in `access.api-keys` can have its own routing profile. Before
the first stage, a provider with `disabled: true` is dropped from the request, and
a request left with no provider is refused with `403` (see
[Runtime rules](#runtime-rules)). A profile then has five stages, applied in this
order to each request:

1. **Provider mode** (`providers.<provider>.mode`): `subscription` keeps only
   Claude/Codex subscriptions in the candidate pool, `api` keeps only the
   profile's `api-credential` (see
   [Per-provider mode and API fallback](#per-provider-mode-and-api-fallback)).
2. **Sticky session** (`session-affinity`): a session already bound to a
   credential keeps it while it stays usable.
3. **Preferred subscription** (`preferred-accounts`): for a new selection, the
   preferred `claude` or `codex` credential is taken when it is usable.
4. **Pool strategy** (`selection`): `primary`, then `tiebreak`, choose among the
   remaining credentials.
5. **Fallback** (`providers.<provider>.fallback`): after a failed primary round,
   the `codex` target runs stages 1-4 again on Codex with the same key's Codex
   preference and selection; the `api` target runs the same model again with only
   the profile's API key and without session affinity.

A key without a profile uses the shared profile: the global
`routing.session-affinity`, `routing.preferred-accounts`, `routing.selection`, and
`routing.providers` fields (or the legacy `routing.claude-fallback`). A key with a
profile uses it completely. Nothing is inherited from the shared fields: an
omitted block means off or empty, an omitted `providers` means `subscription`
mode with fallback `off` and Codex speed `standard` with the client tier
respected, and an omitted `selection` means
`{primary: reserves, tiebreak: round-robin}`.

```yaml
routing:
  session-affinity: true
  session-affinity-ttl: 24h
  preferred-accounts: {claude: "claude-account-index", codex: "codex-account-index"}
  selection: {primary: reserves, tiebreak: earliest-reset}
  providers:
    claude: {fallback: {target: codex, mode: auto, mappings: [{from: "claude-opus-*", to: "gpt-6-astra"}]}}
  key-profiles:
    "client-key-a":
      session-affinity: false
      preferred-accounts: {claude: "another-claude-index"}
      selection: {primary: priority, tiebreak: round-robin}
      providers:
        claude: {api-credential: "claude-api-key-index", fallback: {target: api}}
        codex: {mode: api, api-credential: "codex-api-key-index"}
```

`key-profiles` is keyed by the exact client key. `session-affinity-ttl` and
`session-affinity-subagents` stay global and apply to every key.

#### Selection slots

`primary` and `tiebreak` accept the same values. Narrowing criteria keep the best
group of candidates; pickers choose one credential.

| Value | Kind | Keeps or chooses |
| --- | --- | --- |
| `priority` | narrowing | The highest manual credential `priority`. |
| `reserves` | narrowing | The lowest soft quota reserve level (see [Quota reserve](#quota-reserve-for-shared-subscriptions)). |
| `earliest-reset` | narrowing | The earliest future reset of a subscription window with remaining quota. |
| `most-remaining` | narrowing | The highest remaining percentage, taking each credential's most constrained window. |
| `round-robin` | picker | Rotates through the group. |
| `weighted-round-robin` | picker | Rotates by credential `weight`; credentials with weight 0 are never chosen. |
| `fill-first` | picker | Uses the first credential until it becomes unavailable. |

`earliest-reset` and `most-remaining` skip credentials without usable quota data
only while another candidate has data; otherwise every candidate stays. A picker
as `primary` makes `tiebreak` inactive. When both slots narrow, or `tiebreak` is
empty, round-robin chooses among the remaining ties. A `tiebreak` without a
`primary` is invalid.

A new selection runs this pipeline per provider:

```text
available = every priority tier; allowed by the provider mode; not disabled,
            cooling down, model-ineligible, or under an active hard quota reserve
if the profile's preferred credential for the provider is available: use it
group = available
for slot in [primary, tiebreak]:
    narrowing slot: keep the best group
    picker slot:    choose one credential from the group and stop
otherwise round-robin chooses from the group
```

The preferred credential is checked before any soft reserve level, so a key keeps
consuming its assigned subscription at soft levels 1-3. Only a hard reserve,
cooldown, disabled status, model ineligibility, or removal moves it to the pool.
Soft levels rank only the remaining pool and only when `reserves` is one of the
slots. Manual credential priority applies only when `priority` is one of the slots.
Executions pinned to a credential, such as Codex websocket continuations, keep
their credential and ignore the provider mode, preferences, reserves, and
selection. A pin to a credential of a disabled provider is refused (see
[Runtime rules](#runtime-rules)). The Responses websocket handler still checks the pin against the
provider mode at the start of each turn and releases a rejected pin once another
eligible credential is available (see "Per-provider mode and API fallback").

#### Legacy configuration

Without `routing.selection`, the shared selection is derived from `strategy`:
`{primary: reserves, tiebreak: <strategy>}`, where `strategy` is `round-robin`
(the default), `weighted-round-robin`, `fill-first`, or `earliest-reset`. A
configuration without `selection` and `key-profiles` keeps its previous behavior
with three differences:

- The manual Priority tier no longer applies implicitly; choose `priority` as a
  slot to keep it, for example `{primary: reserves, tiebreak: priority}` keeps
  the old reserves-then-priority narrowing before round-robin.
- Under `earliest-reset`, equal reset times rotate round-robin instead of always
  choosing the lowest credential ID.
- A shared preferred account is taken at soft reserve levels 1-3 instead of
  counting as unavailable.

Changing `strategy`, `selection`, or preferences takes effect on the next request
and keeps the round-robin position and session bindings.

#### Session affinity per key

The session affinity layer exists while the shared `session-affinity` or any key
profile's `session-affinity` is true. Each request then follows its own profile.
A key with `session-affinity: false` neither reads nor writes bindings, even when
another key binds sessions. Turning affinity on or off for every profile at once,
for example when the last sticky key profile switches off, rebuilds the selector
and drops every existing binding. Edits that keep some profile sticky keep the
bindings. A cold selection for a sticky key runs the full pipeline, including the
key's preferred account. Bindings are kept apart per client key, whether the
key has its own profile or uses the shared one, so a session identity that two
clients happen to share, such as a fixed `prompt_cache_key`, binds separately
for each of them. One session that arrives through two different client keys
therefore gets two bindings, which may point at different credentials.

#### Reading profiles

`GET /v8/management/routing/profiles` returns the shared profile, every key
profile in `access.api-keys` order, the Claude and Codex API-key credentials a
profile can name, and the accepted slot values. The response contains raw client
keys and is sent with `Cache-Control: no-store`.

```json
{
  "supported": true,
  "shared": {
    "session-affinity": true,
    "preferred-accounts": {"claude": "claude-account-index"},
    "selection": {"primary": "reserves", "tiebreak": "earliest-reset"},
    "claude-fallback": {"enabled": true, "mode": "auto", "mappings": [{"from": "claude-opus-*", "to": "gpt-6-astra"}]},
    "providers": {
      "claude": {"disabled": false, "mode": "subscription", "api-credential": "", "fallback": {"target": "codex", "mode": "auto", "mappings": [{"from": "claude-opus-*", "to": "gpt-6-astra"}]}, "speed": "", "ignore-client-tier": false},
      "codex": {"disabled": false, "mode": "subscription", "api-credential": "", "fallback": {"target": "off", "mode": "", "mappings": []}, "speed": "fast", "ignore-client-tier": false}
    }
  },
  "keys": [
    {
      "key": "client-key-a",
      "profile": {
        "session-affinity": false,
        "preferred-accounts": {"claude": "another-claude-index"},
        "selection": {"primary": "priority", "tiebreak": "round-robin"},
        "claude-fallback": {"enabled": false, "mode": "", "mappings": []},
        "providers": {
          "claude": {"disabled": false, "mode": "subscription", "api-credential": "claude-api-key-index", "fallback": {"target": "api", "mode": "", "mappings": []}, "speed": "", "ignore-client-tier": false},
          "codex": {"disabled": false, "mode": "api", "api-credential": "codex-api-key-index", "fallback": {"target": "off", "mode": "", "mappings": []}, "speed": "standard", "ignore-client-tier": false}
        }
      }
    }
  ],
  "api_credentials": {
    "claude": [{"auth_index": "claude-api-key-index", "label": "claude-apikey", "base_url": "", "disabled": false}],
    "codex": [{"auth_index": "codex-api-key-index", "label": "codex-apikey", "base_url": "https://api.openai.com/v1", "disabled": false}]
  },
  "selection_options": {
    "narrowing": ["priority", "reserves", "earliest-reset", "most-remaining"],
    "pickers": ["round-robin", "weighted-round-robin", "fill-first"]
  }
}
```

`shared.selection` and each key's `selection` are effective values: a derived
legacy selection or the key default is shown instead of an empty object.
`providers` is effective too: both sub-blocks are always present, defaults are
filled in, a legacy `claude-fallback` block is already converted, and `mappings`
is `[]` rather than `null`. Both sub-blocks carry `speed` and
`ignore-client-tier`; `codex.speed` shows `standard` when the profile does not set
it, and `claude.speed` is always `""` (see [Codex speed](#codex-speed)). Both
sub-blocks always carry `disabled` (`false` unless the profile sets it), so a
client can detect support for the switch by its presence.
`claude-fallback` is the legacy view derived from
`providers.claude.fallback` for older clients; its `enabled` is `true` only for
`target: codex`. `api_credentials` always has a `claude` and a `codex` list of
API-key credentials sorted by `auth_index`; `disabled` covers disabled
credentials, and the API key itself is never included. Keys from the config
file share a fixed label per provider (`claude-apikey`, `codex-apikey`), so
identify them by `auth_index` and `base_url`.
`preferred-accounts` is omitted when empty. `supported` is `false` in Home mode
and with a scheduler plugin. Take subscription `auth_index` values from
`GET /v8/management/credentials` and fallback target models from
`GET /v8/management/routing/claude-fallback`.

#### Writing profiles

Profiles are written through the configuration endpoints. To set the shared
selection and a key profile, send `PATCH /v8/management/config`:

```json
{
  "routing": {
    "selection": {"primary": "most-remaining", "tiebreak": "weighted-round-robin"},
    "key-profiles": {
      "client-key-a": {
        "session-affinity": true,
        "preferred-accounts": {"claude": "claude-account-index"},
        "selection": {"primary": "earliest-reset"}
      }
    }
  }
}
```

PATCH merges objects, so other key profiles and the fields a profile body omits
stay unchanged. To replace one profile completely, send `null` for it and then
the new profile in two PATCH requests. Keep client keys in the request body:
a key used as a path segment, as in
`PUT /v8/management/config/routing/key-profiles/<key>`, is written to the request
log. To delete a profile, patch it to
`null`; the key then uses the shared profile and the entry is removed from the
file:

```json
{"routing": {"key-profiles": {"client-key-a": null}}}
```

To return to the derived legacy selection, patch `routing.selection` to `null`.

- A profile for a key missing from `access.api-keys` returns `400`
  `{"error": "unknown_api_key", "count": N}`. The body never contains the key, and
  the file is not changed. A `null` entry for an unknown key is accepted because
  it only deletes. An unchanged stale entry already on disk does not block other
  writes; it is dropped on save.
- An unsupported slot value, a `tiebreak` without a `primary`, a provider other
  than `claude` or `codex` in `preferred-accounts`, or an invalid `providers` or
  `claude-fallback` block inside a profile returns `422`
  `{"error": "invalid_config", "message": "..."}`. Messages identify a key profile
  by the first 12 hex characters of the key's SHA-256, for example
  `routing.key-profiles.3f2a9c1b7d4e.selection.primary`.
- On load and hot reload, profiles for keys missing from `access.api-keys` and
  `null` entries are dropped; a missing key is reported as a warning with its hash
  prefix.

Writes that still use the legacy `claude-fallback` block (older panels send it
with each profile and no `providers`) are merged into the stored `providers`
instead of replacing it, so an older client cannot wipe API settings. A legacy
block in the write with a field that is not `enabled`, `mode` or `mappings` (or
a mapping field that is not `from` or `to`), such as `{"enabeld": false}`, is
rejected as `invalid_config` and the file is left unchanged, also when a
non-zero `providers.claude.fallback` wins over the block. So is a
`providers.claude.fallback` with a field that is not `target`, `mode` or
`mappings`; such a node is never empty. The rules below apply to the shared
profile and each key profile in the write that carries `claude-fallback` and no
`providers.claude.fallback`, or one that leaves the merged node empty (`{}`,
`null`, or all fields empty, which load reads as unset, as in a profile read
back and written whole). A `PATCH` is judged by the merged node, so
`{"target": null}` over a stored node that keeps a non-empty `mode` or
`mappings` keeps those fields and is not replaced from the legacy block; over a
stored node with only a `target`, such as `{"target": "off"}`, it leaves the
merged node empty, and the merged legacy block is converted as described below:

- The stored `providers` of that profile is kept; only
  `providers.claude.fallback` is updated from the legacy block.
- `enabled: true` sets `target: codex`. `enabled: false` sets `target: off`,
  unless the stored target is `api`, which is kept because the legacy view cannot
  express it. `mode` and `mappings` are copied in both cases.
- Only the legacy fields the write carries are read; a stored legacy block that
  `providers.claude.fallback` overrides stays ignored. A `PATCH` applies them
  over the stored fallback, so a partial patch such as
  `PATCH /v8/management/config/routing/claude-fallback` `{"enabled": false}`
  keeps the stored `mode` and `mappings`, and a `null` field resets only that
  field. A `PUT` of the block replaces them; a `PUT` of one field (for example
  `/v8/management/config/routing/claude-fallback/mode`) replaces only that field.
- A write that names `providers.claude.fallback` and leaves the merged node
  empty converts the merged legacy block, which load would read, instead of the
  stored fallback the write cleared. A `PATCH` that sends
  `providers.claude.fallback: null` and `claude-fallback: {}` over a stored
  `target: codex` (or `api`) node therefore turns the fallback `off` when the
  merged legacy block is empty or disabled, as it is when the file holds no
  legacy block. A `PATCH` of `{}` keeps a stored legacy block, so an enabled one
  with mappings converts to `target: codex` with its `mode` and `mappings`.
- `DELETE` of a profile's `claude-fallback` path also deletes its
  `providers.claude.fallback` (the fallback is then `off`), unless the target is
  `api`, which is kept.
- The legacy node is removed from the file once `providers.claude.fallback` is
  set, so the file carries one spelling per profile. This applies to the shared
  profile on every `PUT` or `PATCH` that carries `routing` and to each key
  profile the write names; a `DELETE` of another path leaves the legacy node as
  it is. An empty
  `providers.claude.fallback` (`{}`, `null`, or all fields empty) that the write
  does not name leaves the legacy block in place: load reads such a node as
  unset and uses the legacy block, so a write that only changes another field,
  such as `providers.codex.speed`, keeps the Claude -> Codex fallback. A write
  that names an empty `providers.claude.fallback` without sending the legacy
  block removes the stored legacy block, which turns the fallback off; this
  includes a `PUT` of `routing/providers` read back with its empty Claude node.
- A `PUT` of a whole profile that omits `providers` keeps the stored `providers`
  of that profile as well. YAML document writes (`/config.yaml`) are stored as
  sent.

```json
{"routing": {"key-profiles": {"client-key-a": {"providers": {"claude": {"api-credential": "claude-api-key-index", "fallback": {"target": "api"}}}}}}}
```

Profiles follow their key. Removing a key from `access.api-keys` through a
configuration write drops its profile from the runtime configuration and from
the file. To rotate a key through the configuration endpoints, send the new key
in `access.api-keys` and its profile under the new key in the same PATCH; the old
key's profile is dropped. The legacy `/v0/management/api-keys` list endpoints
reconcile profiles automatically: `PATCH` with `{"old": "...", "new": "..."}`,
or an index patch that replaces one key with a new value, moves the profile to
the new key; `DELETE`, a `PUT` that removes keys, and a patch that overwrites a
key with one already listed drop the profiles of keys no longer listed. A `PATCH`
that appends a new key leaves profiles unchanged. Saving always prunes
`routing.key-profiles` to the current profiles and removes the node when it is
empty, so a deleted, rotated, or nulled key does not remain in the file. The
configuration diff in the log reports `routing.selection` changes,
`routing.providers: updated`, and the `routing.key-profiles` count, or
`updated (redacted)`, never keys, credential indexes, or profile contents.

#### Home mode, plugins, and logging

Key profiles apply to native standalone routing only. Home mode resolves no
profile and keeps its control-plane selection; it also disables these management
endpoints. With a scheduler plugin, every request uses the shared profile, so
global preferences and the shared Codex `speed` and `ignore-client-tier` keep
applying there, while key profiles, the provider mode, `disabled` (also a shared
`disabled: true`), and both fallback targets do not apply. Neither mode refuses
a request because of `disabled`, so a provider can be switched off per key only
in native standalone routing. `supported: false` in `GET /v8/management/routing/profiles` does not
turn off the shared Codex speed (see [Codex speed](#codex-speed)). CLIProxyAPIHome does not implement the
provider policy.

Each selection for a key with its own profile writes one info line:

```text
level=info msg="Routing profile selection" auth_index=claude-account-index provider=claude routing_key=3f2a9c1b7d4e routing_stage=preferred
```

`routing_key` is the first 12 hex characters of the key's SHA-256; the raw key is
never logged. `routing_stage` is `sticky` (a bound session reused its credential),
`preferred`, `pipeline`, or `api` (an API-key credential selected for a provider
in `mode: api`). Inside a fallback leg it is `fallback`, `fallback_stage` records
which of those stages chose the credential, and `fallback_target` is `codex` or
`api`. Requests that use the shared profile write no such line.

### Quota reserve for shared subscriptions

A Codex or Claude subscription can also serve tools that do not go through this
proxy. A quota reserve controls when new proxy sessions may use the last part of such a
subscription's quota. Store it in the credential JSON next to `priority`:

```json
{
  "quota_reserve": {"percent": 25, "mode": "soft"}
}
```

`percent` is an integer from 1 to 99. `mode` is `soft` (the default) or `hard`.
Each threshold applies to every subscription window: Codex primary and secondary,
or Claude five-hour and seven-day. The reserve is active when the remaining quota
(`100 - used`) in any window is below `percent`. It is not active when the
remaining quota equals `percent`. The reserve uses the latest quota observation,
a single upstream response or usage probe. A window whose reset time has passed
is ignored. A credential with no usable observation counts as available. Other
providers do not support a reserve. An invalid value in a credential file is
ignored with a warning, and the credential then has no reserve.

The reserve affects only new selections:

- `hard` excludes the credential.
- `soft` assigns a reserve level; level 0 means no active reserve. A usable
  preferred account is taken first at any soft level. Otherwise the `reserves`
  selection slot keeps the lowest available level across all credential priority
  tiers, and the other slot chooses within it; the derived legacy selection
  `{reserves, <strategy>}` applies the levels first. A selection without
  `reserves`, such as `{priority, round-robin}`, ignores soft levels. The deepest
  soft level remains eligible as the last resort.
- When every candidate is excluded by a hard reserve or is cooling down, the
  request gets the usual model-cooldown `429`. Its `Retry-After` points to the
  earliest window reset that would make a candidate selectable again.

A session already bound by session affinity keeps its credential after the
reserve trips, so the session continues. Executions pinned to a credential, such
as Codex websocket continuations, also ignore the reserve; the Responses websocket
turn-start check releases a pin only when the provider mode rejects it, not
because of a reserve. New sessions are bound
elsewhere unless the credential is the profile's preferred account under a soft
reserve. A preferred account under a `hard` reserve counts as unavailable, while a
`soft` reserve does not block it. The reserve is only a selection filter. It
never writes cooldown state.

The proxy does not send background probes. Subscription limits are account-wide,
so upstream rate-limit headers already include usage by other tools, and the next
proxied request refreshes a stale observation. Requests already in flight when
the reserve trips can still overshoot it. Refresh quotas in the CPAMP workbench to observe
idle accounts.

A soft policy can have two additional descending thresholds:

```json
{"quota_reserve": {"percent": 30, "mode": "soft", "steps": [15, 5]}}
```

Here `percent` is soft1, and `steps` supplies soft2 and soft3. Remaining quota at
least 30% is level 0; `[15, 30)` is soft1; `[5, 15)` is soft2; below 5% is soft3.
The highest level across usable windows is the account's level. Each additional
threshold is an integer from 1 to 99 and strictly lower than its predecessor.
A legacy single threshold remains a single soft1 level, even at very low remaining
quota. Hard mode cannot contain nonempty steps.

The credential-list response advertises `quota_reserve_max_levels: 3`. Clients
must check this before sending extra thresholds to an older CPA, which would
discard them. A staged policy must be replaced explicitly: `steps: []` collapses
it to one level, and `quota_reserve: null` removes the reserve. A replacement that
omits steps while a staged policy exists is rejected, except an unchanged
legacy policy can be treated as a no-op.

To set the reserve, send `PATCH /v8/management/credentials/fields`:

```json
{
  "name": "claude-account.json",
  "quota_reserve": {"percent": 25, "mode": "hard"}
}
```

`name` is the credential file name or ID. The stored value is normalized to
`{"percent": N, "mode": "soft"|"hard"}` with optional nonempty `steps`. Set `quota_reserve` to `null` to remove
it; this works for any credential. Invalid values, nested paths such as
`quota_reserve.percent`, and a non-null reserve on a credential other than Codex
or Claude return `400`.

Each entry in `GET /v8/management/credentials` includes:

| Field | Description |
| --- | --- |
| `quota_reserve` | The configured `percent`, `mode`, and optional `steps`. Omitted when no reserve is set. |
| `quota_reserve_level` | The current server-evaluated level from 0 to 3. An active hard reserve reports 1; inspect `mode` to distinguish it. |
| `quota_reserve_active` | `true` when the latest observation is below the reserve. Always present. |
| `quota_reserve_until` | RFC3339 time when the reserve stops applying: the latest reset among the windows below the reserve. Present only while active. A level may improve before this time when its most constrained window resets first. |

Scheduler plugins receive candidates with the reserve already applied: hard-reserved
credentials are removed, and only the lowest available soft level is supplied. The reserve is implemented for standalone CLIProxyAPI. Home mode uses its own
selector and disables these local management endpoints. CLIProxyAPIHome needs
matching reserve support before this works in a cluster.

### Weighted routing with session affinity

Set `routing.strategy` to `weighted-round-robin` to use per-credential integer
`weight` values (default `1`, maximum `1000000`; non-positive values are excluded).
With `routing.session-affinity` enabled, sticky requests, parent inheritance,
Guardian selections, and LCP matches also consume weighted credits without moving
existing bindings. New or reselected sessions favor under-served credentials
within the same eligible credential set. For example, with weights `3:1`, four
sticky requests to the second credential can be compensated by twelve new
requests to the first when both remain eligible.

Different priority tiers, transport preferences, and retry/cooldown candidate
sets keep separate credits; returning to a set resumes its retained credits.
Pinned requests account against the eligible pool before pinning, within the
pinned credential's priority tier and transport class, even when session affinity
is disabled. Pinned and ordinary requests share the same weighted credits. A
lower-priority binding never shifts the request ratio among higher-priority credentials.

Settled credits are capped at ±32 times the eligible pool total, so request
ratios are approximate rather than guaranteed. While reservations are in flight,
committed balances can temporarily exceed the cap; their pending offsets remain
intact until the pool settles, including when the last reservation rolls back. Sticky requests still use their binding at
the cap, but stop adding compensation when their full credit delta cannot fit.
New sessions continue repaying debt and earning credit, so excessive sticky
traffic does not starve smaller-weight peers.

Credits are local to the CPA process and reset on restart, selector replacement,
or bounded pool-cache eviction. Concurrent selections see pending credit; local
selection/binding success confirms it, while failure releases it. In Home mode,
scheduling and credit accounting remain owned by Home. With matching CPA and Home
versions, retained WebSocket responses (including Codex duplex successors) report
`home_selection.reused` through usage so Home can charge later turns without
redispatching or acquiring another concurrency slot. The scheduling model is
carried separately from the upstream model. First-turn primary usage does not
charge again. Split additional-model billing records (such as image usage) carry
`home_selection.additional` and never add scheduling charges, even when they have
independent execution IDs. Each reused execution is charged once through primary
usage; redelivery of that execution ID is deduplicated.
Compensation arrives after completion and uses Home's current eligible
pool and API-key permissions, so it remains approximate. Old peers ignore the
optional metadata; missing usage cannot compensate a reused turn.

### Codex multi-agent configuration migration

`client.codex.optimize-multi-agent-v2` is the sole runtime setting. Loading older
YAML accepts `providers.codex.optimize-multi-agent-v2`,
`oauth.providers.codex.optimize-multi-agent-v2`, and the flat
`codex.optimize-multi-agent-v2` path. The client path always wins conflicts,
including explicit `false` or `null`. If it is absent, the historical OAuth path
wins over `providers`, which wins over the flat path.

These aliases now have client-wide semantics, not OAuth-only scope. Loading does
not rewrite legacy-only settings; normalization removes aliases conflicting with
the client path. A successful v8 write migrates the aliases while preserving their
comments. Historical API paths remain usable. Home configuration publishers
need matching client schema support before emitting the new path; older YAML
payloads remain readable.

## Operational endpoints

All paths below are relative to `/v8/management`. Request and response bodies
retain the corresponding business operation's fields.

| Path | Methods | Description |
| --- | --- | --- |
| `/config/upstream/<provider>` | GET, PUT, PATCH, DELETE | Manage shared provider settings. |
| `/server/server-id` | GET | Get the active deployment UUID. |
| `/server/latest-version` | GET | Get latest release information. |
| `/requests/api-call` | POST | Make an authenticated upstream call. A successful Codex or Claude usage probe records a quota observation and may release a credential-level quota cooldown (see [Subscription priority and session affinity](#subscription-priority-and-session-affinity)). |
| `/routing/cooldown/reset` | POST | Clear credential cooldown. Available usage probes trigger the same reset for credentials in a credential-level quota cooldown. |
| `/routing/session-affinity` | DELETE | Release session-affinity bindings for one `session_id` or one credential (`auth_index` / `name`). |
| `/routing/model-definitions/<channel>` | GET | Get model definitions. |
| `/routing/activity` | GET | Get each credential's latest actual selection time. |
| `/routing/profiles` | GET | Get the shared and per-key routing profiles (including effective `providers`), the Claude/Codex API-key credentials, and the selection slot values. |
| `/routing/claude-fallback` | GET | Get the legacy view of the shared Claude -> Codex fallback settings, support status, and available Claude/Codex model IDs. |
| `/observability/logs` | GET, DELETE | Read or clear application logs. |
| `/observability/logs/errors` | GET | List error-log files. |
| `/observability/logs/errors/<name>` | GET | Download an error-log file. |
| `/observability/logs/requests/<id>` | GET | Get a request log. |
| `/observability/logs/storage` | GET | Get logs directory disk usage and the related logging settings. |
| `/observability/usage/api-keys` | GET | Get API-key usage. |
| `/observability/usage/queue` | GET | Get queued usage events. |
| `/credentials` | GET, POST, DELETE | List, upload, or delete credential files. |
| `/credentials/models` | GET | Get credential models. |
| `/credentials/download` | GET | Download a credential file. |
| `/credentials/status` | PATCH | Change credential status. |
| `/credentials/fields` | PATCH | Change credential fields. |
| `/credentials/refresh` | POST | Refresh credentials. |
| `/credentials/verify` | POST | Run an operator-triggered, account-pinned inference verification using an isolated session and minimal 1-token prompt. |
| `/oauth/import?provider=vertex` | POST | Import a Vertex service account using a multipart `file` upload. |
| `/oauth/auth-url?provider=<provider>` | GET, POST | Start built-in or plugin OAuth (supports `name`/`auth_index` for targeted credential recovery and optional `verify` opt-in). |
| `/oauth/siwc/bind` | POST | Start SIWC binding to an existing file-backed Codex OAuth credential. |
| `/oauth/siwc/status` | GET | Read local SIWC credential status (`off`, `valid`, or `invalid`). |
| `/oauth/status?state=<state>` | GET | Get login status. |
| `/oauth/session?state=<state>` | DELETE | Cancel a login session. |
| `/oauth/callback` | GET, POST | Submit an OAuth callback. |
| `/plugins` | GET | List installed plugins (registered entries include runtime `priority`, `fused`, `artifact_sha256`, `runtime_generation`, and active `management_routes`; disabled or fused plugins advertise empty `management_routes`). |
| `/plugins/<id>` | DELETE | Delete a plugin. |
| `/plugin-routes/<id>/<subpath>` | GET, POST, PUT, PATCH, DELETE, HEAD | Atomically invoke a plugin-owned management route (`/v0/management/<subpath>`) using a dedicated prefix isolated from core `/v8/management/*`, `/v0/management/*`, and `<provider>-auth-url`; requires `X-CPA-Plugin-Generation` (per-process monotonic positive integer with random startup offset) and accepts optional `X-CPA-Plugin-SHA256` (64-char hex digest, recommended to verify binary identity across restarts). (`OPTIONS` is handled by global CORS preflight.) |
| `/plugins/store` | GET | List the plugin store (supports optional `?refresh=true` to bypass cached release checks). |
| `/plugins/store/<id>/install` | POST | Install or update a plugin. |
| `/plugins/<id>/quota` | GET, POST, DELETE | Read, fetch, or reset plugin quota. |

### Logs directory storage

`GET /observability/logs/storage` scans the logs directory that the request
logger, `main.log`, and the `logs-max-total-size-mb` cleaner share. It works
whether or not `logging-to-file` is enabled. The directory is `$WRITABLE_PATH/logs`
when `WRITABLE_PATH` is set, otherwise `logs` under the process working directory
when that directory exists and is writable, otherwise `<auth-dir>/logs`. It is not
resolved against the config file's directory, and the response does not include
the path. Example response:

```json
{
  "total_bytes": 3456789012,
  "total_files": 18234,
  "capped_bytes": 3401234567,
  "capped_files": 18220,
  "oldest_modified_at": "2026-11-05T08:00:00Z",
  "newest_modified_at": "2026-11-05T12:56:16Z",
  "limit_mb": 10000,
  "request_log": true,
  "logging_to_file": true
}
```

| Field | Description |
| --- | --- |
| `total_bytes`, `total_files` | Every regular file in the directory tree, including subdirectories. Symlinks are not counted. |
| `capped_bytes`, `capped_files` | Top-level `*.log` and `*.log.gz` files: the set `logs-max-total-size-mb` is enforced against. It includes the protected `main.log`. |
| `oldest_modified_at`, `newest_modified_at` | Oldest and newest modification time of the counted files, in UTC RFC 3339. `null` when no file was counted. |
| `limit_mb` | Runtime `logs-max-total-size-mb`, with defaults applied; `0` means no cap. |
| `request_log` | Whether request logging is on: `request-log` with defaults applied, and `false` when `commercial-mode` is enabled. |
| `logging_to_file` | Runtime `logging-to-file`, with defaults applied. |

- Bytes are logical file lengths, the same values the cleaner sums. They are
  not allocated disk blocks, so they can differ from `du`.
- A missing logs directory returns 200 with zero counts and `null` times.
- The scan is not atomic. While logging continues, files can be written or
  removed during the scan, so two calls can return different values.
- Entries below the logs directory that cannot be read are skipped. A logs
  directory path that cannot be read, or is not a directory, returns 500 with
  an `error` field.

## Credential model aliases

`POST /credentials` and `PATCH /credentials/fields` accept `model_aliases` as an
array of objects or `null`. The canonical field takes precedence over the legacy
`model-aliases` spelling. For example, `[{"name":"upstream","alias":"public","force-mapping":true}]`
routes `public` to `upstream`. Use JSON booleans for `fork`, `force-mapping` and
`openapi`. Invalid types and nested alias patches are rejected before saving
the credential. Patching the field with `[]` or `null` clears the override.
Aliases in `models`, plugin defaults and global rules can still apply.

## OAuth

The login URL is shared by all providers. Set the required `provider` query
parameter to `claude`, `codex`, `antigravity`, `kimi`, `kimi-ai`, `xai`, `devin`,
`copilot`, `meta`, or a registered plugin provider ID. For example:

```http
GET /v8/management/oauth/auth-url?provider=codex
Authorization: Bearer <management-key>
```

Keep any provider-specific login parameters in the query string. To target recovery
at a specific existing credential, pass `name` (or `auth_index`) via query parameter
or POST JSON body; authenticating a different account will be rejected rather than
overwriting or clearing the target credential's recovery state. By default, post-login
inference verification is not executed automatically to avoid unexpected token
consumption; operators may explicitly opt in by passing `verify: true` (and optional
`verify_model`) when starting the targeted login, or trigger verification explicitly
after adoption via `POST /v8/management/credentials/verify` (`{"name":"<file>","model":"<optional-model>"}`).
The login response includes the authorization URL and a session `state` (plus `target_auth_id`
when targeted). Use that state for status queries and cancellation.

Callbacks accept `provider`, `state`, `code`, and `error` as GET query parameters
or POST JSON fields. POST also accepts `redirect_url` containing the complete
callback URL. If `provider` is omitted, it is inferred from the pending state;
an explicit provider must match that state. Poll until the status is `ok` or
`error`; `wait` means the login is still pending. Callback acceptance alone does
not mean credential exchange and persistence have completed.

Import uses `POST /v8/management/oauth/import?provider=vertex`. The `provider`
query parameter is required; Vertex is currently the supported import provider.

### Sign in with ChatGPT (SIWC) binding

SIWC is a second credential partition of an existing Codex credential, not a new
provider. This flow is available only in standalone CPA with local file-backed
Codex OAuth credentials. Home mode and non-file storage backends are not supported.

Start a binding with management authentication:

```http
POST /v8/management/oauth/siwc/bind
Authorization: Bearer <management-key>
Content-Type: application/json

{"name":"codex-example.json"}
```

`name` identifies an existing managed credential by its ID or file name; it is not
an arbitrary filesystem path. The credential must contain nonempty outer Codex
access and refresh tokens. A successful start returns:

```json
{
  "status": "ok",
  "url": "https://auth.openai.com/api/accounts/authorize?...",
  "state": "<random-state>",
  "flow": "siwc_bind",
  "expires_in": 300
}
```

Opening the returned URL starts authorization. Its redirect URI is fixed to
`http://127.0.0.1:1455/auth/callback`. This endpoint does not start a listener on
port 1455: for remote deployments, paste the complete URL from the browser address
bar, even if the loopback page cannot be reached, and submit it to the server:

```http
POST /v8/management/oauth/callback
Content-Type: application/json

{"provider":"codex","redirect_url":"http://127.0.0.1:1455/auth/callback?state=<state>&code=<code>&client_id=<issued-client-id>"}
```

The v8 callback also accepts `state`, `code`, and `client_id` directly as POST JSON
fields or GET query parameters. Initial SIWC binding requires the **issued**
`client_id` from the callback; the authorization URL's `dynamic_agent_client` is
not a substitute. When rebinding a credential that already stores an issued
`siwc.client_id`, the server reuses that registration on the authorization URL
(without `agent_name_hint`), accepts callbacks that omit `client_id` or return the
same `client_id`, and rejects callbacks with a different `client_id` without
exchanging tokens. Error callbacks can supply `error` instead of `code` and
`client_id`. Conflicting parameters are rejected. The target, PKCE verifier, device
ID, saved client ID, and redirect URI are retained on the server and cannot be
changed by a callback. Callback values are handed directly to the SIWC session
rather than written to legacy callback files. Neither callbacks nor status responses
return tokens.

Poll `GET /oauth/status?state=<state>` until `ok` or `error`. `wait` means binding
has not completed, including while tokens are being exchanged. Success means the
new `siwc` partition and `use_siwc=true` have been saved and published to the auth
manager. Other credential fields are retained. Rebinding explicitly replaces the
SIWC partition while reusing a valid existing device ID and issued client ID.

`DELETE /oauth/session?state=<state>` cancels a pending binding. Cancellation that
wins the commit gate prevents saving a late token response; cancellation after
commit returns `cancelled:false`. Duplicate callbacks and a second pending binding
for the same credential return `409`. Missing targets return `404`; ineligible
targets and incomplete callbacks return `400`. Deleting or replacing the target
through the v8 credential API invalidates its pending binding. An old server
returns `404` for the start endpoint; clients must not fall back to ordinary Codex
login. Sessions are process-local, expire after five minutes, and do not survive
restart; deployments with multiple independent instances require session affinity.

Query local SIWC status for a Codex credential with `GET /v8/management/oauth/siwc/status?name=<name>` (or `?auth_index=<auth_index>`). The endpoint reads local credentials and runtime rejection state without triggering refresh or upstream verification requests, and returns `{"status": "off" | "valid" | "invalid"}`.

For Codex entries, `GET /credentials` includes these non-secret summary fields:

| Field | Type | Meaning |
| --- | --- | --- |
| `siwc_bind_supported` | boolean | This credential is eligible for the binding flow. Missing means unsupported. |
| `use_siwc` | boolean | Requests are configured to use the nested SIWC credential. |
| `siwc_status` | string | Local SIWC status: `off`, `valid`, or `invalid`. |
| `siwc_bound` | boolean | SIWC access token, refresh token, and issued client ID are present; not a live validity check. |
| `siwc_expires_at` | optional RFC3339 string | Stored SIWC expiration, when available. |
| `access_token_expires_at` | optional RFC3339 string | Active access token expiration deadline, when available. |
| `next_refresh_after` | optional RFC3339 string | Next scheduled automatic refresh check, when in the future. |
| `requires_sign_in` | boolean | Automatic renewal failed with a terminal grant rejection and independent sign-in is required. |
| `renewal_state` | string | Renewal lifecycle state: `sign_in_required`, `expired_sign_in_required`, `retry_scheduled`, `awaiting_first_renewal`, or `renewal_verified`. |
| `recovery_stage` | string | Post-login runtime adoption and verification stage: `sign_in_required`, `quota_blocked`, `loaded`, `inference_verified`, or `renewal_verified`. |
| `adopted` | boolean | Whether the current credential version is loaded in the running auth manager. |
| `inference_verified` | boolean | Whether the current credential version has completed an inference response. |
| `renewal_verified` | boolean | Whether the current credential version has completed an automatic refresh cycle. |
| `refresh_error` | optional object | Sanitized last refresh failure (`code`, `message`, `http_status`) with no tokens, codes, or URLs. |
| `next_action` | optional string | Required operator recovery action (`sign_in` when `requires_sign_in` is true). |
| `recovery_hint` | optional string | Operator guidance explaining instance-scoped OAuth recovery when `requires_sign_in` is true. |
| `renewal_event` | optional object | Deduplicated structured event (`renewal_sign_in_required`) for terminal renewal failures. |

The v0 callback and credential-list contracts are unchanged. SIWC activation,
unbinding, and standalone SIWC credential creation are not separate management
operations in this release.

## Session affinity release

Release session-affinity bindings without restarting the server or interrupting
in-flight requests:

- Release one session:
  ```http
  DELETE /v8/management/routing/session-affinity?session_id=<session_id>
  Authorization: Bearer <management-key>
  ```
- Release every binding held by one credential (by `auth_index` or `name`):
  ```http
  DELETE /v8/management/routing/session-affinity?auth_index=<auth_index>
  Authorization: Bearer <management-key>
  ```
  ```http
  DELETE /v8/management/routing/session-affinity?name=<credential_name>
  Authorization: Bearer <management-key>
  ```

Parameter rules and response semantics:

- `session_id` and credential selectors (`auth_index` / `name`) are mutually
  exclusive. Passing neither or both returns `400 Bad Request`.
- In credential mode, an unknown credential returns `404 Not Found`.
- Releasing a session (or credential) with no active bindings is idempotent and
  returns `200 OK` with `"removed": 0`.
- Releasing a session removes its bindings for every client key that bound it.
- When session affinity is off for every profile (the shared
  `routing.session-affinity` and every key profile's `session-affinity`), the
  endpoint returns `200 OK` with `"active": false` and `"removed": 0`
  (credential lookup still validates that the target exists).
- Requests already in flight are unaffected and cannot restore a released
  binding; subsequent requests for released sessions re-select under current
  priorities.

## v0 compatibility

The `/v0/management` endpoints keep their original paths and payloads. In
particular, `GET /v0/management/config` does not add `server-id` to its JSON.
Existing contracts include
provider-specific OAuth login URLs, callbacks, status queries, and cancellation.
For example, `GET /v0/management/codex-auth-url` and
`GET /v8/management/oauth/auth-url?provider=codex` start the same login flow.

Legacy flat configuration endpoints such as `/debug`, `/request-retry`, and
`/codex-api-key` exist under `/v0/management` only.
`/v0/management/api-keys` continues to manage client authentication keys; the v8
equivalent is `/v8/management/config/access/api-keys`.

Legacy-only configuration files keep their layout until a successful v8
configuration write. When both layouts specify a field, the new field takes
precedence and its legacy equivalent is removed. V0 setters keep legacy-only
files in their original layout; existing v8 files are saved in the latest v8
layout. `PUT /v0/management/config.yaml` still replaces the complete file and
accepts legacy, new, or mixed layouts, normalizing v8 documents on save.

Plugin OAuth uses the shared v8 login endpoint. Other plugin-defined HTTP
extensions retain their declared `/v0/management` routes.
