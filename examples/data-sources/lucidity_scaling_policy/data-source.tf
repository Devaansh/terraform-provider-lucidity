# The Default policy (id "0") applies to every managed instance without
# another policy; attached_instances lists them (running instances only).
data "lucidity_scaling_policy" "default" {
  id = "0"
}

# Move every AWS instance still on the Default policy to a custom one.
resource "lucidity_scaling_policy_attachment" "from_default" {
  for_each = {
    for i in data.lucidity_scaling_policy.default.attached_instances : i.instance_id => i
    if i.cloud_provider == "AWS"
  }

  policy_id = lucidity_scaling_policy.db.id
  instance_identifier = {
    cloud_provider            = each.value.cloud_provider
    cloud_provider_account_id = each.value.cloud_provider_account_id
    instance_id               = each.value.instance_id
  }
}
