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

# A MariaDB database: the plan decides the engine. It connects on port 3306 to the
# database "app"; credentials come from zektor_role. Its plan can't be changed yet.
resource "zektor_database" "shop" {
  name   = "shop"
  plan   = "AKMD-10"
  region = "fsn1"
}
