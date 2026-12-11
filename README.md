# agy-switch

A plugin for [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) ("CPA") that lets Google's Antigravity command-line program,
`agy`, use the Antigravity accounts that CPA already holds, switching between them when one runs out of quota.

It does go through CPA, but the only thing CPA does here is swap the credentials. `agy` sends its own requests, exactly as it
would to Google. The plugin replaces the sign-in on each request with the current access token of one of CPA's Antigravity
accounts, and passes everything else through unchanged, both ways.

## This copy

This repository is a snapshot, shared on 11 Dec 2026 so that the plugin can be read and tried. It is not where the plugin is
developed, and it will not be updated with later fixes or releases: the source lives in a private repository.

## Why

- **CPA already does the hard parts.** CLIProxyAPI keeps a person's subscription sign-ins, renews their tokens and moves between
  accounts when one runs out. That is worth keeping, not rewriting.
- **But its own Antigravity provider writes its own requests.** When we compared what Google receives from `agy` itself with what
  it receives from CPA's Antigravity provider (10 Dec 2026), they differed every time: the User-Agent, how the request and
  session ids are made, and more. Google can tell the two apart.
- **All that was wanted is account switching.** With this plugin, `agy` keeps sending its own requests, and CPA only supplies and
  rotates the account. What Google receives is what `agy` itself would send, apart from the sign-in.
- **A plugin, not a fork.** CPA stays as it is, with its other providers, and `agy` stays as it is: it is pointed at the plugin
  with three environment variables and holds only a placeholder sign-in. Whatever runs `agy` never sees an account's token.

## What it does

- Listens on its own address (default `127.0.0.1:8331`, loopback only) for `agy`'s requests. `agy` is pointed there with three
  environment variables and given only a placeholder sign-in.
- Reads CPA's Antigravity accounts through CPA's plugin host calls (`host.auth.list`, `host.auth.get`). CPA keeps renewing the
  tokens itself; the plugin re-reads them every 30 seconds, and again when a token is within two minutes of expiring.
- Keeps each conversation on one account, by `request.labels.cascade_id` (or a top-level `sessionId`, which `agy` does not send:
  it puts its session id at `request.sessionId`, which this version does not read).
- Changes only three things on a request: the `Authorization` header, the `Host`, and the top-level JSON `"project"` field when
  the chosen account's project differs. Every other header and every byte of the body are passed as they came. Answers are
  streamed back as they arrive.
- When Google answers `429`, it rests that account (an hour by default) and, since no byte of the answer has been sent yet,
  retries the request once on the next account. A quota-used-up error that comes in another form is passed to `agy` as it came,
  and the account rests for the requests after it.
- It reads no usage figures and polls no limits. If limit-aware switching is ever wanted, the
  [Lamplighter](https://github.com/PosvdM/cpa-plugin-lamplighter) plugin already reads CPA's account limits.

Forwarded routes: `/v1internal:*` to `https://daily-cloudcode-pa.googleapis.com`, `/v1alpha:*` to `https://aicode.googleapis.com`,
and `/oauth2/v2/userinfo` to `https://www.googleapis.com`. Every other path gets `404`.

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

1. Copy the library into CPA's plugin folder (its `plugins.dir`) as `agy-switch.dylib` (or `agy-switch.so`).
2. Turn it on in CPA's config, then restart CPA:

   ```yaml
   plugins:
     enabled: true
     dir: "/path/to/plugins"
     configs:
       agy-switch:
         enabled: true
         listen: "127.0.0.1:8331"   # loopback only; other addresses are refused
         rest_seconds: 3600         # how long an account rests after a 429 or quota-used-up answer
   ```

3. Give `agy` a placeholder sign-in file at `~/.gemini/antigravity-oauth-token`, with a non-empty `access_token` that is not a
   real token, an `expiry` far in the future (or none), and an `id_token_email`. Then point `agy` at the plugin:

   ```sh
   export AGY_CLI_FORCE_FILE_TOKEN_STORAGE=1
   export AGY_CLI_DISABLE_AUTO_UPDATE=true
   export CLOUD_CODE_URL="http://127.0.0.1:8331"
   export AICODE_ENDPOINT_URL="http://127.0.0.1:8331"
   export USER_INFO_OVERRIDE_URL="http://127.0.0.1:8331/oauth2/v2/userinfo"
   ```

## Current state (11 Dec 2026)

**What has been shown to work**, on one Mac with CPA 8.1.20, agy 1.5.28 and two Antigravity accounts:

- CPA loads and registers the plugin.
- `agy` answers plain prompts and runs tool calls through it with no Google sign-in of its own.
- With recorders on both sides of the plugin, 35 requests went in and 35 came out in the same order, with the method, path,
  query, HTTP version, every header and the whole body the same except the sign-in.
- A `429` moves the next request to the other account; when every account is used up, Google's own refusal reaches `agy`
  unchanged.

**Not yet shown:** a conversation staying on its account while another account is also usable (in the test only one account
was usable at a time); a switch caused by Google's own `429` (only a test's `429` was used); an account coming back after its
rest; runs longer than an hour; Linux; more than two accounts.

**Known limit:** with a single account, one `429` from Google makes the plugin refuse every request itself for the whole rest
(an hour by default), without asking Google again, even for models whose quota is not used up.

**Known gaps, found by a security review on 11 Dec and not yet fixed.** Treat the plugin as a local tool for one person on a
machine nobody else uses, and do not leave it running unattended:

- **The listener does not check who is calling.** Any program on the machine, under any user account, can send requests to it
  and have them signed with your accounts.
- **A web page may be able to reach it.** It does not check the `Host` header or browser markers such as `Origin`, so a page in a
  browser on the same machine could send it requests (and, with DNS rebinding, read the answers).
- **It forwards HTTP methods `agy` never uses** (for example `TRACE`) with the token on them.
- **A crafted request can make it rest your accounts** for an hour.

They are not fixed in this copy, and this copy will not be updated (see "This copy" above).

## License

Not chosen yet.
