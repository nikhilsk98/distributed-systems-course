# One table, one item per cart, partition key only.
# On-demand billing: we pay per request and nothing while idle.
# No streams, no PITR, no GSI, no global tables.
resource "aws_dynamodb_table" "carts" {
  name         = "${var.name}-shopping-carts"
  billing_mode = "PAY_PER_REQUEST"
  hash_key     = "shopping_cart_id"

  attribute {
    name = "shopping_cart_id"
    type = "N"
  }

  # Abandoned carts expire on their own. TTL deletes are free.
  ttl {
    attribute_name = "expires_at"
    enabled        = true
  }

  point_in_time_recovery {
    enabled = false
  }
}
