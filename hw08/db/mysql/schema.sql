-- Shopping cart schema (MySQL 8.0, InnoDB).
-- Applied automatically by the service on startup. Every statement is
-- idempotent (IF NOT EXISTS) so restarts and multiple tasks are safe.

-- One row per cart. cart_id is a signed INT AUTO_INCREMENT because the
-- API's shopping_cart_id is an int32 (max 2,147,483,647).
-- There is no customers table: customer_id comes from an identity service
-- we don't own, and the API never reads customer fields.
CREATE TABLE IF NOT EXISTS carts (
    cart_id      INT          NOT NULL AUTO_INCREMENT,
    customer_id  INT          NOT NULL,
    created_at   DATETIME(6)  NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at   DATETIME(6)  NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (cart_id),
    -- Customer history: "all carts for customer X, newest first".
    -- created_at in the index means the ORDER BY doesn't need a filesort.
    KEY idx_carts_customer_created (customer_id, created_at),
    CONSTRAINT chk_carts_customer CHECK (customer_id > 0)
) ENGINE = InnoDB;

-- One row per (cart, product). The composite primary key is the
-- UNIQUE(cart_id, product_id) constraint, which is what turns "add item"
-- into an upsert. Because InnoDB clusters rows by primary key, all items
-- of a cart sit next to each other on disk, so "items by cart" is a single
-- range scan on the clustered index and also serves the foreign key.
CREATE TABLE IF NOT EXISTS cart_items (
    cart_id     INT          NOT NULL,
    product_id  INT          NOT NULL,
    quantity    INT          NOT NULL,
    added_at    DATETIME(6)  NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    updated_at  DATETIME(6)  NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
    PRIMARY KEY (cart_id, product_id),
    CONSTRAINT fk_cart_items_cart FOREIGN KEY (cart_id)
        REFERENCES carts (cart_id) ON DELETE CASCADE,
    CONSTRAINT chk_cart_items_qty CHECK (quantity > 0),
    CONSTRAINT chk_cart_items_product CHECK (product_id > 0)
) ENGINE = InnoDB;
