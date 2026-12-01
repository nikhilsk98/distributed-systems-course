//go:build integration

// Integration tests against running clusters.
//
//	LF_URLS  leader-follower node URLs, leader first (e.g. http://localhost:8081,...)
//	LL_URLS  leaderless node URLs
//
// Run: go test -tags integration -v ./tests/integration
package integration

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var client = &http.Client{Timeout: 5 * time.Second}

func urls(t *testing.T, env string) []string {
	v := os.Getenv(env)
	if v == "" {
		t.Skipf("%s not set", env)
	}
	return strings.Split(v, ",")
}

type entry struct {
	Value   string `json:"value"`
	Version struct {
		Counter int64  `json:"counter"`
		Node    string `json:"node"`
	} `json:"version"`
}

func post(t *testing.T, u string, body any) (int, []byte) {
	t.Helper()
	b, _ := json.Marshal(body)
	resp, err := client.Post(u, "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatalf("POST %s: %v", u, err)
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	buf.ReadFrom(resp.Body)
	return resp.StatusCode, buf.Bytes()
}

// get returns (value, found). path is "/get" or "/local_read".
func get(t *testing.T, base, path, key string) (entry, bool) {
	t.Helper()
	resp, err := client.Get(base + path + "?key=" + url.QueryEscape(key))
	if err != nil {
		t.Fatalf("GET %s: %v", base, err)
	}
	defer resp.Body.Close()
	var e entry
	if resp.StatusCode == 404 {
		return e, false
	}
	if resp.StatusCode != 200 {
		t.Fatalf("GET %s%s: status %d", base, path, resp.StatusCode)
	}
	json.NewDecoder(resp.Body).Decode(&e)
	return e, true
}

func set(t *testing.T, base, key, value string) {
	t.Helper()
	code, body := post(t, base+"/set", map[string]string{"key": key, "value": value})
	if code != 201 {
		t.Fatalf("set %s: %d %s", base, code, body)
	}
}

func configure(t *testing.T, base string, w, r int) {
	t.Helper()
	if code, body := post(t, base+"/config", map[string]int{"w": w, "r": r}); code != 200 {
		t.Fatalf("config: %d %s", code, body)
	}
	if code, body := post(t, base+"/reset", nil); code != 200 {
		t.Fatalf("reset: %d %s", code, body)
	}
}

func uniq(prefix string) string { return fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano()) }

func TestLeaderFollowerConsistency(t *testing.T) {
	nodes := urls(t, "LF_URLS")
	leader, followers := nodes[0], nodes[1:]
	for _, c := range []struct{ w, r int }{{5, 1}, {1, 5}, {3, 3}} {
		t.Run(fmt.Sprintf("W%d_R%d", c.w, c.r), func(t *testing.T) {
			configure(t, leader, c.w, c.r)

			// 1. set to leader, then get from leader.
			k, v := uniq("lead"), uniq("v")
			start := time.Now()
			set(t, leader, k, v)
			t.Logf("set latency with W=%d: %v", c.w, time.Since(start).Round(time.Millisecond))
			if e, ok := get(t, leader, "/get", k); !ok || e.Value != v {
				t.Fatalf("leader read after ack: got %+v ok=%v want %q", e, ok, v)
			}

			// 2. set to leader, then get from every follower.
			k, v = uniq("foll"), uniq("v")
			set(t, leader, k, v)
			for _, f := range followers {
				if e, ok := get(t, f, "/get", k); !ok || e.Value != v {
					t.Fatalf("follower %s read after ack: got %+v ok=%v want %q", f, e, ok, v)
				}
			}
		})
	}
}

func TestFollowerRejectsWrite(t *testing.T) {
	nodes := urls(t, "LF_URLS")
	code, body := post(t, nodes[1]+"/set", map[string]string{"key": "x", "value": "y"})
	if code != http.StatusMisdirectedRequest || !strings.Contains(string(body), "leader") {
		t.Fatalf("got %d %s, want 421 with leader url", code, body)
	}
}

// backgroundLoad writes to unrelated keys until stop is closed.
func backgroundLoad(t *testing.T, base string, stop chan struct{}) *sync.WaitGroup {
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for n := 0; ; n++ {
				select {
				case <-stop:
					return
				default:
				}
				b, _ := json.Marshal(map[string]string{"key": fmt.Sprintf("bg%d-%d", i, n%10), "value": "bg"})
				if resp, err := client.Post(base+"/set", "application/json", bytes.NewReader(b)); err == nil {
					resp.Body.Close()
				}
			}
		}(i)
	}
	return &wg
}

// TestLocalReadWindow shows the inconsistency window: while a write is being
// replicated, followers' own copies (local_read) are stale or missing.
func TestLocalReadWindow(t *testing.T) {
	nodes := urls(t, "LF_URLS")
	leader, followers := nodes[0], nodes[1:]
	for _, w := range []int{5, 1} {
		t.Run(fmt.Sprintf("W%d", w), func(t *testing.T) {
			configure(t, leader, w, 6-w)
			stop := make(chan struct{})
			bg := backgroundLoad(t, leader, stop)
			defer func() { close(stop); bg.Wait() }()

			for trial := 1; trial <= 20; trial++ {
				k, v := uniq("win"), uniq("v")
				var acked atomic.Bool
				done := make(chan time.Time)
				start := time.Now()
				go func() {
					set(t, leader, k, v)
					acked.Store(true)
					done <- time.Now()
				}()

				// Poll every follower every ~20 ms until all hold v.
				staleBefore, staleAfter, converged := 0, 0, false
				var ackAt time.Time
				deadline := start.Add(3 * time.Second)
				for time.Now().Before(deadline) {
					select {
					case ackAt = <-done:
						if w == 5 {
							// W=5: every follower acked before the client did.
							for _, f := range followers {
								if e, ok := get(t, f, "/local_read", k); !ok || e.Value != v {
									t.Fatalf("W=5: follower %s inconsistent right after ack: %+v ok=%v", f, e, ok)
								}
							}
						}
					default:
					}
					fresh := 0
					for _, f := range followers {
						if e, ok := get(t, f, "/local_read", k); ok && e.Value == v {
							fresh++
						} else if acked.Load() {
							staleAfter++
						} else {
							staleBefore++
						}
					}
					if fresh == len(followers) && acked.Load() {
						converged = true
						break
					}
					time.Sleep(20 * time.Millisecond)
				}
				if !converged {
					t.Fatalf("followers did not converge within 3s")
				}
				if ackAt.IsZero() {
					ackAt = <-done
				}
				conv := time.Since(start)
				if w == 1 && conv > 1500*time.Millisecond {
					t.Fatalf("W=1: convergence took %v (> 1.5s)", conv)
				}
				t.Logf("trial %d: ack after %v, converged after %v, stale observations before ack=%d after ack=%d",
					trial, ackAt.Sub(start).Round(time.Millisecond), conv.Round(time.Millisecond), staleBefore, staleAfter)
				if staleBefore+staleAfter > 0 {
					return // saw the window
				}
			}
			t.Fatal("no stale local_read observed in 20 trials")
		})
	}
}

// TestLeaderlessWindow: the write coordinator answers only after all 5 nodes
// have the value, but during that ~1 s other nodes still serve the old one.
func TestLeaderlessWindow(t *testing.T) {
	nodes := urls(t, "LL_URLS")
	configure(t, nodes[0], 5, 1)
	for trial := 1; trial <= 20; trial++ {
		ci := rand.Intn(len(nodes))
		coord := nodes[ci]
		k := uniq("ll")
		set(t, coord, k, "old")
		v := uniq("new")

		var acked atomic.Bool
		done := make(chan struct{})
		go func() { set(t, coord, k, v); acked.Store(true); close(done) }()

		inconsistent := 0
		for !acked.Load() {
			for i, n := range nodes {
				if i == ci {
					continue
				}
				if e, ok := get(t, n, "/get", k); (!ok || e.Value != v) && !acked.Load() {
					inconsistent++
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
		<-done
		if e, ok := get(t, coord, "/get", k); !ok || e.Value != v {
			t.Fatalf("coordinator read after ack: %+v", e)
		}
		other := nodes[(ci+1+rand.Intn(len(nodes)-1))%len(nodes)]
		if e, ok := get(t, other, "/get", k); !ok || e.Value != v {
			t.Fatalf("non-coordinator %s read after ack: %+v", other, e)
		}
		for _, n := range nodes {
			if e, _ := get(t, n, "/get", k); e.Value != v {
				t.Fatalf("node %s not converged after ack", n)
			}
		}
		t.Logf("trial %d: coordinator %s, inconsistent reads during window = %d", trial, coord, inconsistent)
		if inconsistent > 0 {
			return
		}
	}
	t.Fatal("no inconsistent read seen during the write window")
}
