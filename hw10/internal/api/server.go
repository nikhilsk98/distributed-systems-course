// Package api is the HTTP layer of a node. One Server type covers all three
// roles; the role only changes who may accept writes:
//
//	leader     - accepts /set, assigns versions, replicates to followers
//	follower   - rejects /set with 421 and the leader's URL
//	leaderless - every node accepts /set and coordinates its own replication
//
// Reads work the same way on every node: the receiving node becomes the read
// coordinator and uses the cluster-wide R.
package api

import (
	"encoding/json"
	"errors"
	"log"
	"math/rand"
	"net/http"
	"sync"
	"time"

	"hw10/kv/internal/cluster"
	"hw10/kv/internal/store"
	"hw10/kv/internal/version"
)

const (
	RoleLeader     = "leader"
	RoleFollower   = "follower"
	RoleLeaderless = "leaderless"
)

// Config is everything a node needs at startup.
type Config struct {
	NodeID    string
	Role      string
	LeaderURL string
	Peers     []cluster.Peer // every other node in the cluster

	PeerDelay  time.Duration // replica sleeps this before applying (spec: 100 ms)
	CoordDelay time.Duration // coordinator sleeps this after each ack (spec: 200 ms)
	ReadDelay  time.Duration // node serving /internal/read sleeps this (spec: 50 ms)
	Timeout    time.Duration // per peer call
	W, R       int

	// MaxInflight caps how many writes may be replicating at once (including
	// the background tail after an early ack). When full, new writes wait
	// for a slot. This is admission control: without it, W=1 acks instantly,
	// the backlog of 1 s replication loops grows without bound, and the
	// leader runs out of CPU and memory.
	MaxInflight int
}

// Server is one node.
type Server struct {
	cfg    Config
	store  *store.Store
	client *cluster.Client

	mu   sync.RWMutex
	w, r int

	inflight chan struct{} // semaphore with MaxInflight slots
}

func New(cfg Config) *Server {
	s := &Server{
		cfg:    cfg,
		store:  store.New(),
		client: cluster.NewClient(cfg.Timeout, cfg.CoordDelay),
		w:      cfg.W,
		r:      cfg.R,
	}
	if cfg.MaxInflight <= 0 {
		cfg.MaxInflight = 1 << 20 // effectively unbounded
	}
	s.inflight = make(chan struct{}, cfg.MaxInflight)
	return s
}

// N is the cluster size.
func (s *Server) N() int { return len(s.cfg.Peers) + 1 }

func (s *Server) quorum() (int, int) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.w, s.r
}

// Handler wires up all routes.
func (s *Server) Handler() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("POST /set", s.handleSet)
	m.HandleFunc("GET /get", s.handleGet)
	m.HandleFunc("GET /local_read", s.handleLocalRead)
	m.HandleFunc("GET /config", s.handleGetConfig)
	m.HandleFunc("POST /config", s.handleSetConfig)
	m.HandleFunc("POST /reset", s.handleReset)
	m.HandleFunc("GET /health", s.handleHealth)
	m.HandleFunc("POST /internal/replicate", s.handleReplicate)
	m.HandleFunc("GET /internal/read", s.handleInternalRead)
	m.HandleFunc("POST /internal/config", s.handleInternalConfig)
	m.HandleFunc("POST /internal/reset", s.handleInternalReset)
	return m
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func errJSON(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

// SetRequest uses a pointer for Value so "missing" and "empty string" differ.
type SetRequest struct {
	Key   string  `json:"key"`
	Value *string `json:"value"`
}

// ValidateSet returns a non-empty message if the request is invalid.
// An empty key or a missing value is rejected; an empty value is allowed.
func ValidateSet(req SetRequest) string {
	if req.Key == "" {
		return "key must be non-empty"
	}
	if req.Value == nil {
		return "value is required"
	}
	return ""
}

// SetResponse is returned with 201.
type SetResponse struct {
	Key     string          `json:"key"`
	Version version.Version `json:"version"`
}

// GetResponse is returned with 200 by /get and /local_read.
type GetResponse struct {
	Key     string          `json:"key"`
	Value   string          `json:"value"`
	Version version.Version `json:"version"`
	Node    string          `json:"node"`
}

func (s *Server) handleSet(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Role == RoleFollower {
		writeJSON(w, http.StatusMisdirectedRequest, map[string]string{
			"error": "writes go to the leader", "leader": s.cfg.LeaderURL})
		return
	}
	var req SetRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		errJSON(w, http.StatusBadRequest, "bad json")
		return
	}
	if msg := ValidateSet(req); msg != "" {
		errJSON(w, http.StatusBadRequest, msg)
		return
	}
	need, _ := s.quorum()
	s.inflight <- struct{}{} // wait for a replication slot (backpressure)
	release := func() { <-s.inflight }

	// 1+2: assign the version and write locally under one lock (= 1 ack).
	e := s.store.WriteNew(req.Key, *req.Value, s.cfg.NodeID)
	// 3+4: sequential replication; wait only until W acks exist.
	// 5: the loop keeps running in the background for the other peers.
	if err := <-s.client.Replicate(req.Key, e, s.cfg.Peers, need, release); err != nil {
		errJSON(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, SetResponse{Key: req.Key, Version: e.Version})
}

func (s *Server) handleGet(w http.ResponseWriter, r *http.Request) {
	key := r.URL.Query().Get("key")
	if key == "" {
		errJSON(w, http.StatusBadRequest, "key must be non-empty")
		return
	}
	_, need := s.quorum()
	local, ok := s.store.Get(key)
	e, found := local, ok
	if need > 1 {
		var err error
		e, found, err = s.client.ReadQuorum(key, local, ok, s.pickPeers(need-1), need)
		if err != nil {
			errJSON(w, http.StatusServiceUnavailable, err.Error())
			return
		}
	}
	if !found {
		errJSON(w, http.StatusNotFound, "not found")
		return
	}
	writeJSON(w, http.StatusOK, GetResponse{Key: key, Value: e.Value, Version: e.Version, Node: s.cfg.NodeID})
}

// pickPeers chooses k distinct peers at random so read load spreads out.
func (s *Server) pickPeers(k int) []cluster.Peer {
	idx := rand.Perm(len(s.cfg.Peers))
	if k > len(idx) {
		k = len(idx)
	}
	out := make([]cluster.Peer, k)
	for i := 0; i < k; i++ {
		out[i] = s.cfg.Peers[idx[i]]
	}
	return out
}

// handleLocalRead is the test hook: this node's own copy, no coordination,
// no sleep.
func (s *Server) handleLocalRead(w http.ResponseWriter, r *http.Request) {
	key := r.URL.Query().Get("key")
	e, ok := s.store.Get(key)
	if !ok {
		errJSON(w, http.StatusNotFound, "not found")
		return
	}
	writeJSON(w, http.StatusOK, GetResponse{Key: key, Value: e.Value, Version: e.Version, Node: s.cfg.NodeID})
}

type quorumConfig struct {
	W int `json:"w"`
	R int `json:"r"`
	N int `json:"n"`
}

func (s *Server) handleGetConfig(w http.ResponseWriter, r *http.Request) {
	ww, rr := s.quorum()
	writeJSON(w, http.StatusOK, quorumConfig{ww, rr, s.N()})
}

func (s *Server) applyConfig(r *http.Request) (quorumConfig, error) {
	var c quorumConfig
	if err := json.NewDecoder(r.Body).Decode(&c); err != nil {
		return c, errors.New("bad json")
	}
	n := s.N()
	if c.W < 1 || c.W > n || c.R < 1 || c.R > n {
		return c, errors.New("need 1 <= w, r <= n")
	}
	s.mu.Lock()
	s.w, s.r = c.W, c.R
	s.mu.Unlock()
	c.N = n
	return c, nil
}

// handleSetConfig sets W/R here and pushes the same values to every peer, so
// any node can act as a read coordinator with the right R.
func (s *Server) handleSetConfig(w http.ResponseWriter, r *http.Request) {
	c, err := s.applyConfig(r)
	if err != nil {
		errJSON(w, http.StatusBadRequest, err.Error())
		return
	}
	body, _ := json.Marshal(c)
	ok := s.client.Broadcast(s.cfg.Peers, "/internal/config", body)
	if ok != len(s.cfg.Peers) {
		errJSON(w, http.StatusBadGateway, "config not applied on every peer")
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (s *Server) handleInternalConfig(w http.ResponseWriter, r *http.Request) {
	c, err := s.applyConfig(r)
	if err != nil {
		errJSON(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, c)
}

// handleReset clears every node's store (test isolation between runs).
func (s *Server) handleReset(w http.ResponseWriter, r *http.Request) {
	s.store.Reset()
	ok := s.client.Broadcast(s.cfg.Peers, "/internal/reset", nil)
	if ok != len(s.cfg.Peers) {
		errJSON(w, http.StatusBadGateway, "reset not applied on every peer")
		return
	}
	writeJSON(w, http.StatusOK, map[string]int{"reset_nodes": ok + 1})
}

func (s *Server) handleInternalReset(w http.ResponseWriter, r *http.Request) {
	s.store.Reset()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	ww, rr := s.quorum()
	writeJSON(w, http.StatusOK, map[string]any{
		"node": s.cfg.NodeID, "role": s.cfg.Role, "w": ww, "r": rr, "n": s.N(),
		"keys": s.store.Len(), "background_failures": s.client.BackgroundFailures.Load(),
		"inflight_replications": len(s.inflight),
	})
}

// handleReplicate is the replica side of the write loop: sleep 100 ms,
// apply-if-newer, ack.
func (s *Server) handleReplicate(w http.ResponseWriter, r *http.Request) {
	var m cluster.ReplicateMsg
	if err := json.NewDecoder(r.Body).Decode(&m); err != nil || m.Key == "" {
		errJSON(w, http.StatusBadRequest, "bad replicate message")
		return
	}
	time.Sleep(s.cfg.PeerDelay)
	s.store.Apply(m.Key, m.Entry)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handleInternalRead serves a quorum read request from another node after
// the required 50 ms delay.
func (s *Server) handleInternalRead(w http.ResponseWriter, r *http.Request) {
	time.Sleep(s.cfg.ReadDelay)
	e, ok := s.store.Get(r.URL.Query().Get("key"))
	writeJSON(w, http.StatusOK, cluster.ReadResp{Found: ok, Entry: e})
}

// LogStartup prints the node's configuration once.
func (s *Server) LogStartup(port string) {
	log.Printf("node %s role=%s port=%s peers=%d W=%d R=%d", s.cfg.NodeID, s.cfg.Role, port, len(s.cfg.Peers), s.cfg.W, s.cfg.R)
}
