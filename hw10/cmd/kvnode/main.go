// kvnode runs one node of the replicated key/value store. Everything is
// configured through environment variables so the same image runs as a
// leader, a follower, or a leaderless node:
//
//	NODE_ID     n1..n5
//	ROLE        leader | follower | leaderless
//	PORT        listen port (default 8080)
//	PEERS       comma-separated id=url list of the OTHER nodes
//	LEADER_URL  followers only, returned with 421 on /set
//	W, R        initial quorum sizes (default W=N, R=1)
//	MAX_INFLIGHT  cap on concurrent replication loops (default 800)
package main

import (
	"log"
	"net/http"
	"os"
	"strconv"
	"time"

	"hw10/kv/internal/api"
	"hw10/kv/internal/cluster"
)

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func envDur(k string, def time.Duration) time.Duration {
	if v := os.Getenv(k); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			log.Fatalf("%s: %v", k, err)
		}
		return d
	}
	return def
}

func envInt(k string, def int) int {
	if v := os.Getenv(k); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			log.Fatalf("%s: %v", k, err)
		}
		return n
	}
	return def
}

func main() {
	peers, err := cluster.ParsePeers(os.Getenv("PEERS"))
	if err != nil {
		log.Fatal(err)
	}
	role := env("ROLE", api.RoleLeaderless)
	switch role {
	case api.RoleLeader, api.RoleFollower, api.RoleLeaderless:
	default:
		log.Fatalf("unknown ROLE %q", role)
	}
	n := len(peers) + 1
	cfg := api.Config{
		NodeID:     env("NODE_ID", "n1"),
		Role:       role,
		LeaderURL:  os.Getenv("LEADER_URL"),
		Peers:      peers,
		PeerDelay:  envDur("PEER_DELAY", 100*time.Millisecond),
		CoordDelay: envDur("COORD_DELAY", 200*time.Millisecond),
		ReadDelay:  envDur("READ_DELAY", 50*time.Millisecond),
		Timeout:    envDur("PEER_TIMEOUT", 2*time.Second),
		W:          envInt("W", n),
		R:          envInt("R", 1),

		MaxInflight: envInt("MAX_INFLIGHT", 800),
	}
	port := env("PORT", "8080")
	s := api.New(cfg)
	s.LogStartup(port)
	log.Fatal(http.ListenAndServe(":"+port, s.Handler()))
}
