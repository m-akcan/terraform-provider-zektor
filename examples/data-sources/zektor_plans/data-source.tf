# PostgreSQL plans only. Without engine, MariaDB plans are listed too, and at the
# same price they come after the PostgreSQL ones.
data "zektor_plans" "postgres" {
  engine = "postgres"
}

# The cheapest PostgreSQL plan with at least 2 GB of memory.
locals {
  plan = [for p in data.zektor_plans.postgres.plans : p.name if p.memory_mb >= 2048][0]
}
