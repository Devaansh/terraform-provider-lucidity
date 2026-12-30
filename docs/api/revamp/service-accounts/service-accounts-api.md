<!-- Source: Confluence "Public Service Account APIs", https://lucidity.atlassian.net/wiki/x/QoDgeg (version 3, 2026-10-13). Exported as-is on 2026-12-28. -->

## What are service accounts?

A service account is a non-human identity that belongs to your account. Scripts, CI pipelines and integrations use it to call Lucidity APIs instead of logging in as a person.

Each service account has:

- **Roles per tenant**, for example Viewer on one tenant and Editor on another
- **Credentials** (a client ID and secret) that it exchanges for a short-lived access token

## Why are we introducing them?

- **Automation without personal logins.** Pipelines no longer depend on an employee's account, which breaks when that person leaves or changes their password.
- **Least privilege.** Each automation gets only the roles it needs, on only the tenants it needs.
- **Easy to switch off.** You can disable a service account or revoke one credential without affecting any person.
- **Audit trail.** Every service account records which admin created it.

---

## Basics

|  |  |
| --- | --- |
| Base URL | `https://api.lucidity.dev` |
| Path | `/v1/service-accounts` |
| Auth | `Authorization: Bearer <access-token>` (get one from `POST /v1/oauth2/token`) |
| Who can manage | Account admins only. Service accounts can read, but can't create or change anything. |
| Roles | `Viewer`, `Editor` (given by name, case-insensitive) |

### Setup flow

1. Create a service account.
2. Grant it roles per tenant.
3. Create a credential and save the secret.
4. Exchange the credential for an access token.
5. Call APIs with that token.

### Variables used in the curls

```bash
export BASE=https://api.lucidity.dev
export TOKEN=<admin access token>                # from POST /v1/oauth2/token with your refresh token
export SA_ID=<service account id>                # from the create response
export TOKEN_ID=<credential tokenId>             # from the create credential response
```

### Response format

Success:

```json
{ "success": true, "data": { … }, "requestId": "5389823846e641f9a11d57d80944655f" }
```

Error:

```json
{ "success": false, "error": { "code": "FORBIDDEN", "message": "Service accounts cannot manage service accounts" }, "requestId": "…" }
```

---

## Service accounts

| Method | Path | Who | Returns |
| --- | --- | --- | --- |
| POST | `/v1/service-accounts` | Admin | 201 |
| GET | `/v1/service-accounts` | Any | 200 |
| GET | `/v1/service-accounts/{id}` | Any | 200 |
| PATCH | `/v1/service-accounts/{id}` | Admin | 200 |
| DELETE | `/v1/service-accounts/{id}` | Admin | 200 |

### Create

Request:

```json
{
  "name": "ci-deploy-bot",
  "description": "GitHub Actions deploy pipeline"
}
```

curl:

```bash
curl -X POST "$BASE/v1/service-accounts" \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{ "name": "ci-deploy-bot", "description": "GitHub Actions deploy pipeline" }'
```

Response `201`:

```json
{
  "success": true,
  "data": {
    "id": "3f1c9e2a-8b4d-4c1e-9a7f-2d5e6b8c0a11",
    "accountId": 42,
    "name": "ci-deploy-bot",
    "description": "GitHub Actions deploy pipeline",
    "enabled": true,
    "createdAt": "2026-10-06T10:42:17Z",
    "updatedAt": "2026-10-06T10:42:17Z"
  },
  "requestId": "…"
}
```

- `name` is required and must be unique in the account, ignoring case. Names of deleted service accounts can't be reused.
- New service accounts start enabled. The creator is taken from your token.

### List

curl:

```bash
curl "$BASE/v1/service-accounts" \
  -H "Authorization: Bearer $TOKEN"
```

Response `200`: `data` is a list of service accounts, in the same format as Create.

### Get one

curl:

```bash
curl "$BASE/v1/service-accounts/$SA_ID" \
  -H "Authorization: Bearer $TOKEN"
```

Response `200`: `data` is one service account, in the same format as Create.

### Update

Request (send only the fields you want to change):

```json
{
  "description": "Prod deploys only",
  "enabled": false
}
```

curl:

```bash
curl -X PATCH "$BASE/v1/service-accounts/$SA_ID" \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{ "description": "Prod deploys only", "enabled": false }'
```

Response `200`: the updated service account.

- You can change `name`, `description` and `enabled`.
- `enabled: false` stops new access tokens without deleting the service account.

### Delete

curl:

```bash
curl -X DELETE "$BASE/v1/service-accounts/$SA_ID" \
  -H "Authorization: Bearer $TOKEN"
```

Response `200`:

```json
{ "success": true, "data": true, "requestId": "…" }
```

- This can't be undone. Its credentials stop working. To pause a service account instead, disable it.

---

## Permissions

| Method | Path | Who | Returns |
| --- | --- | --- | --- |
| GET | `/v1/service-accounts/{id}/permissions` | Any | 200 |
| PUT | `/v1/service-accounts/{id}/permissions` | Admin | 200 |

### Get permissions

curl:

```bash
curl "$BASE/v1/service-accounts/$SA_ID/permissions" \
  -H "Authorization: Bearer $TOKEN"
```

Response `200`:

```json
{
  "success": true,
  "data": {
    "serviceAccountId": "3f1c9e2a-8b4d-4c1e-9a7f-2d5e6b8c0a11",
    "accountId": 42,
    "tenantRoleMap": { "lucidity-e2e": ["Viewer"], "lucidity-perf": ["Viewer", "Editor"] },
    "enabled": true
  },
  "requestId": "…"
}
```

### Replace permissions

Request:

```json
{
  "tenantRoleMap": {
    "lucidity-e2e": ["Viewer"],
    "lucidity-perf": ["Viewer", "Editor"]
  },
  "enabled": true
}
```

curl:

```bash
curl -X PUT "$BASE/v1/service-accounts/$SA_ID/permissions" \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{ "tenantRoleMap": { "lucidity-e2e": ["Viewer"], "lucidity-perf": ["Viewer", "Editor"] }, "enabled": true }'
```

Response `200`: the permissions, in the same format as Get permissions.

- Keys are tenant IDs from your account. Values are role names.
- This replaces the whole map. A tenant you leave out loses access.
- Each tenant needs at least one role.

---

## Credentials

| Method | Path | Who | Returns |
| --- | --- | --- | --- |
| POST | `/v1/service-accounts/{id}/tokens` | Admin | 201 |
| GET | `/v1/service-accounts/{id}/tokens` | Any | 200 |
| DELETE | `/v1/service-accounts/{id}/tokens/{tokenId}` | Admin | 200 |

### Create credential

Request:

```json
{
  "name": "ci-deploy-bot-key",
  "expiresAt": "2027-01-04T00:00:00Z"
}
```

curl:

```bash
curl -X POST "$BASE/v1/service-accounts/$SA_ID/tokens" \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{ "name": "ci-deploy-bot-key", "expiresAt": "2027-01-04T00:00:00Z" }'
```

Response `201`:

```json
{
  "success": true,
  "data": {
    "tokenId": "896f7115d11b425583189b0cb0f19ee1",
    "name": "ci-deploy-bot-key",
    "clientId": "896f7115d11b425583189b0cb0f19ee1",
    "clientSecret": "Wsz…",
    "active": true,
    "expiresAt": "2027-01-04T00:00:00Z",
    "createdAt": "2026-10-06T10:45:30Z",
    "lastUsedAt": null
  },
  "requestId": "…"
}
```

- `name` is required.
- `expiresAt` is optional and defaults to 90 days from now. It must be in the future.
- **Save `clientSecret` straight away.** It isn't shown again.

### List credentials

curl:

```bash
curl "$BASE/v1/service-accounts/$SA_ID/tokens" \
  -H "Authorization: Bearer $TOKEN"
```

Response `200`: `data` is a list of credentials, in the same format as Create credential, with `clientSecret` always `null`.

### Revoke credential

curl:

```bash
curl -X DELETE "$BASE/v1/service-accounts/$SA_ID/tokens/$TOKEN_ID" \
  -H "Authorization: Bearer $TOKEN"
```

Response `200`:

```json
{ "success": true, "data": true, "requestId": "…" }
```

---

## Get an access token

Users and service accounts get tokens from the same endpoint. Send either client credentials or a refresh token, never both. No bearer token is needed to call it.

### As a service account

Request:

```json
{
  "clientId": "<clientId>",
  "clientSecret": "<clientSecret>"
}
```

curl:

```bash
curl -X POST "$BASE/v1/oauth2/token" \
  -H "Content-Type: application/json" \
  -d '{ "clientId": "<clientId>", "clientSecret": "<clientSecret>" }'
```

### As a user

Request:

```json
{
  "refreshToken": "<accessKey>.<secretKey>"
}
```

curl:

```bash
curl -X POST "$BASE/v1/oauth2/token" \
  -H "Content-Type: application/json" \
  -d '{ "refreshToken": "<accessKey>.<secretKey>" }'
```

Response `200` (both cases):

```json
{ "success": true, "data": { "accessToken": "eyJ…" }, "requestId": "…" }
```

- The token lasts 15 minutes and there is no refresh token. Send the same request again when it expires.

### Call an API with the token

```bash
curl "$BASE/v1/service-accounts" \
  -H "Authorization: Bearer <accessToken>" \
  -H "X-tenant: <tenantId>"
```

---

## Error codes

| Status | Code | When |
| --- | --- | --- |
| 400 | `VALIDATION_ERROR` | A required field is missing, e.g. a blank `name`. On `/v1/oauth2/token`: no credentials sent, `clientId` without `clientSecret`, or both a refresh token and client credentials sent |
| 400 | `INVALID_REQUEST` | Unknown role (`"Unknown role 'X'. Valid roles: Viewer, Editor"`), a tenant not in your account, a tenant with no roles, or badly formatted credentials on `/v1/oauth2/token` |
| 401 | `UNAUTHORIZED` | On `/v1/oauth2/token`: wrong ID or secret, revoked or expired credential, or the service account is disabled or deleted |
| 401 | — | On any other endpoint: missing or expired access token |
| 403 | `FORBIDDEN` | A service-account token on an admin-only endpoint, or a user who isn't an admin |
| 404 | `NOT_FOUND` | Service account or credential not found in your account, or already deleted |
| 500 | `INTERNAL_ERROR` | Server error. Share the `requestId` when reporting it. |

Requests and responses documented here: https://claude.ai/artifact/289v3tTuJT1U2wmufUhXAi
