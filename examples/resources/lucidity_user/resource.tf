# Managing users needs an account admin's refresh token.

# Viewer on every cloud account.
resource "lucidity_user" "jane" {
  email = "jane@acme.com"
  name  = "Jane Doe"
  roles = ["Viewer"]

  # Removing a user is permanent: Lucidity deactivates and deletes it, and
  # the same email can never be invited again.
  lifecycle {
    prevent_destroy = true
  }
}

# Different roles per cloud account (tenant).
resource "lucidity_user" "ops" {
  email = "ops@acme.com"
  name  = "Ops Team"

  role_assignments = [
    {
      cloud_provider_account_id = lucidity_tenant.prod.cloud_entity_information.cloud_provider_account_id
      roles                     = ["Viewer"]
    },
    {
      cloud_provider_account_id = lucidity_tenant.dev.cloud_entity_information.cloud_provider_account_id
      roles                     = ["Viewer", "Editor"]
    },
  ]

  lifecycle {
    prevent_destroy = true
  }
}

# An account admin: every permission on every cloud account. Admin can't be
# revoked through the API.
resource "lucidity_user" "admin" {
  email            = "admin@acme.com"
  name             = "Account Admin"
  is_account_admin = true

  lifecycle {
    prevent_destroy = true
  }
}
