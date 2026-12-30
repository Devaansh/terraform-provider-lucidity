# By user ID (the user_id from the lucidity_users data source)...
terraform import lucidity_user.jane 174d829a-e7ec-11f1-90cb-fe5fdbfbd2c9

# ...or by email.
terraform import lucidity_user.jane jane@acme.com
