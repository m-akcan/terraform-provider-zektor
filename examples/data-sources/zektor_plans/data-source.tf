data "zektor_plans" "all" {}

# The cheapest plan with at least 2 GB of memory.
locals {
  plan = [for p in data.zektor_plans.all.plans : p.name if p.memory_mb >= 2048][0]
}
