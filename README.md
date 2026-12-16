# Terraform Provider for Zektor.io

Manage [Zektor.io](https://zektor.io) managed PostgreSQL and MariaDB with Terraform: databases, the roles you connect
as, and the addresses allowed to connect. The plan decides the engine: `AKPG-*` plans run PostgreSQL, `AKMD-*` plans
MariaDB.

```terraform
terraform {
  required_providers {
    zektor = { source = "m-akcan/zektor" }
  }
}

provider "zektor" {} # reads ZEKTOR_TOKEN

resource "zektor_database" "orders" {
  name    = "orders"
  plan    = "AKPG-10"
  region  = "fsn1"
  version = "18"
}

resource "zektor_role" "app" {
  database_id = zektor_database.orders.id
  name        = "app"
  attributes  = ["pg_read_all_data", "pg_write_all_data"]
}

output "database_url" {
  value     = zektor_role.app.connection_string
  sensitive = true
}
```

Create a token under **Settings → Access tokens** in the dashboard. Full documentation is in [docs/](docs/index.md)
and on the Terraform Registry.

## Development

Needs Go and Terraform.

```shell
go test ./...            # unit tests and the full lifecycle against a fake API
TF_ACC=1 ZEKTOR_ACC_MARIADB=1 go test ./internal/provider -run TestAcc   # against the real API: billed
go generate ./...        # regenerate docs/ after changing a schema or an example
go install .             # build into $GOPATH/bin
```

To try a local build against the real API, point Terraform at it with a `dev_overrides` block in `~/.terraformrc`:

```hcl
provider_installation {
  dev_overrides {
    "m-akcan/zektor" = "/Users/you/go/bin"
  }
  direct {}
}
```

## Releasing

Push a tag like `v0.1.0`. The Release workflow builds every platform with GoReleaser and signs the checksums with the
GPG key in the `GPG_PRIVATE_KEY` secret (made once by `scripts/release-key-setup.sh`); the Terraform Registry picks the
release up from there.
