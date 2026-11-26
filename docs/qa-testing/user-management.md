# Live QA test log — User management

**Section:** User management (v0.2.0): the `lucidity_users` and
`lucidity_roles` data sources, and service accounts
(`lucidity_service_account`, `lucidity_service_account_credential`, the
`lucidity_service_accounts` data source), and the `lucidity_user` resource
(User Lifecycle API, `/v1/users/{userId}`). Using a service account's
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
- **A deleted user's email can never be invited again.** Use throwaway
  addresses with a per-run suffix (e.g. plus-addressing,
  `name+tf-t1-viewer@company.com`), and a real mailbox for at least one, to
  see the invitation arrive.

**Execution order:** data sources (U1) → users (U4) → service accounts (U2)
→ credentials (U3) → the authentication cases that use them → deletes last
(U4.12, U2.11, U3.6).

## U1. Users and roles data sources

| ID | Test case | Expected result | Status | Date | Notes / evidence |
|---|---|---|---|---|---|
| U1.1 | `lucidity_users` with no filters | Every user, including removed ones as `DISABLED`; names, emails, `is_account_admin` and role assignments match the dashboard | Not run | | |
| U1.2 | Filter by `status = "ACTIVE"`, by part of an `email` (mixed case), and by `role` | Only matching users; the email filter ignores case | Not run | | |
| U1.3 | A filter that matches nobody | Empty list, no error | Not run | | |
| U1.4 | More users than one page (if the account has them) | All pages returned | Not run | | Skip if the account is small |
| U1.5 | `lucidity_roles` | Every role, with its permissions and `new_user_default`, matching the dashboard | Not run | | |
| U1.6 | U1.1 and U1.5 as a service account, with and without `tenant_id` | Same results as the admin, or a readable 403; record which | Not run | | Answers open question 6.7 #11 in part |

## U2. Service account

| ID | Test case | Expected result | Status | Date | Notes / evidence |
|---|---|---|---|---|---|
| U2.1 | Create with a description and `permissions` keyed by tenant A's ID (Viewer, Editor) | Created; dashboard shows the roles on tenant A; `id` and `created_at` set | Not run | | |
| U2.2 | `plan` right after U2.1 | "No changes" | Not run | | |
| U2.3 | Change the roles (e.g. Viewer only) | In place; dashboard matches; next plan clean | Not run | | |
| U2.4 | Remove `permissions` entirely | In place; the role mapping is switched off; next plan clean | Not run | | |
| U2.5 | `enabled = false`, then back to `true` | In place both ways; while disabled, the credential can't get a token (R5.11) | Not run | | |
| U2.6 | Rename, and change the description | In place | Not run | | |
| U2.7 | Create or rename to a name already in use (different case) | Clear "name already in use" error with the existing ID and the import command; nothing created | Not run | | |
| U2.8 | A `permissions` key that isn't a tenant ID (e.g. the AWS account ID alone) or an unknown role name | Readable error from Lucidity; record it | Not run | | |
| U2.9 | Change roles in the dashboard, then `plan` | Plan shows them changing back, in place | Not run | | |
| U2.10 | Create as a non-admin user, and as a service account | Readable 403 that says only account admins can manage service accounts | Not run | | |
| U2.11 | Destroy a service account | Deleted in Lucidity; its credentials stop working; creating the same name again fails | Not run | | Irreversible for that name |
| U2.12 | Import by ID | Next plan clean (or shows only `description` if it differs) | Not run | | |
| U2.13 | `lucidity_service_accounts` | Lists every service account, matching the dashboard | Not run | | |

## U3. Service account credential

| ID | Test case | Expected result | Status | Date | Notes / evidence |
|---|---|---|---|---|---|
| U3.1 | Create a credential with no `expires_at` | `client_id` and `client_secret` set; `expires_at` 90 days out; the pair authenticates (R5.4) | Not run | | |
| U3.2 | Create with `expires_at` in the past | Fails on apply with "expires_at is in the past", before the create call (plan only checks the format) | Not run | | |
| U3.3 | Create on a disabled service account | Clear "service account is disabled" error, no API create call | Not run | | |
| U3.4 | Revoke the credential in the dashboard, then `plan` | Warning that it's no longer usable; plan creates a new one with a new secret | Not run | | |
| U3.5 | Import `<service_account_id>/<token_id>` | Imported with the "client secret not imported" warning; `client_secret` empty | Not run | | |
| U3.6 | Destroy the credential | Revoked in Lucidity; the pair no longer authenticates | Not run | | |

## U4. User

| ID | Test case | Expected result | Status | Date | Notes / evidence |
|---|---|---|---|---|---|
| U4.1 | Invite with `roles = ["Viewer"]` (every cloud account) | Created; invitation email arrives; dashboard shows Viewer on every cloud account; `id` is a UUID | Not run | | |
| U4.2 | `plan` right after U4.1 | "No changes" (per-account answer matches `roles`) | Not run | | |
| U4.3 | Invite with `role_assignments` (Viewer on tenant A only), role names in lower case | Created with those roles; next plan clean (case ignored) | Not run | | |
| U4.4 | Invite with no roles and no `name` | Created with no roles; `name` is whatever Lucidity records; next plan clean | Not run | | Tells us whether `name` is required by the API |
| U4.5 | Change roles both ways: `roles` → `role_assignments` and back; then remove both | In place, one `PATCH` each; removing both sends `roleAssignments: []`; record what the API does with it | Not run | | Empty list behaviour isn't documented |
| U4.6 | Change roles in the dashboard (one cloud account only), then `plan` | Plan shows the real assignments changing back to `roles`; apply fixes it | Not run | | |
| U4.7 | Onboard a new tenant after U4.1, then `plan` | Record whether top-level roles cover the new cloud account, and whether the plan stays clean | Not run | | Engineering question 6.6 #3 |
| U4.8 | Change `name`; set `is_account_admin` true → false | Both fail at plan with a clear message; nothing changes | Not run | | |
| U4.9 | `is_account_admin = true` on an existing user | In place (`PATCH {"isAccountAdmin": true}`); dashboard shows admin; next plan clean | Not run | | Can't be undone: use a throwaway user |
| U4.10 | Invite an email that is already a user; then a deleted user's email | First: "already exists" with the import command, no POST. Second: the "can't be invited again" error | Not run | | Second needs U4.12 first |
| U4.11 | Deactivate a user in the dashboard, then `plan` and change its roles | Warning, `status = INACTIVE`; the role change fails with "deactivated" | Not run | | |
| U4.12 | Destroy a user | Deactivated then deleted; gone from the dashboard and `lucidity_users` | Not run | | Irreversible for that email |
| U4.13 | Import by user ID and by email | Both work; roles land in `role_assignments` with the import warning | Not run | | |
| U4.14 | As a non-admin user, and as a service account: invite; as an admin: change your own user | Readable 403s explaining an account admin's token (and not your own user) is needed | Not run | | |
