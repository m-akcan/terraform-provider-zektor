data "zektor_regions" "all" {}

output "regions" {
  value = [for r in data.zektor_regions.all.regions : r.name if r.available]
}
