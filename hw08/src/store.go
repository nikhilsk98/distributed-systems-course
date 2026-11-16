package main

import (
	"context"
	"errors"
	"time"
)

// Item is one product line inside a cart.
type Item struct {
	ProductID int32 `json:"product_id"`
	Quantity  int32 `json:"quantity"`
}

// Cart is the shape every backend returns, so the JSON the client sees is
// identical no matter which database is behind the service.
type Cart struct {
	ShoppingCartID int32     `json:"shopping_cart_id"`
	CustomerID     int32     `json:"customer_id"`
	Items          []Item    `json:"items"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// CartSummary is one row of a customer's cart history. It only carries
// what the DynamoDB GSI projects (keys only), so both backends return the
// same shape without fetching every cart's items.
type CartSummary struct {
	ShoppingCartID int32     `json:"shopping_cart_id"`
	CustomerID     int32     `json:"customer_id"`
	CreatedAt      time.Time `json:"created_at"`
}

// ReadOptions lets a caller ask for a strongly consistent read.
// Only DynamoDB cares; MySQL and memory are always read-your-writes.
type ReadOptions struct {
	Consistent bool
}

var (
	// ErrNotFound maps to HTTP 404.
	ErrNotFound = errors.New("not found")
	// ErrUnavailable maps to HTTP 503: the database can't be reached,
	// is still starting up, or kept throttling us after retries.
	ErrUnavailable = errors.New("database unavailable")
)

// Store is implemented by the memory, MySQL and DynamoDB backends.
type Store interface {
	Name() string
	CreateCart(ctx context.Context, customerID int32) (Cart, error)
	GetCart(ctx context.Context, cartID int32, opts ReadOptions) (Cart, error)
	// AddItem adds quantity to the product line, creating it if needed.
	AddItem(ctx context.Context, cartID, productID, quantity int32) error
	// ListCustomerCarts returns a customer's carts, newest first.
	ListCustomerCarts(ctx context.Context, customerID int32, limit int) ([]CartSummary, error)
	Ping(ctx context.Context) error
	Close() error
}
