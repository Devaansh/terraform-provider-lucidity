resource "lucidity_scaling_policy" "db" {
  name = "prod-db-volumes"

  capacity = {
    desired_utilization_percent = 80   # the only required setting
    max_disk_pool_size_gib      = 2000 # unset: no cap
    min_buffer_size_gib         = 30
    max_buffer_size_gib         = 300 # unset: Lucidity's default (250)
  }

  performance = {
    min_disk_size_gib           = 8
    max_disk_size_gib           = 64
    provisioned_iops            = 3000
    provisioned_throughput_mbps = 125
  }
}

# Only what's required: everything else is left to Lucidity.
resource "lucidity_scaling_policy" "dev" {
  name = "dev-volumes"

  capacity = {
    desired_utilization_percent = 75
  }
}
