// Package cluster holds the node-to-node plumbing: the peer list, the
// sequential replication loop used by writers, and the parallel quorum read
// used by read coordinators.
package cluster

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"hw10/kv/internal/store"
)

// ErrNoQuorum means we could not collect the W (or R) acks we needed.
var ErrNoQuorum = errors.New("quorum not reached")

// Peer is another node in the cluster.
type Peer struct {
	ID  string
	URL string
}

// ParsePeers reads "n2=http://kv2:8080,n3=http://kv3:8080".
func ParsePeers(s string) ([]Peer, error) {
	var out []Peer
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		id, u, ok := strings.Cut(part, "=")
		if !ok || id == "" || u == "" {
			return nil, fmt.Errorf("bad peer %q (want id=url)", part)
		}
		out = append(out, Peer{ID: id, URL: strings.TrimRight(u, "/")})
	}
	return out, nil
}

// ReplicateMsg is the body of POST /internal/replicate.
type ReplicateMsg struct {
	Key   string      `json:"key"`
	Entry store.Entry `json:"entry"`
}

// ReadResp is the body returned by GET /internal/read.
type ReadResp struct {
	Found bool        `json:"found"`
	Entry store.Entry `json:"entry"`
}

// Client talks to peers. CoordDelay is the 200 ms pause the coordinator
// takes after each ack before contacting the next peer.
type Client struct {
	HTTP       *http.Client
	CoordDelay time.Duration

	// BackgroundFailures counts replication calls that failed after the
	// client had already been acked (nobody is waiting on them any more).
	BackgroundFailures atomic.Int64
}

// NewClient builds a client with a per-call timeout and a large idle pool so
// bursts of concurrent replications reuse connections.
func NewClient(timeout, coordDelay time.Duration) *Client {
	tr := &http.Transport{MaxIdleConns: 2000, MaxIdleConnsPerHost: 500, IdleConnTimeout: 60 * time.Second}
	return &Client{HTTP: &http.Client{Timeout: timeout, Transport: tr}, CoordDelay: coordDelay}
}

// Replicate pushes one entry to peers one at a time, in order:
//
//	send to peer -> (peer sleeps 100 ms, applies, acks) -> sleep 200 ms -> next peer
//
// The local write has already happened and counts as the first ack. The
// returned channel receives exactly one value: nil as soon as w acks exist,
// or ErrNoQuorum once it is clear w cannot be reached. The loop keeps going
// after that in the same goroutine, so the remaining peers still get the
// update (with the same delays) after the client has its answer. finished
// (may be nil) runs when the whole loop is over.
func (c *Client) Replicate(key string, e store.Entry, peers []Peer, w int, finished func()) <-chan error {
	done := make(chan error, 1)
	go func() {
		if finished != nil {
			defer finished()
		}
		acks, signalled := 1, false
		signal := func(err error) {
			if !signalled {
				signalled = true
				done <- err
			}
		}
		if acks >= w {
			signal(nil)
		}
		for i, p := range peers {
			if i > 0 {
				time.Sleep(c.CoordDelay)
			}
			if err := c.send(p, key, e); err != nil {
				if signalled {
					c.BackgroundFailures.Add(1)
				}
				log.Printf("replicate %s to %s failed: %v", key, p.ID, err)
			} else {
				acks++
			}
			if acks >= w {
				signal(nil)
			}
			// Even if every remaining peer acks we cannot reach w: fail fast.
			if acks+len(peers)-i-1 < w {
				signal(ErrNoQuorum)
			}
		}
		signal(ErrNoQuorum)
	}()
	return done
}

func (c *Client) send(p Peer, key string, e store.Entry) error {
	body, _ := json.Marshal(ReplicateMsg{Key: key, Entry: e})
	resp, err := c.HTTP.Post(p.URL+"/internal/replicate", "application/json", bytes.NewReader(body))
	if err != nil {
		return err
	}
	drain(resp)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return nil
}

// drain reads the rest of the body before closing it. Go only puts a
// connection back in the keep-alive pool if the body was read to EOF;
// otherwise every call opens a new TCP connection. On EC2 that churn
// (thousands of TIME_WAIT sockets, reused ports) made SYNs get dropped
// and replication calls hit the 2 s timeout.
func drain(resp *http.Response) {
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
}

// ReadQuorum asks every peer in peers (the caller picks R-1 of them) for its
// copy in parallel and returns the newest version among them and the local
// copy. It needs r responses in total (local counts as one); otherwise it
// returns ErrNoQuorum. Latency is the slowest of the parallel calls.
func (c *Client) ReadQuorum(key string, local store.Entry, localOK bool, peers []Peer, r int) (store.Entry, bool, error) {
	type result struct {
		resp ReadResp
		err  error
	}
	results := make(chan result, len(peers))
	var wg sync.WaitGroup
	for _, p := range peers {
		wg.Add(1)
		go func(p Peer) {
			defer wg.Done()
			rr, err := c.fetch(p, key)
			results <- result{rr, err}
		}(p)
	}
	wg.Wait()
	close(results)

	best, found, responses := local, localOK, 1
	for res := range results {
		if res.err != nil {
			continue
		}
		responses++
		if res.resp.Found && (!found || res.resp.Entry.Version.Newer(best.Version)) {
			best, found = res.resp.Entry, true
		}
	}
	if responses < r {
		return store.Entry{}, false, ErrNoQuorum
	}
	return best, found, nil
}

func (c *Client) fetch(p Peer, key string) (ReadResp, error) {
	var rr ReadResp
	resp, err := c.HTTP.Get(p.URL + "/internal/read?key=" + url.QueryEscape(key))
	if err != nil {
		return rr, err
	}
	defer drain(resp)
	if resp.StatusCode != http.StatusOK {
		return rr, fmt.Errorf("status %d", resp.StatusCode)
	}
	return rr, json.NewDecoder(resp.Body).Decode(&rr)
}

// Broadcast POSTs body to path on every peer in parallel and returns how
// many answered 200. Used for config propagation and cluster-wide reset.
func (c *Client) Broadcast(peers []Peer, path string, body []byte) int {
	var ok atomic.Int64
	var wg sync.WaitGroup
	for _, p := range peers {
		wg.Add(1)
		go func(p Peer) {
			defer wg.Done()
			resp, err := c.HTTP.Post(p.URL+path, "application/json", bytes.NewReader(body))
			if err != nil {
				log.Printf("broadcast %s to %s: %v", path, p.ID, err)
				return
			}
			drain(resp)
			if resp.StatusCode == http.StatusOK {
				ok.Add(1)
			}
		}(p)
	}
	wg.Wait()
	return int(ok.Load())
}
