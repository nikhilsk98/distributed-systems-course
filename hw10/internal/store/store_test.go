package store

import (
	"sync"
	"testing"

	"hw10/kv/internal/version"
)

func v(c int64, n string) version.Version { return version.Version{Counter: c, Node: n} }

func TestApplyIfNewer(t *testing.T) {
	s := New()
	if !s.Apply("k", Entry{"a", v(1, "n1")}) {
		t.Fatal("first apply should succeed")
	}
	if !s.Apply("k", Entry{"b", v(2, "n1")}) {
		t.Fatal("newer apply should succeed")
	}
	if s.Apply("k", Entry{"stale", v(1, "n1")}) {
		t.Fatal("older apply must be rejected")
	}
	if s.Apply("k", Entry{"dup", v(2, "n1")}) {
		t.Fatal("equal version must be rejected")
	}
	if e, _ := s.Get("k"); e.Value != "b" {
		t.Fatalf("got %q want b", e.Value)
	}
}

func TestOutOfOrderReplication(t *testing.T) {
	// Versions 1..5 delivered in a scrambled order must end at version 5.
	s := New()
	for _, c := range []int64{3, 1, 5, 2, 4} {
		s.Apply("k", Entry{Value: version.Version{Counter: c}.String(), Version: v(c, "L")})
	}
	if e, _ := s.Get("k"); e.Version.Counter != 5 {
		t.Fatalf("got version %v want 5", e.Version)
	}
}

func TestWriteNewIsMonotonicUnderConcurrency(t *testing.T) {
	s := New()
	var wg sync.WaitGroup
	seen := make(chan int64, 1000)
	for i := 0; i < 1000; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			seen <- s.WriteNew("k", "x", "L").Version.Counter
		}()
	}
	wg.Wait()
	close(seen)
	uniq := map[int64]bool{}
	for c := range seen {
		if uniq[c] {
			t.Fatalf("duplicate version %d", c)
		}
		uniq[c] = true
	}
	if e, _ := s.Get("k"); e.Version.Counter != 1000 {
		t.Fatalf("final counter %d want 1000", e.Version.Counter)
	}
}

func TestReset(t *testing.T) {
	s := New()
	s.WriteNew("a", "1", "n1")
	s.Reset()
	if _, ok := s.Get("a"); ok || s.Len() != 0 {
		t.Fatal("reset should clear")
	}
}
