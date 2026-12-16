data "zektor_plans" "all" {}

# The cheapest PostgreSQL plan with at least 2 GB of memory. The list has every
# engine's plans, so pick the engine too.
locals {
  plan = [for p in data.zektor_plans.all.plans : p.name if p.engine == "postgres" && p.memory_mb >= 2048][0]
}
