# Live QA test log — User management

**Section:** User management (v0.2.0). From `-t1`, service accounts:
`lucidity_service_account`, `lucidity_service_account_credential` and the
`lucidity_service_accounts` data source. From `-t2`, users: `lucidity_user`
and the `lucidity_users` and `lucidity_roles` data sources. Using a service account's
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
  account admin's refresh token; a second, non-admin user for U2.10
  and U4.16.
- At least one ACTIVE tenant (account A), for the role map keys.
- Service account names can never be reused, even after deletion: give
  each run's names a suffix (e.g. the build, `t1`).
- **A deleted user's email can never be invited again.** Use throwaway
  addresses with a per-run suffix (plus-addressing, such as
  `name+tf-t2-viewer@company.com`) in a mailbox you can open, to see the
  invitations arrive. Two ACTIVE cloud accounts (A and B) for U4.4 and U4.8;
  with one, those are Partial.

**Execution order:** data sources (U1) → users (U4) → service accounts (U2)
→ credentials (U3) → the authentication cases that use them → deletes last
(U4.14, U2.11, U3.6).

## U1. Users and roles data sources

| ID | Test case | Expected result | Status | Date | Notes / evidence |
|---|---|---|---|---|---|
| U1.1 | `lucidity_users` with no filters | Every current user, deactivated ones as `INACTIVE`; names, emails, `is_account_admin` and role assignments match the dashboard | Not run | | |
| U1.2 | Filter by `status = "ACTIVE"`, by part of an `email` (mixed case), and by `role` | Only matching users; the email filter ignores case | Not run | | |
| U1.3 | `status = "DISABLED"`, then `status = "active"` | Fails at plan, listing `ACTIVE` and `INACTIVE` | Not run | | |
| U1.4 | A filter that matches nobody | Empty list, no error | Not run | | |
| U1.5 | More than 100 users (if the account has them) | All of them returned | Not run | | Skip if the account is small |
| U1.6 | `lucidity_roles` | Viewer and Editor, with their permissions and `new_user_default`, matching the dashboard | Not run | | |
| U1.7 | U1.1 and U1.6 as a service account, with and without `tenant_id` | Same results as the admin, or a readable 403; record which | Not run | | |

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

## U4. User

| ID | Test case | Expected result | Status | Date | Notes / evidence |
|---|---|---|---|---|---|
| U4.1 | Invite with Viewer on account A | Created; invitation email arrives; dashboard shows Viewer on A only; `id` is a UUID | Not run | | |
| U4.2 | `plan` right after U4.1 | "No changes" | Not run | | |
| U4.3 | Invite with `role = "viewer"` (lower case) and no `name` | Created as Viewer; `name` is whatever Lucidity records; next plan clean | Not run | | |
| U4.4 | Change A from Viewer to Editor; then add Viewer on account B; then remove B | In place each time; dashboard matches; next plan clean | Not run | | Record whether Editor comes back alone or together with Viewer |
| U4.5 | A user without access: no `role_assignments`, then an empty list; the same account listed twice; roles on an account admin | Each fails at plan with a clear message; nothing is sent | Not run | | |
| U4.6 | A role name that doesn't exist, then an account ID that isn't in Lucidity | Readable error from Lucidity; no user created; correcting it and applying works | Not run | | |
| U4.7 | In the dashboard: change the role on A, then remove all access; `plan` after each | The plan shows it, in place; apply restores the configuration | Not run | | |
| U4.8 | A user built with the loop over `lucidity_tenants` (every ACTIVE account); onboard or deboard an account, then `plan` | The account is added or removed in place | Not run | | |
| U4.9 | Change `name` in the configuration, then in the dashboard if it allows that | Plan warns with Lucidity's name and shows no change; other changes still apply | Not run | | |
| U4.10 | `is_account_admin = true` on an existing user; then back to `false`; then make another user an admin in the dashboard | First: in place, dashboard shows admin, next plan clean. Second and third: fail at plan, saying how to go on | Not run | | Can't be undone: use throwaway users |
| U4.11 | Invite an email that is already a user (different case) | "User already exists" with the import command; no invitation sent | Not run | | |
| U4.12 | Deactivate a user in the dashboard, then `plan`; then change its role | First: a warning, no change planned. Second: fails at plan, "deactivated" | Not run | | Record whether Lucidity still returns the user's roles |
| U4.13 | Change `email` | Plan warns that the old user will be permanently deleted; one apply deletes it and invites the new email | Not run | | Irreversible for the old email |
| U4.14 | Remove a user's block, then `terraform destroy` for the rest | Plan warns for each user; deactivated, then deleted; gone from the dashboard and `lucidity_users` | Not run | | Irreversible for those emails |
| U4.15 | Invite a deleted user's email again | "Email can't be invited" error | Not run | | Needs U4.14 first |
| U4.16 | As a non-admin user, and as a service account: invite; as an admin: change your own user | Readable 403s explaining that another account admin's token is needed | Not run | | |
| U4.17 | Import by user ID, and by email | Both work; next plan clean | Not run | | |
