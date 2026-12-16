## 0.3.0 (unreleased)

MariaDB. A plan decides the engine: `AKMD-*` plans run MariaDB 12.3, listed only to accounts MariaDB is open to.

- `zektor_database`: MariaDB plans. New computed `engine` (`postgres` or `mariadb`), known while planning. A MariaDB
  database connects on port 3306 to the database `app` (`database_name` is read per engine, no longer always
  `postgres`); `version` is its major release, such as `12.3`. Storage, automatic growth and deletion protection work
  as for PostgreSQL. Changing a MariaDB database's plan, and `high_availability = true` on a MariaDB plan, stop the
  plan with an error, as do a version change and a move to another engine's plan.
- `zektor_role`: on a MariaDB database a role is a user with all privileges on `app`; `connection_string` is a
  `mysql://…/app?ssl-mode=REQUIRED` URL and `port` is 3306. `attributes` on a MariaDB database stop the plan.
- `zektor_ip_rule`: `role_id` on a MariaDB database stops the plan; its rules apply to the whole database. For a
  database created in the same apply, `attributes` and `role_id` stop the apply, before the role or rule is created.
- `zektor_plans`: every plan has an `engine`, and the list includes MariaDB plans where the account sees them. A
  configuration that picks a plan by size alone should filter on `engine` too.

## 0.2.0

- `zektor_database`: `deletion_protection`. While it is on, deleting the database is refused, `terraform destroy` included.

## 0.1.0 (unreleased)

First release.

- `zektor_database`: create, rename, change plan, grow storage, automatic growth, import. Never replaced: a change to
  `region`, `version` or `high_availability` is an error.
- `zektor_role`: login roles with predefined-role attributes or superuser; the password and connection string are
  sensitive attributes.
- `zektor_ip_rule`: database-wide or per-role address rules.
- `zektor_plans` and `zektor_regions` data sources.
