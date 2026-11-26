data "lucidity_instance" "orders_db" {
  cloud_provider            = "AWS"
  cloud_provider_account_id = "123456789012"
  instance_id               = "i-0abc123def4567890"
}

# Mount points that can still be onboarded, and whether any would reboot.
output "not_onboarded" {
  value = [for mp in data.lucidity_instance.orders_db.mount_points : mp.mount_point if !mp.onboarded]
}

output "reboots" {
  value = [for mp in data.lucidity_instance.orders_db.mount_points : mp.mount_point if mp.reboot_based_onboard]
}
