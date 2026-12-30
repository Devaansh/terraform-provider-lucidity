# Managing users needs an account admin's refresh token.

# A role on each cloud account the user should see.
resource "lucidity_user" "jane" {
  email = "jane@acme.com"
  name  = "Jane Doe"

  role_assignments = [
    { cloud_provider_account_id = "123456789012", role = "Viewer" },
    { cloud_provider_account_id = "210987654321", role = "Editor" },
  ]
}

# The same role on every active cloud account. A cloud account onboarded
# later is added on the next apply.
data "lucidity_tenants" "all" {}

resource "lucidity_user" "auditor" {
  email = "auditor@acme.com"
  name  = "Acme Auditor"

  role_assignments = [
    for t in data.lucidity_tenants.all.tenants :
    { cloud_provider_account_id = t.cloud_provider_account_id, role = "Viewer" }
    if t.status == "ACTIVE"
  ]
}

# An account admin: every permission on every cloud account. The API can't
# revoke admin.
resource "lucidity_user" "admin" {
  email            = "admin@acme.com"
  name             = "Acme Admin"
  is_account_admin = true
}
