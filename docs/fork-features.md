# Quota routing and WebSocket transport

For a new server installation, see [Server setup](../deploy/README.md).

## Branches

All fork work is on `main`. Merge upstream into it:

```bash
git fetch upstream
git merge upstream/main
```

`origin` is this fork and `upstream` is `router-for-me/CLIProxyAPI`. The panel
fork uses the same layout.

This fork uses the management UI from
https://github.com/rexlManu/Cli-Proxy-API-Management-Center.
The UI opens the quota ledger by default. It has provider totals, account rows,
quota bars, reset times, and an email visibility control. Dark mode uses a black
background and white primary text.

## Claude Code 2.1.321 compatibility

The default Claude software profile uses Claude Code `2.1.321`, Stainless SDK
`0.128.0`, and Node `v26.12.1`. The billing version and beta headers use the
same CLI baseline. This supports models such as Fable 5.2 that reject Claude
Code versions below `2.1.290`.

This profile comes from upstream. The fork synced upstream `v8.1.35`, so the
earlier backport is no longer a separate change.

The fork keeps its existing native-client allowlist and opt-in Agent SDK CLI
compatibility. Quota polling uses the same profile defaults as model requests.

Explicit `upstream.claude.header-defaults` values still override the baseline.
Remove obsolete software overrides, or update the User-Agent, package version,
and runtime version together. Cached profiles normalize to the configured
baseline. No credential or cache deletion is needed.

## Agent SDK client compatibility

Upstream v8.0.36 recognizes `sdk-ts` requests as native Claude Code and passes
through their SDK identity. The optional setting below applies the existing
CLI cloak policy to `sdk-*` clients instead:

```yaml
upstream:
  claude:
    cloak-agent-sdk: true
```

The default is `false`. Interactive CLI and VS Code requests keep their native
behavior. Explicit `never` or `uncloak` credential policies still take precedence.
With cloaking active, SDK requests use the CLI User-Agent and `cc_entrypoint=cli`.
The existing cloak path can also move system instructions, alias tool names,
and adjust cache markers. Caller instructions remain part of the request unless
strict mode is enabled.
Messages, streaming Messages, and token counting use the same selection policy.
User payload rules still run after the built-in payload changes.

This is a client identity compatibility option. It does not increase a quota or
guarantee lower usage. Anthropic controls subscription accounting. See the
[Agent SDK quota report](https://media.wtf/claude-5h-window-agent-sdk.html).

## Configuration

For the v8 configuration layout:

```yaml
routing:
  strategy: earliest-reset

oauth:
  providers:
    codex:
      enable-websocket-upstream: true
```

Existing files that explicitly select `round-robin` retain that choice. Change
`routing.strategy` to `earliest-reset` to enable quota routing. Set it back to
`round-robin` to disable quota routing. Files with no routing strategy use
`earliest-reset`.

For a legacy configuration file, the Codex transport option is under
`codex.enable-websocket-upstream`.

## Account selection

The selector prefers the available Claude or Codex account whose longest quota
window resets first. For example, it repeatedly selects an account with weekly
quota left and a reset tomorrow before an account that resets in four days.
Claude model-specific weekly windows apply only to the requested model family.
The selector ignores expired reset data and does not use exhausted windows as a
reason to prefer an account.

Equal or unknown reset times use round-robin. Explicit account priority,
provider/model eligibility, cooldowns, pinned accounts, and existing session
bindings still apply. With session affinity enabled, the reset preference applies
when a session first selects an account or fails over. It does not move a healthy
session on every request.

Reset data comes from generation responses and Codex WebSocket quota events.
Refreshing quotas in the management UI also updates routing data through the v8
API. Only successful responses from the official Claude and Codex usage endpoints
can update that data. A quota refresh does not clear a cooldown or a request error.
Refresh each page of accounts before relying on reset order for the whole pool.

## WebSocket transport

The existing `GET /v1/responses` endpoint accepts a WebSocket upgrade and
`response.create` messages. A client that uses this endpoint can send several
turns over one connection. Use the normal proxy API key for authentication.

`oauth.providers.codex.enable-websocket-upstream: true` also lets an HTTP/SSE
client use the Codex WebSocket executor upstream. The option is off when omitted
and on in this fork's example configuration. Per-account `websockets: false`
forces HTTP. API-key credentials require an explicit `websockets: true` override.
Compact requests still use HTTP. Existing handshake fallback and failover rules
remain in place. Upstream's per-account `http_to_websockets: true` also turns
WebSockets on for one account, without the provider-wide option.

HTTP clients still make HTTP requests to the proxy. Switching their upstream
transport alone does not make the client connection persistent. The existing
executor reuses a socket when the caller supplies an execution session; requests
without an execution session use a temporary socket.

Claude subscription requests keep the existing HTTP streaming transport. This
fork does not add a Claude upstream WebSocket protocol.

The transport change uses the approach discussed in upstream PRs
[#4907](https://github.com/router-for-me/CLIProxyAPI/pull/4907) and
[#3562](https://github.com/router-for-me/CLIProxyAPI/pull/3562). It keeps this
checkout's execution lifecycle guards.

## Use the modified panel

The panel source is in the sibling management UI repository. To install a local
panel, build that repository with its documented Bun command and copy
`dist/index.html` to this server's static directory as `management.html`.
`MANAGEMENT_STATIC_PATH` can set that directory.

Set `management.disable-auto-update-panel: true` when using a locally built panel.
To use automatic downloads, publish a `management.html` release asset in the UI
fork. Creating the fork or pushing source changes does not create that asset.

## Persistent quota history

The proxy records Claude and Codex quota readings every five minutes. Readings
are stored indefinitely in `quota-history.jsonl` inside the auth directory.
The file contains account indexes and quota values, without account tokens.
Keep the auth volume when you deploy a replacement.

The management API exposes readings at `GET /v8/management/quota/history`.
The optional `since` query parameter uses Unix seconds and defaults to the
last 24 hours. Use `since=0` to read all stored history.

The quota page shows one card each for Claude and Codex, with three past days
and a forecast for the next ten. All accounts count as one weekly pool. A Codex
Pro Max account counts as 2.5 accounts. The forecast uses the burn rate of the
last three hours, uses the account that resets first, and refills each account
at its reset time. It is an estimate and ignores the 5-hour limits.

Claude's Fable limit has its own view, for accounts whose plan reports one. The
Claude and Codex tabs also show the drain rate. Accounts with no reading in the
last hour are left out.

## Client API key policies

The API Keys page gives each client key a label, allowed accounts, quota limits,
account weights and usage history. A key without a policy keeps full access.

- **Accounts**: a restricted key only uses its selected accounts. Every selection
  path checks this, including pinned accounts, session affinity and retries. A
  request without a usable account returns 403.
- **Limits**: each key has 5-hour and weekly limits in percent of the upstream
  quota. An account limit stops the key once the accounts are used that far by
  anyone. An own limit stops it once its own share reaches the value. Both can be
  set per account and over all accounts. The latter compares the average of the
  key's Claude accounts and of its Codex accounts separately. Accounts without a
  reading in the last 30 minutes are left out while others still report. A
  reached limit returns 429 with `Retry-After`.
- **Weights**: new sessions of the key spread over its accounts by weight and
  ignore `routing.strategy`. Missing weights count as 1. Weight 0 is a backup.
  Existing sessions stay on their account. Account priorities still come first.
- **Usage**: requests and tokens per UTC day, account and model.

The own share is an estimate. Each increase of an account's usage is split among
the keys that used it since the previous increase, by token cost. An increase
without such a key waits ten minutes for a running request to finish. Usage outside
the proxy can end up on a key that was active at the same time. Requests already
running can push a key slightly over its limit. Limits need Claude or Codex quota
readings and use the general weekly limit, not model limits such as Fable. Home
mode does not support policies. Codex Alpha Search and Codex Live follow the
account rules but report no tokens, so they are missing from the usage history.
A global weight of 0 under `weighted-round-robin` and plugin schedulers take
precedence over key weights.

Files in the auth directory: `api-key-policies.jsonl`, `api-key-shares.jsonl` and
`api-key-usage-YYYY-MM.jsonl`. They identify keys by SHA-256 and never contain the
key. If the policy file cannot be read, the proxy refuses all client keys until the
file is fixed and the proxy restarts. A policy belongs to the key's value, so a
key changed by hand in `config.yaml` starts without a policy.

Management API: `GET /v8/management/client-keys`,
`PUT /v8/management/client-keys/{sha256}/policy` and
`GET /v8/management/client-keys/usage?since=YYYY-MM-DD`.

## External proxies

The External Proxies page adds other CLIProxyAPI servers with a name, endpoint, API
key and management key. They stay separate from the own accounts: no client key can
use one until its policy lists it on the API Keys page. This includes keys without
a policy. A key can use the whole proxy or any of its three parts: Claude, Codex and
Gemini. Codex includes every model that is neither Claude nor Gemini. Weight 0 makes an external proxy a backup. Key limits do not apply to it.

Claude models are sent with the Claude protocol, Gemini models with the Gemini protocol
and all other models with the Responses protocol. The model list is read when a proxy is saved and then every ten
minutes. Until a key may use the proxy, a request for a model that only exists there
is refused.

The management key is only used to read seats, their limits and their usage. If a Claude or Codex
seat has no reading from the last ten minutes, the other server is asked to query
the provider with its own token. Gemini limits are always read this way. Servers with only the v0 management API work too.

If the other server runs this fork, the panel also shows how much of each of its seats
this server used, and the recorded quota history of its seats. Usage of other keys of
that server is dropped before it reaches the panel. Other servers only report the total
per external proxy, which this server counts itself.

Realtime audio over WebSocket (`GET /v1/realtime`) uses an own Codex account first and
an external proxy when no own account is available or it has no quota left. The other
Codex Live endpoints and Codex Alpha Search only use own accounts.

Both keys are stored in `external-proxies.jsonl` in the auth directory with mode 0600.
Redirects are not followed, and a new endpoint needs new keys, so keys never reach
another server.

Management API: `GET` and `POST /v8/management/external-proxies`, `PUT` and `DELETE`
on `/{id}`, and `GET` on `/{id}/seats`, `/{id}/usage?since=YYYY-MM-DD` and
`/{id}/quota-history?since=<unix seconds>`. None of them returns a key.

## Gemini limits in T3 Code

The CLIProxyAPI source of T3 Code only reads Codex, Claude and Grok limits. For Gemini,
add an "HTTP quota source" with the URL `<server>/v8/management/quota/t3` and the
management key as token. It lists the Antigravity accounts of this server and of the
external proxies. Readings are kept for five minutes.
