// Package store is the in-memory key/value map each node keeps.
package store

import (
	"sync"

	"hw10/kv/internal/version"
)

// Entry is a value plus the version that wrote it.
type Entry struct {
	Value   string          `json:"value"`
	Version version.Version `json:"version"`
}

// Store is a map guarded by a RWMutex. Updates are applied only when they
// carry a newer version, so replication messages may arrive late or out of
// order without ever rolling a key backwards.
type Store struct {
	mu   sync.RWMutex
	data map[string]Entry
}

func New() *Store { return &Store{data: make(map[string]Entry)} }

// Get returns the local entry for key.
func (s *Store) Get(key string) (Entry, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.data[key]
	return e, ok
}

// Apply stores e if it is newer than what we have. Returns true if applied.
func (s *Store) Apply(key string, e Entry) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.data[key]
	if ok && !e.Version.Newer(cur.Version) {
		return false
	}
	s.data[key] = e
	return true
}

// WriteNew assigns the next version for key (local counter + 1, stamped with
// nodeID) and stores the value, all under one lock. Holding the lock across
// "read counter, bump, write" is what makes the leader's per-key versions
// strictly increasing even with many concurrent writers.
func (s *Store) WriteNew(key, value, nodeID string) Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := s.data[key]
	e := Entry{Value: value, Version: version.Version{Counter: cur.Version.Counter + 1, Node: nodeID}}
	s.data[key] = e
	return e
}

// Reset drops every key.
func (s *Store) Reset() {
	s.mu.Lock()
	s.data = make(map[string]Entry)
	s.mu.Unlock()
}

// Len is the number of keys (used by /health).
func (s *Store) Len() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.data)
}
