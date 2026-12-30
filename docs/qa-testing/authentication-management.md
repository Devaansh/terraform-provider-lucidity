# Live QA test log — Authentication management

**Section:** Authentication management (Phase 1) — the provider's shared
token-refresh and credential-sourcing layer (`internal/client/auth.go`),
used underneath every resource/data-source regardless of which section they
belong to. There's no resource/data-source of its own to test directly, so
these cases are exercised through whatever section-level operations are
available today (currently Account management's `lucidity_tenant`/
`lucidity_tenants`) — as more sections ship, this log stays the place for
auth-layer-specific findings rather than being duplicated per section. See
[README.md](README.md) for the full list of provider sections.

**Status legend:** `Not run` / `Pass` / `Fail` / `Blocked` (needs something
before it can run, noted in Notes).

**Prerequisites:** a live `LUCIDITY_REFRESH_TOKEN` for a real Lucidity
account (`Lucidity_Business` / `dash-back.lucidity.dev`); local Terraform
pointed at a locally-built provider binary via `dev_overrides` (no Registry
release had been cut yet at the time of this run).

## 5. Provider / auth sanity tests

| ID | Test case | Status | Date | Notes / evidence |
|---|---|---|---|---|
| 5.1 | Full apply cycle — end-to-end auth sanity check | Pass | 2026-09-10 | Real refresh token against `dash-back.lucidity.dev` (`Lucidity_Business` account) — token exchange, access token use, and retries all worked correctly through a full session of applies/imports (exercised via Account management operations). |
| 5.2 | Deliberately invalid/expired refresh token | Pass (nuance found) | 2026-09-11 | A garbage refresh token surfaces clearly at first API use: `"Invalid refresh token"`. **Nuance:** this specific failure mode returns `{message,status,data,trackingCode}` — a different envelope shape than the standard `{success,data,error,requestId}` — so it doesn't parse as `client.APIError` and falls through to a generic "unexpected response body" message rather than the provider's polished "authentication failed (401)" text (see `client.AuthFailedMessage`). That polished message is designed around a real, *expired* token's 401 response (standard envelope); a malformed/garbage token gets a 400 with a different shape instead. Not fixed — low priority, the underlying failure is still surfaced clearly, just less politely worded. |
| 5.3 | Long-running apply spanning the proactive refresh buffer | Pass | 2026-09-12 | A normal `terraform plan`/`apply` can't exercise this — each CLI invocation is a fresh process, so the token-age clock never accumulates past a few seconds. Tested instead with a small throwaway Go harness (not committed) holding one real `client.Client` alive for ~18 minutes, calling `ListTenants` every ~90s. Confirmed: the proactive refresh fired at `12m5s` elapsed — exactly the default 12-minute threshold (`DefaultProactiveRefreshAge` = 15min − 3min) — and every call from `13m35s` through `18m7s` (well past the original token's 15-minute hard expiry) kept succeeding on the new token. Zero failures across the full run. |

---

## v0.2.0 run (revamped APIs)

Covers the revamped token endpoint (`POST /v1/oauth2/token`), both
credential types (a user's refresh token and a service account's client
ID/secret) and the `Authorization: Bearer` header. Exercised through the
data sources (`lucidity_tenants`, `lucidity_service_accounts`) so no case
here changes anything in Lucidity.

**Prerequisites:**
- Terraform CLI and a released `v0.2.0-tN` pre-release from the Devaansh
  registry, pinned exactly. Record the build in Notes. (R5.6–R5.8, R5.15
  and R5.16 ran on a local build before the first pre-release.)
- A user refresh token in the revamped `<accessKey>.<secretKey>` format,
  and one generated before the revamp (if any still exist).
- A service account credential (client ID and secret), plus one service
  account with a read-only role, for R5.17.
- Test deployment: `https://www.web.lucidity.dev/dashboard`
  (`dash-back.lucidity.dev`). R5.15 also touches the other four hosts,
  without credentials.

**Execution order:** R5.15 first (it checks the hosts serve the new
token endpoint at all), then the rest top to bottom.

| ID | Test case | Expected result | Status | Date | Notes / evidence |
|---|---|---|---|---|---|
| R5.1 | User refresh token from `LUCIDITY_REFRESH_TOKEN`; `terraform plan` with a `lucidity_tenants` data source | Plan succeeds and lists the account's tenants | Pass | 2026-12-29 | Live on the published `v0.2.0-t1` against a new, empty dev account: login and both list calls returned 200, 0 tenants. Repeat after the first onboard to see a tenant listed |
| R5.2 | Same, with `refresh_token_file` | Same as R5.1; a trailing newline in the file is ignored | Pass | 2026-12-29 | Same run as R5.1; the file had two trailing newlines |
| R5.3 | Same, with `refresh_token_command` (e.g. `cat` of a file, or a secrets-manager CLI) | Same as R5.1; the command's output never appears in `TF_LOG=DEBUG` | Pass | 2026-12-29 | Same run as R5.1, with `sed` reading a file; token not in the debug log. A failing command shows its stderr and exit status |
| R5.4 | Service account from `LUCIDITY_CLIENT_ID` + `LUCIDITY_CLIENT_SECRET` | Same as R5.1, with the same tenant list as R5.1 (the list returns every tenant in the Lucidity account). Also the same with `tenant_id` set, and for a service account with no roles | Pass | 2026-12-29 | Live: a service account with a role lists the tenant, with and without `tenant_id`. With no roles, login works but every call gets 401; after a fix, the error says the account has no role |
| R5.5 | Service account with `client_id` in the provider block and `client_secret_file`, then `client_secret_command` | Same as R5.1 for both | Pass | 2026-12-29 | Live, both forms |
| R5.6 | `refresh_token_file` and `client_id` both set in the provider block | `terraform validate` fails, naming both attributes; no API call | Pass | 2026-11-23 | `terraform validate`: "Invalid Attribute Combination", pointing at the `client_id` line: "These attributes cannot be configured together: [client_id,refresh_token,refresh_token_file,refresh_token_command]". Lists the whole credential group, not only the two set (the framework's standard message). No API call. Same on t1, 2026-12-28. |
| R5.7 | No credential attributes; both `LUCIDITY_REFRESH_TOKEN` and `LUCIDITY_CLIENT_ID`/`SECRET` set in the environment | Plan fails: "use either a refresh token or service account credentials, not both" | Pass | 2026-11-23 | `terraform plan` with dummy values in all three env vars: "Unable to resolve Lucidity credentials … both LUCIDITY_REFRESH_TOKEN and LUCIDITY_CLIENT_ID/LUCIDITY_CLIENT_SECRET are set: use either a refresh token or service account credentials, not both". Fails in Configure, before any API call. Same on t1, 2026-12-28. |
| R5.8 | `client_id` set, no secret anywhere | Plan fails: credentials incomplete, names the four ways to supply a secret | Pass | 2026-11-23 | `terraform plan`: "service account credentials are incomplete: client ID \"AKSA-dummy\" is set but no client secret (set one of client_secret, client_secret_file, client_secret_command, or LUCIDITY_CLIENT_SECRET)". The client ID is echoed (not a secret). Same on t1, 2026-12-28. |
| R5.9 | Wrong or revoked refresh token | Plan fails with the refresh-token 401 message (wrong, expired or revoked; generate a new one in the dashboard). Recheck the v0.1 nuance in 5.2: a malformed token used to get a 400 in a different shape and a generic message | Pass | 2026-12-28 | t1. A well-formed wrong token: `401`, "Lucidity rejected the refresh token — it may be wrong, expired or revoked". A malformed one (no `.`): `400 INVALID_REQUEST`, "Invalid refresh token", with the `requestId`. Neither token appears in `TF_LOG=DEBUG` output |
| R5.10 | Correct client ID, wrong client secret | Plan fails with the service-account 401 message | Pass | 2026-12-29 | Live on t1: 401 at login, service-account message shown |
| R5.11 | Disabled or deleted service account, or an expired credential | Same message as R5.10 | Partial | 2026-12-30 | Live: disabled (on t1) and deleted service accounts get 401 at login with the right message. Expired credential not run |
| R5.12 | Refresh token generated before the revamp | Works unchanged (engineering: existing tokens keep working) | Not run | | Skip if none exists any more |
| R5.13 | `TF_LOG=DEBUG terraform plan` with each credential type; search the log for the refresh token, client secret and access token | None found; token calls log status, attempt and requestId only | Pass | 2026-12-29 | Live: no refresh token, client secret or access token in any debug log |
| R5.14 | One client session held past 12 minutes (throwaway harness, as in 5.3), for each credential type | Token renewed at ~12 min; calls after 15 min still succeed. A service account renews by re-sending the client credentials | Pass | 2026-12-29 | Live, user token and service account: renewed at the 12-minute mark, calls at 16 minutes succeed |
| R5.15 | For each of the five dashboard URLs' API hosts: unauthenticated `POST /v1/oauth2/token` | 400 `VALIDATION_ERROR` (the endpoint exists). A 404 means that deployment can't run v0.2.0 yet. Other paths can't be checked this way: the gateway answers 401 for any path, real or not | Partial | 2026-12-28 | `dash-back.lucidity.dev` and `dashboard-azurepls.lucidity.cloud`: 400 `VALIDATION_ERROR`. `app.`, `in.app.` and `eu.app.lucidity.cloud` don't resolve from the test machine (same on 2026-11-19); re-run from a network that can resolve them |
| R5.16 | `max_parallel_requests = 0` and `proactive_refresh_buffer_minutes = 15` | Validate-time errors for both | Pass | 2026-11-23 | `terraform validate`: "max_parallel_requests value must be at least 1, got: 0" and "proactive_refresh_buffer_minutes value must be between 1 and 14, got: 15", both in one run. Same on t1, 2026-12-28. |
| R5.17 | Service account with a read-only role runs an apply that writes (e.g. `lucidity_service_account`) | Plan works; apply fails with a readable 403, not a generic error | Pass | 2026-12-29 | Live on t1: readable 403 saying only account admins can create or change service accounts. It appears at apply, from the pre-check |
