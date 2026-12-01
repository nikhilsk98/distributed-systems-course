package cluster

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"hw10/kv/internal/store"
	"hw10/kv/internal/version"
)

// fakePeer is an httptest server that acks replication after delay and
// answers /internal/read with a fixed entry.
func fakePeer(t *testing.T, delay time.Duration, entry *store.Entry, hits *atomic.Int64) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(delay)
		if hits != nil {
			hits.Add(1)
		}
		switch r.URL.Path {
		case "/internal/replicate":
			w.WriteHeader(http.StatusOK)
		case "/internal/read":
			rr := ReadResp{}
			if entry != nil {
				rr = ReadResp{Found: true, Entry: *entry}
			}
			json.NewEncoder(w).Encode(rr)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// deadPeer points at a closed server so every call fails immediately.
func deadPeer(t *testing.T) Peer {
	srv := httptest.NewServer(http.NotFoundHandler())
	u := srv.URL
	srv.Close()
	return Peer{ID: "dead", URL: u}
}

func entry(c int64, v string) store.Entry {
	return store.Entry{Value: v, Version: version.Version{Counter: c, Node: "n1"}}
}

func TestParsePeers(t *testing.T) {
	ps, err := ParsePeers("n2=http://a:1, n3=http://b:2/")
	if err != nil || len(ps) != 2 || ps[1].URL != "http://b:2" {
		t.Fatalf("got %v %v", ps, err)
	}
	if _, err := ParsePeers("junk"); err == nil {
		t.Fatal("expected error")
	}
}

func TestReplicateW1ReturnsImmediately(t *testing.T) {
	var hits atomic.Int64
	p := fakePeer(t, 50*time.Millisecond, nil, &hits)
	c := NewClient(time.Second, 10*time.Millisecond)
	start := time.Now()
	if err := <-c.Replicate("k", entry(1, "a"), []Peer{{"n2", p.URL}, {"n3", p.URL}}, 1, nil); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 20*time.Millisecond {
		t.Fatalf("W=1 should not wait for peers, took %v", d)
	}
	// Background loop still reaches both peers.
	time.Sleep(200 * time.Millisecond)
	if hits.Load() != 2 {
		t.Fatalf("background replication reached %d peers, want 2", hits.Load())
	}
}

func TestReplicateWaitsForW(t *testing.T) {
	p := fakePeer(t, 30*time.Millisecond, nil, nil)
	c := NewClient(time.Second, 20*time.Millisecond)
	peers := []Peer{{"n2", p.URL}, {"n3", p.URL}, {"n4", p.URL}, {"n5", p.URL}}
	start := time.Now()
	// W=3: two peer acks, one coordinator sleep between them: 30+20+30 = 80ms.
	if err := <-c.Replicate("k", entry(1, "a"), peers, 3, nil); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d < 75*time.Millisecond || d > 150*time.Millisecond {
		t.Fatalf("W=3 took %v, want ~80ms", d)
	}
}

func TestReplicateNoQuorumWithDeadPeers(t *testing.T) {
	ok := fakePeer(t, 0, nil, nil)
	c := NewClient(200*time.Millisecond, 0)
	peers := []Peer{{"n2", ok.URL}, deadPeer(t), deadPeer(t), deadPeer(t)}
	if err := <-c.Replicate("k", entry(1, "a"), peers, 3, nil); err != ErrNoQuorum {
		t.Fatalf("got %v, want ErrNoQuorum", err)
	}
	// W=2 is still reachable with one live peer.
	if err := <-c.Replicate("k", entry(1, "a"), peers, 2, nil); err != nil {
		t.Fatalf("W=2 with one live peer: %v", err)
	}
}

func TestReplicateSlowPeerTimesOut(t *testing.T) {
	slow := fakePeer(t, 300*time.Millisecond, nil, nil)
	c := NewClient(50*time.Millisecond, 0) // per-call timeout shorter than the peer
	if err := <-c.Replicate("k", entry(1, "a"), []Peer{{"n2", slow.URL}}, 2, nil); err != ErrNoQuorum {
		t.Fatalf("got %v, want ErrNoQuorum", err)
	}
}

func TestReadQuorumReturnsHighestVersion(t *testing.T) {
	old, newer := entry(2, "old"), entry(5, "new")
	p1 := fakePeer(t, 0, &old, nil)
	p2 := fakePeer(t, 0, &newer, nil)
	p3 := fakePeer(t, 0, nil, nil) // peer that has never seen the key
	c := NewClient(time.Second, 0)
	local := entry(3, "local")
	got, found, err := c.ReadQuorum("k", local, true, []Peer{{"a", p1.URL}, {"b", p2.URL}, {"c", p3.URL}}, 4)
	if err != nil || !found || got.Value != "new" {
		t.Fatalf("got %+v found=%v err=%v", got, found, err)
	}
	// Key missing locally but present on a peer.
	got, found, _ = c.ReadQuorum("k", store.Entry{}, false, []Peer{{"a", p1.URL}}, 2)
	if !found || got.Value != "old" {
		t.Fatalf("missing locally: got %+v found=%v", got, found)
	}
}

func TestReadQuorumFailsWhenPeerDown(t *testing.T) {
	e := entry(1, "x")
	p := fakePeer(t, 0, &e, nil)
	c := NewClient(100*time.Millisecond, 0)
	if _, _, err := c.ReadQuorum("k", e, true, []Peer{{"a", p.URL}, deadPeer(t)}, 3); err != ErrNoQuorum {
		t.Fatalf("got %v, want ErrNoQuorum", err)
	}
}

func TestReadQuorumIsParallel(t *testing.T) {
	e := entry(1, "x")
	p := fakePeer(t, 50*time.Millisecond, &e, nil)
	c := NewClient(time.Second, 0)
	peers := []Peer{{"a", p.URL}, {"b", p.URL}, {"c", p.URL}, {"d", p.URL}}
	start := time.Now()
	c.ReadQuorum("k", e, true, peers, 5)
	if d := time.Since(start); d > 120*time.Millisecond {
		t.Fatalf("4 parallel 50ms reads took %v; looks sequential", d)
	}
}
