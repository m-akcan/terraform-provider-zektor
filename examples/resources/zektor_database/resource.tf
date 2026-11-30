resource "zektor_database" "orders" {
  name    = "orders"
  plan    = "AKPG-10"
  region  = "fsn1"
  version = "18"

  # Optional: start with more storage than the plan includes, and let it grow.
  storage_gb         = 20
  auto_grow          = true
  auto_grow_limit_gb = 100
}

# Three copies on separate servers with automatic failover.
resource "zektor_database" "payments" {
  name              = "payments"
  plan              = "AKPG-40"
  region            = "fsn1"
  high_availability = true
}
