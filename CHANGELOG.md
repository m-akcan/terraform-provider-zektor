## Unreleased

- `zektor_database`: `deletion_protection`. While it is on, deleting the database is refused, `terraform destroy` included.

## 0.1.0 (unreleased)

First release.

- `zektor_database`: create, rename, change plan, grow storage, automatic growth, import. Never replaced: a change to
  `region`, `version` or `high_availability` is an error.
- `zektor_role`: login roles with predefined-role attributes or superuser; the password and connection string are
  sensitive attributes.
- `zektor_ip_rule`: database-wide or per-role address rules.
- `zektor_plans` and `zektor_regions` data sources.
