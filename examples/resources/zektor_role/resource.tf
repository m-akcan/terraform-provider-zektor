resource "zektor_role" "app" {
  database_id = zektor_database.orders.id
  name        = "app"
  attributes  = ["pg_read_all_data", "pg_write_all_data"]
}

resource "zektor_role" "reporting" {
  database_id = zektor_database.orders.id
  name        = "reporting"
  attributes  = ["pg_read_all_data"]
}

output "database_url" {
  value     = zektor_role.app.connection_string
  sensitive = true
}
