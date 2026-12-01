package api

// In-process cluster tests for section D of the spec. Each test starts five
// real Servers behind httptest listeners (real HTTP, real delays) and talks
// to them through the public API, so `go test ./...` checks consistency and
// the inconsistency window without docker.

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hw10/kv/internal/cluster"
)

type delays struct{ peer, coord, read time.Duration }

// specDelays are the delays from the assignment: replica 100 ms, coordinator
// 200 ms after each follower message, internal read 50 ms.
var specDelays = delays{100 * time.Millisecond, 200 * time.Millisecond, 50 * time.Millisecond}

type testCluster struct {
	nodes []*Server
	urls  []string
}

// startCluster starts n nodes. role is RoleLeader (n1 leads, the rest
// follow) or RoleLeaderless.
func startCluster(t *testing.T, role string, n, w, r, maxInflight int, d delays) *testCluster {
	t.Helper()
	tc := &testCluster{nodes: make([]*Server, n), urls: make([]string, n)}
	handlers := make([]http.Handler, n)
	var ready sync.WaitGroup
	ready.Add(1)
	for i := 0; i < n; i++ {
		i := i
		srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
			ready.Wait()
			handlers[i].ServeHTTP(rw, req)
		}))
		t.Cleanup(srv.Close)
		tc.urls[i] = srv.URL
	}
	for i := 0; i < n; i++ {
		var peers []cluster.Peer
		for j := 0; j < n; j++ {
			if j != i {
				peers = append(peers, cluster.Peer{ID: fmt.Sprintf("n%d", j+1), URL: tc.urls[j]})
			}
		}
		nodeRole := role
		if role == RoleLeader && i > 0 {
			nodeRole = RoleFollower
		}
		tc.nodes[i] = New(Config{NodeID: fmt.Sprintf("n%d", i+1), Role: nodeRole, LeaderURL: tc.urls[0],
			Peers: peers, PeerDelay: d.peer, CoordDelay: d.coord, ReadDelay: d.read,
			Timeout: 2 * time.Second, W: w, R: r, MaxInflight: maxInflight})
		handlers[i] = tc.nodes[i].Handler()
	}
	ready.Done()
	return tc
}

var hc = &http.Client{Timeout: 10 * time.Second}

func setKV(t *testing.T, base, key, value string) (int, int64) {
	t.Helper()
	body := fmt.Sprintf(`{"key":%q,"value":%q}`, key, value)
	resp, err := hc.Post(base+"/set", "application/json", strings.NewReader(body))
	if err != nil {
		t.Errorf("set: %v", err)
		return 0, 0
	}
	defer resp.Body.Close()
	var sr SetResponse
	json.NewDecoder(resp.Body).Decode(&sr)
	return resp.StatusCode, sr.Version.Counter
}

// getKV calls path ("/get" or "/local_read") and returns status and value.
func getKV(t *testing.T, base, path, key string) (int, string) {
	t.Helper()
	resp, err := hc.Get(base + path + "?key=" + key)
	if err != nil {
		t.Errorf("get: %v", err)
		return 0, ""
	}
	defer resp.Body.Close()
	var gr GetResponse
	json.NewDecoder(resp.Body).Decode(&gr)
	return resp.StatusCode, gr.Value
}

// waitIdle waits until no node has background replication in flight.
func (tc *testCluster) waitIdle(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		busy := 0
		for _, s := range tc.nodes {
			busy += len(s.inflight)
		}
		if busy == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("replication never drained")
}

// D.1: set to the leader; once acked, a read from the leader and from every
// follower returns the new value, for all three configurations. Also checks
// the client-visible write latency implied by the spec delays.
func TestLeaderFollowerConsistencyAllConfigs(t *testing.T) {
	cfgs := []struct {
		w, r       int
		minLatency time.Duration
	}{{5, 1, 1000 * time.Millisecond}, {1, 5, 0}, {3, 3, 400 * time.Millisecond}}
	for _, c := range cfgs {
		c := c
		t.Run(fmt.Sprintf("W%dR%d", c.w, c.r), func(t *testing.T) {
			t.Parallel()
			tc := startCluster(t, RoleLeader, 5, c.w, c.r, 0, specDelays)
			for round := 0; round < 2; round++ {
				val := fmt.Sprintf("v%d", round)
				start := time.Now()
				code, _ := setKV(t, tc.urls[0], "k", val)
				lat := time.Since(start)
				if code != 201 {
					t.Fatalf("set: %d", code)
				}
				if lat < c.minLatency || lat > c.minLatency+150*time.Millisecond {
					t.Errorf("write latency %v, want about %v", lat, c.minLatency)
				}
				for i, u := range tc.urls { // i == 0 is the leader
					if code, got := getKV(t, u, "/get", "k"); code != 200 || got != val {
						t.Errorf("node n%d after ack: %d %q, want %q", i+1, code, got, val)
					}
				}
			}
			tc.waitIdle(t)
		})
	}
}

// D.2: during a set, /local_read on the followers exposes the window.
func TestLeaderFollowerLocalReadWindow(t *testing.T) {
	tc := startCluster(t, RoleLeader, 5, 5, 1, 0, specDelays)
	setKV(t, tc.urls[0], "k", "old")
	acked := make(chan struct{})
	go func() { setKV(t, tc.urls[0], "k", "new"); close(acked) }()

	stale := 0
	for done := false; !done; {
		select {
		case <-acked:
			done = true
		default:
			for _, u := range tc.urls[1:] {
				if _, v := getKV(t, u, "/local_read", "k"); v != "new" {
					stale++
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	if stale == 0 {
		t.Fatal("expected followers to return old data inside the update window")
	}
	t.Logf("%d stale local_read observations during the write", stale)
	for i, u := range tc.urls {
		if _, v := getKV(t, u, "/local_read", "k"); v != "new" {
			t.Errorf("n%d after W=5 ack: %q", i+1, v)
		}
	}
}

// D.3: leaderless. Write to a random node (the coordinator); during the
// window other nodes return old data; after the ack the coordinator and the
// other nodes are consistent.
func TestLeaderlessInconsistencyWindow(t *testing.T) {
	tc := startCluster(t, RoleLeaderless, 5, 5, 1, 0, specDelays)
	coord := rand.Intn(5)
	setKV(t, tc.urls[coord], "k", "old")
	acked := make(chan struct{})
	go func() {
		if code, _ := setKV(t, tc.urls[coord], "k", "new"); code != 201 {
			t.Errorf("set: %d", code)
		}
		close(acked)
	}()

	inconsistent := 0
	for done := false; !done; {
		select {
		case <-acked:
			done = true
		default:
			for i, u := range tc.urls {
				if i == coord {
					continue
				}
				if _, v := getKV(t, u, "/get", "k"); v != "new" {
					inconsistent++
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	if inconsistent == 0 {
		t.Fatal("expected inconsistent reads from non-coordinators during the write")
	}
	t.Logf("coordinator n%d, %d inconsistent reads during the write", coord+1, inconsistent)
	if _, v := getKV(t, tc.urls[coord], "/get", "k"); v != "new" {
		t.Errorf("coordinator after ack: %q", v)
	}
	other := (coord + 1 + rand.Intn(4)) % 5
	if _, v := getKV(t, tc.urls[other], "/get", "k"); v != "new" {
		t.Errorf("node n%d after ack: %q", other+1, v)
	}
}

// Admission control: with a tiny cap, writes wait for a slot instead of
// dropping replications. Every follower must end with every key's latest
// value, and in-flight replications must never exceed the cap.
func TestAdmissionCapBlocksAndLosesNothing(t *testing.T) {
	const capSlots = 2
	d := delays{peer: 5 * time.Millisecond, coord: 10 * time.Millisecond, read: 0}
	tc := startCluster(t, RoleLeader, 5, 1, 1, capSlots, d)
	leader := tc.nodes[0]

	var peak atomic.Int64
	stop := make(chan struct{})
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
				if n := int64(len(leader.inflight)); n > peak.Load() {
					peak.Store(n)
				}
				time.Sleep(time.Millisecond)
			}
		}
	}()

	const writers, perWriter, keys = 20, 10, 5
	var wg sync.WaitGroup
	start := time.Now()
	for g := 0; g < writers; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < perWriter; i++ {
				key := fmt.Sprintf("k%d", (g+i)%keys)
				if code, _ := setKV(t, tc.urls[0], key, fmt.Sprintf("g%d-%d", g, i)); code != 201 {
					t.Errorf("set %s: %d", key, code)
				}
			}
		}(g)
	}
	wg.Wait()
	elapsed := time.Since(start)
	tc.waitIdle(t)
	close(stop)

	if p := peak.Load(); p > capSlots {
		t.Errorf("in-flight peaked at %d, cap is %d", p, capSlots)
	}
	// Each replication loop takes about 4*5 + 3*10 = 50 ms and holds a slot
	// for all of it, so 200 writes through 2 slots need at least ~5 s.
	// Without blocking, W=1 writes would finish in milliseconds.
	if minimum := time.Duration(writers*perWriter/capSlots) * 40 * time.Millisecond; elapsed < minimum {
		t.Errorf("200 writes took %v; with %d slots they must wait (>= %v)", elapsed, capSlots, minimum)
	}
	for k := 0; k < keys; k++ {
		key := fmt.Sprintf("k%d", k)
		want, _ := leader.store.Get(key)
		for i, s := range tc.nodes[1:] {
			got, ok := s.store.Get(key)
			if !ok || got != want {
				t.Errorf("follower n%d key %s: %+v, leader has %+v", i+2, key, got, want)
			}
		}
	}
	if f := leader.client.BackgroundFailures.Load(); f != 0 {
		t.Errorf("%d background replication failures", f)
	}
	t.Logf("200 writes through %d slots in %v, peak in-flight %d", capSlots, elapsed, peak.Load())
}
