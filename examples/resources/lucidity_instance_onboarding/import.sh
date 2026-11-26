# An instance onboarded in the dashboard: mount_points becomes the mount
# points Lucidity reports as onboarded.
terraform import lucidity_instance_onboarding.orders_db AWS/123456789012/i-0abc123def4567890

# Azure: subscription, resource group, VM name.
terraform import lucidity_instance_onboarding.new_vm AZURE/1b2c3d4e-0000-1111-2222-333344445555/prod-rg/sql-vm-01
