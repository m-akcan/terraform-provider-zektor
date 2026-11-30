# Only the office can connect.
resource "zektor_ip_rule" "office" {
  database_id = zektor_database.orders.id
  cidr        = "203.0.113.0/24"
  description = "office"
}

# The app role may also connect from the app servers.
resource "zektor_ip_rule" "app_servers" {
  database_id = zektor_database.orders.id
  role_id     = zektor_role.app.id
  cidr        = "198.51.100.17"
  description = "app servers"
}
