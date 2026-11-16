package main

import (
	"context"
	"sort"
	"sync"
	"time"
)

// MemoryStore is the HW5-style in-memory backend: a map behind a RWMutex.
// Data is lost on restart and isn't shared between tasks.
type MemoryStore struct {
	mu     sync.RWMutex
	nextID int32
	carts  map[int32]*memCart
}

type memCart struct {
	customerID int32
	items      map[int32]int32
	created    time.Time
	updated    time.Time
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{carts: make(map[int32]*memCart)}
}

func (m *MemoryStore) Name() string               { return "memory" }
func (m *MemoryStore) Ping(context.Context) error { return nil }
func (m *MemoryStore) Close() error               { return nil }

func (m *MemoryStore) CreateCart(_ context.Context, customerID int32) (Cart, error) {
	now := time.Now().UTC()
	m.mu.Lock()
	m.nextID++
	id := m.nextID
	m.carts[id] = &memCart{customerID: customerID, items: map[int32]int32{}, created: now, updated: now}
	m.mu.Unlock()
	return Cart{ShoppingCartID: id, CustomerID: customerID, Items: []Item{}, CreatedAt: now, UpdatedAt: now}, nil
}

func (m *MemoryStore) GetCart(_ context.Context, id int32, _ ReadOptions) (Cart, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	c, ok := m.carts[id]
	if !ok {
		return Cart{}, ErrNotFound
	}
	out := Cart{ShoppingCartID: id, CustomerID: c.customerID, CreatedAt: c.created, UpdatedAt: c.updated}
	for pid, q := range c.items {
		out.Items = append(out.Items, Item{ProductID: pid, Quantity: q})
	}
	sort.Slice(out.Items, func(i, j int) bool { return out.Items[i].ProductID < out.Items[j].ProductID })
	return out, nil
}

func (m *MemoryStore) AddItem(_ context.Context, id, productID, qty int32) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.carts[id]
	if !ok {
		return ErrNotFound
	}
	c.items[productID] += qty
	c.updated = time.Now().UTC()
	return nil
}

// ListCustomerCarts scans every cart. Fine for a test backend; the real
// backends use an index.
func (m *MemoryStore) ListCustomerCarts(_ context.Context, customerID int32, limit int) ([]CartSummary, error) {
	m.mu.RLock()
	var out []CartSummary
	for id, c := range m.carts {
		if c.customerID == customerID {
			out = append(out, CartSummary{ShoppingCartID: id, CustomerID: customerID, CreatedAt: c.created})
		}
	}
	m.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ShoppingCartID > out[j].ShoppingCartID
		}
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}
