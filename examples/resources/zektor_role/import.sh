# <database id>/<role id>. Zektor keeps no copy of the password, so an imported
# role has no password or connection_string in the state.
terraform import zektor_role.app 42/7
