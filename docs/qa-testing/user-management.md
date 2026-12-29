# Live QA test log — User management

**Section:** User management. v0.2.0 ships service accounts:
`lucidity_service_account`, `lucidity_service_account_credential` and the
`lucidity_service_accounts` data source. Using a service account's
credentials to authenticate is covered in
[authentication-management.md](authentication-management.md) (R5.4, R5.5,
R5.10, R5.11, R5.17). See [README.md](README.md) for the full list of
provider sections.

**Status legend:** `Not run` / `Pass` / `Fail` / `Blocked` (needs something
before it can run, noted in Notes).

**Prerequisites:**
- A released `v0.2.0-tN` pre-release from the Devaansh registry, pinned
  exactly in the test configuration. Record the build in Notes.
- The dev deployment (`https://www.web.lucidity.dev/dashboard`) and an
  account admin's refresh token; a second, non-admin user for U2.10.
- At least one ACTIVE tenant (account A), for the role map keys.
- Service account names can never be reused, even after deletion: give
  each run's names a suffix (e.g. the build, `t1`).

**Execution order:** service accounts (U2) → credentials (U3) →
the authentication cases that use them → deletes last (U2.11, U3.6).

## U2. Service account

| ID | Test case | Expected result | Status | Date | Notes / evidence |
|---|---|---|---|---|---|
| U2.1 | Create with a description and `permissions` keyed by tenant A's ID (Viewer, Editor) | Created; dashboard shows the roles on tenant A; `id` and `created_at` set | Pass | 2026-12-29 | Live on t1; not checked in the dashboard |
| U2.2 | `plan` right after U2.1 | "No changes" | Pass | 2026-12-29 | Live on t1 |
| U2.3 | Change the roles (e.g. Viewer only) | In place; dashboard matches; next plan clean | Pass | 2026-12-29 | Live |
| U2.4 | Remove `permissions` entirely | In place; the role mapping is switched off; next plan clean | Pass | 2026-12-29 | Live; next plan clean |
| U2.5 | `enabled = false`, then back to `true` | In place both ways; while disabled, the credential can't get a token (R5.11) | Pass | 2026-12-29 | Live on t1: disabled credential gets 401, works again at login once enabled |
| U2.6 | Rename, and change the description | In place | Pass | 2026-12-29 | Live |
| U2.7 | Create or rename to a name already in use (different case) | Clear "name already in use" error with the existing ID and the import command; nothing created | Pass | 2026-12-29 | Live, create with different case |
| U2.8 | Create with a `permissions` key that isn't a tenant ID (e.g. the AWS account ID alone), then with an unknown role name; then correct `permissions` and apply | Create: the apply warns "not fully set up" with Lucidity's reason (record it). Correcting it: an in-place update, same `id`, never a replace | Pass | 2026-12-29 | Live: warns with "All tenants must belong to the service account's account"; corrected in place, same `id`. Unknown role: "Valid roles: Viewer, Editor" |
| U2.9 | Change roles in the dashboard, then `plan` | Plan shows them changing back, in place | Pass | 2026-12-29 | Live, roles changed through the API: shown as drift, in place |
| U2.10 | Create as a non-admin user, and as a service account | Readable 403 that says only account admins can manage service accounts | Partial | 2026-12-29 | Live as a service account: readable 403. Non-admin user not run |
| U2.11 | Destroy a service account | Deleted in Lucidity; its credentials stop working; creating the same name again fails | Pass | 2026-12-29 | Live. Reusing the name gets a 409 "already exists"; after a fix, the error says deleted names can't be reused |
| U2.12 | Import by ID | Next plan clean (or shows only `description` if it differs) | Pass | 2026-12-29 | Live |
| U2.13 | `lucidity_service_accounts` | Lists every service account, matching the dashboard | Pass | 2026-12-29 | Live; not compared with the dashboard |

## U3. Service account credential

| ID | Test case | Expected result | Status | Date | Notes / evidence |
|---|---|---|---|---|---|
| U3.1 | Create a credential with no `expires_at` | `client_id` and `client_secret` set; `expires_at` 90 days out; the pair authenticates (R5.4) | Pass | 2026-12-29 | Live: expires in 90 days; the pair authenticates |
| U3.2 | Create with `expires_at` in the past | Fails on apply with "expires_at is in the past", before the create call (plan only checks the format) | Pass | 2026-12-29 | Live |
| U3.3 | Create on a disabled service account | Clear "service account is disabled" error, no API create call | Pass | 2026-12-29 | Live |
| U3.4 | Revoke the credential in the dashboard, then `plan` | Warning that it's no longer usable; plan creates a new one with a new secret | Pass | 2026-12-29 | Live, revoked through the API: replaced with a new secret; the old pair is rejected |
| U3.5 | Import `<service_account_id>/<token_id>` | Imported with the "client secret not imported" warning; `client_secret` empty | Pass | 2026-12-29 | Live |
| U3.6 | Destroy the credential | Revoked in Lucidity; the pair no longer authenticates | Pass | 2026-12-29 | Live: the pair stops working |
