# agy-switch

A plugin for [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) ("CPA") that lets Google's Antigravity command-line program,
`agy`, use the Antigravity accounts that CPA already holds, switching between them when one runs out of quota.

It does go through CPA, but the only thing CPA does here is swap the credentials. `agy` sends its own requests, exactly as it
would to Google. The plugin replaces the sign-in on each request with the current access token of one of CPA's Antigravity
accounts, strips any `Access-Control-*` headers on the way back, and passes everything else through unchanged.

## This copy

This repository was shared on 11 Dec 2026 as a snapshot so that the plugin can be read and tried, and updated later the same day
with the security and refusal-handling fixes described below. It is not where the plugin is developed and is not kept continuously
up to date with later releases: the main source lives in a private repository.

## Changes since the first copy (11 Dec 2026)

Two bugs from the first copy are now fixed:

1. **Caller check, browser protection, and stricter refusal matching**
   - **What was wrong:** The first copy accepted any request sent to `127.0.0.1:8331`. Any program on the same machine (under any
     user account) could send requests to it and have them signed with your Google accounts. It also did not check the `Host` header
     or browser headers such as `Origin`, so a web page open in a browser on the same machine could reach it (and read replies with
     DNS rebinding). It forwarded HTTP methods `agy` never uses (such as `OPTIONS` and `TRACE`) with your Google token attached, and
     it matched plain text in error responses, so a crafted request could make the plugin rest your accounts.
   - **What it does now:** You must configure a `caller_secret` (at least 32 characters) in CPA's config and put that same secret in
     `agy`'s placeholder sign-in file. Before reading the request body, picking an account, or contacting Google, the plugin checks
     `Authorization: Bearer <caller_secret>` in constant time, verifies that `Host` matches the bound loopback address and port, and
     refuses any browser header (`Origin`, `Cookie`, `Referer`, or `Sec-Fetch-*`) with `403` (not `401`, so `agy` does not discard
     its placeholder token and try to sign in again). Any method other than `GET` or `POST` gets `405`, and any `Access-Control-*`
     headers from Google are stripped before answers are sent back. An account is only rested on an HTTP `429` or a structured
     Google RPC quota/rate-limit error (`code` `429` or `8`, `status` `RESOURCE_EXHAUSTED`, or a listed `ErrorInfo` reason) — never
     on plain-text words in an error message.

2. **Sorting used-up quotas from passing overloads (per model, and no self-lockout)**
   - **What was wrong:** One refusal from Google rested an account for a full hour across every model, whether the account's quota
     was actually used up or Google was only briefly busy. If you had only one account (or every account was resting), the plugin
     refused every request itself with `429` for the whole hour without asking Google again, even for models whose quota was still
     available.
   - **What it does now:** Refusals are sorted into two kinds (following CLIProxyAPI 8.1.20's Antigravity `429` rules) and tracked
     **per account and model**:
     - **Used-up quota:** rests that account **for that model only** until the reset time Google names (read in order from
       `RetryInfo.retryDelay`, `ErrorInfo` metadata delay or reset timestamp, `retry-after-ms` / `Retry-After` headers, or a
       `"Resets in ..."` duration in the error message), falling back to `rest_seconds` (default 3600 s) only when Google gives no
       reset time. Other models on the same account keep working. (Requests with no top-level `"model"` field rest the whole
       account.)
     - **Passing overload or rate limit:** rests that account for that model only for Google's short delay, **capped at 240
       seconds** (or **30 seconds** if Google gives no delay).
     - **No self-lockout:** when every account is resting for the requested model, the plugin never refuses on its own — it sends
       the request on the account whose rest ends soonest and passes Google's answer straight back.

## Why

- **CPA already does the hard parts.** CLIProxyAPI keeps a person's subscription sign-ins, renews their tokens and moves between
  accounts when one runs out. That is worth keeping, not rewriting.
- **But its own Antigravity provider writes its own requests.** When we compared what Google receives from `agy` itself with what
  it receives from CPA's Antigravity provider (10 Dec 2026), they differed every time: the User-Agent, how the request and
  session ids are made, and more. Google can tell the two apart.
- **All that was wanted is account switching.** With this plugin, `agy` keeps sending its own requests, and CPA only supplies and
  rotates the account. What Google receives is what `agy` itself would send, apart from the sign-in.
- **A plugin, not a fork.** CPA stays as it is, with its other providers, and `agy` stays as it is: it is pointed at the plugin
  with three environment variables and holds only a placeholder sign-in (carrying the local `caller_secret`). Whatever runs `agy`
  never sees a Google account's token.

## What it does

- Listens on its own address (default `127.0.0.1:8331`, loopback only) for `agy`'s requests. Every request must carry
  `Authorization: Bearer <caller_secret>`, a loopback `Host` matching the bound port, no browser marks (`Origin`, `Cookie`,
  `Referer`, `Sec-Fetch-*`), and method `GET` or `POST`; anything else is refused (`403` or `405`) before reading the body or
  contacting upstream.
- Reads CPA's Antigravity accounts through CPA's plugin host calls (`host.auth.list`, `host.auth.get`). CPA keeps renewing the
  tokens itself; the plugin re-reads them every 30 seconds, and again when a token is within two minutes of expiring.
- Keeps each conversation on one account, by `request.labels.cascade_id` (or a top-level `sessionId`, which `agy` does not send:
  it puts its session id at `request.sessionId`, which this version does not read).
- Changes only three things on a request: the `Authorization` header, the `Host`, and the top-level JSON `"project"` field when
  the chosen account's project differs. Every other header and every byte of the body are passed as they came. Upstream
  `Access-Control-*` headers are stripped, and answers are streamed back as they arrive.
- On a pre-byte HTTP `429`, classifies the refusal (used-up quota vs overload/rate limit), rests that account for that model for
  the appropriate delay, and retries the request once on another non-resting account for that model. A structured refusal that
  arrives with another status or mid-stream is passed to `agy` as it came, and the account rests for later requests on that model.
  When every account is resting for that model, the request goes out on the account whose rest ends soonest.
- It reads no usage figures and polls no limits. If limit-aware switching is ever wanted, the
  [Lamplighter](https://github.com/PosvdM/cpa-plugin-lamplighter) plugin already reads CPA's account limits.

Forwarded routes: `/v1internal:*` to `https://daily-cloudcode-pa.googleapis.com`, `/v1alpha:*` to `https://aicode.googleapis.com`,
and `/oauth2/v2/userinfo` to `https://www.googleapis.com`. Every other path gets `404` (after passing the caller checks).

## What it needs

- CLIProxyAPI **8.1.20** (plugin ABI 1, config schema 12), with at least one Antigravity account signed in.
- Go 1.24 or newer and a C compiler (the plugin is a cgo shared library).
- `agy`. It was tried with agy 1.5.28.

## Build

```sh
make            # builds agy-switch.dylib on macOS, agy-switch.so on Linux
make test       # go vet, go test, and go test -race
```

The same by hand: `CGO_ENABLED=1 go build -buildmode=c-shared -o agy-switch.dylib .`

## Install

1. Copy the library into CPA's plugin folder (`plugins.dir`, or `<plugins.dir>/<goos>/<goarch>`, such as `plugins/darwin/arm64/`)
   as `agy-switch.dylib` (macOS) or `agy-switch.so` (Linux).
2. Generate a random `caller_secret` at least 32 characters long (for example `openssl rand -hex 24`), turn the plugin on in CPA's
   config, and restart CPA. Registration fails if `caller_secret` is missing or shorter than 32 characters:

   ```yaml
   plugins:
     enabled: true
     dir: "/path/to/plugins"
     configs:
       agy-switch:
         enabled: true
         listen: "127.0.0.1:8331"   # loopback only; other addresses are refused
         rest_seconds: 3600         # fallback rest (seconds) for a quota-used-up refusal when Google names no reset delay
         caller_secret: "replace-with-a-random-secret-at-least-32-chars"
   ```

3. Give `agy` a placeholder sign-in file at `~/.gemini/antigravity-cli/antigravity-oauth-token` (mode `600`, since it holds your
   `caller_secret`). `agy` reads the nested `token.access_token` field, which must match `caller_secret`, with an `expiry` far in
   the future (or omitted) and a placeholder `id_token_email`:

   ```json
   {
     "token": {
       "access_token": "replace-with-a-random-secret-at-least-32-chars",
       "token_type": "Bearer",
       "refresh_token": "placeholder",
       "expiry": "2099-01-01T00:00:00Z"
     },
     "auth_method": "consumer",
     "id_token_email": "user@example.com"
   }
   ```

   Then point `agy` at the plugin:

   ```sh
   export AGY_CLI_FORCE_FILE_TOKEN_STORAGE=1
   export AGY_CLI_DISABLE_AUTO_UPDATE=true
   export CLOUD_CODE_URL="http://127.0.0.1:8331"
   export AICODE_ENDPOINT_URL="http://127.0.0.1:8331"
   export USER_INFO_OVERRIDE_URL="http://127.0.0.1:8331/oauth2/v2/userinfo"
   ```

## Current state (11 Dec 2026)

**What has been shown to work**, on one Mac with CPA 8.1.20, agy 1.5.28 and two Antigravity accounts:

- CPA loads and registers the plugin when `caller_secret` is configured, and refuses to register when it is missing.
- `agy` answers plain prompts and runs tool calls through it with no Google sign-in of its own.
- With recorders on both sides of the plugin (tested on the initial version), 35 requests went in and 35 came out in the same order,
  with the method, path, query, HTTP version, every header and the whole body the same except the sign-in.
- The caller wall refuses missing or wrong `Authorization`, a foreign `Host`, `Origin`, and `Sec-Fetch-Site` with `403`, refuses
  `OPTIONS` and `TRACE` with `405`, and strips upstream `Access-Control-*` headers without writing `caller_secret` to CPA's log.
- With a test recorder injecting Google-shaped `429` responses between the plugin and Google:
  - An overload (`RATE_LIMIT_EXCEEDED`, 5 s retry delay) moves the request to the other account immediately and uses the first
    account again once the short delay passes, rather than resting it for an hour.
  - A used-up quota (`QUOTA_EXHAUSTED`, reset in `1h2m3s`) moves the request to the other account and rests the first account only
    for that model, while another model continues to use the first account.
  - When every account is resting for a model, the plugin still forwards the next request on the account whose rest ends soonest
    instead of answering `429` itself, and passes Google's answer through to `agy`.

**Not yet shown:** a conversation staying on its account while another account is also usable (shown in unit tests, not in a live
run with two free accounts); switching caused by Google's own `429` refusals of each kind (the overload, quota, and per-model runs
used Google-shaped refusals injected by a local recorder; Google's own `429` was only seen when no other account was left);
confirming exact rest durations from logs (the plugin's per-request log lines do not appear when CPA debug logging is off); runs
longer than an hour; Linux; more than two accounts.

**Known caveats:** `agy` sends its session id at `request.sessionId`, which this version does not read (it pins conversations by
`request.labels.cascade_id` or a top-level `sessionId`). Calls `agy` makes that have no override variable (such as telemetry to
`play.googleapis.com/log`) go straight to Google rather than through the plugin.

## License

Not chosen yet.
