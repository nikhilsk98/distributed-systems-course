# One table, one item per cart, partition key only.
# On-demand billing: we pay per request and nothing while idle.
# No streams, no PITR, no global tables. One GSI for customer history.
resource "aws_dynamodb_table" "carts" {
  name         = "${var.name}-shopping-carts"
  billing_mode = "PAY_PER_REQUEST"
  hash_key     = "shopping_cart_id"

  attribute {
    name = "shopping_cart_id"
    type = "N"
  }

  attribute {
    name = "customer_id"
    type = "N"
  }

  attribute {
    name = "created_at"
    type = "S"
  }

  # GET /customers/{id}/shopping-carts. KEYS_ONLY keeps the index small:
  # each entry is customer_id + created_at + shopping_cart_id, so a cart
  # write costs one extra small index write and the items map is never
  # copied. On-demand GSIs have no capacity to set.
  global_secondary_index {
    name            = "customer_created_idx"
    projection_type = "KEYS_ONLY"

    key_schema {
      attribute_name = "customer_id"
      key_type       = "HASH"
    }
    key_schema {
      attribute_name = "created_at"
      key_type       = "RANGE"
    }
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
