# Onboarding is a scheduled job: it starts about six minutes after apply and
# can take minutes to days. Apply returns once it's scheduled; later plans
# show progress (status, mount_point_status) and any failure.
#
# There is no API to offboard or cancel: destroy only removes this resource
# from Terraform state. Mount points can be added later, not removed.
resource "lucidity_instance_onboarding" "orders_db" {
  instance_identifier = {
    cloud_provider            = "AWS"
    cloud_provider_account_id = "123456789012"
    instance_id               = "i-0abc123def4567890"
  }

  # Exactly as the instance reports them (see the lucidity_instance data source).
  mount_points = ["/data", "/logs"]

  depends_on = [lucidity_tenant.prod]
}

# A VM created in the same configuration: wait for its Lucidity agent to
# report the mount points, then wait for the onboarding to finish.
resource "lucidity_instance_onboarding" "new_vm" {
  instance_identifier = {
    cloud_provider            = "AZURE"
    cloud_provider_account_id = "1b2c3d4e-0000-1111-2222-333344445555"
    resource_group            = "prod-rg"
    instance_id               = "sql-vm-01"
  }

  mount_points        = ["D", "F"]
  wait_for_ready      = true
  wait_for_completion = true

  timeouts {
    create = "3h"
  }
}
