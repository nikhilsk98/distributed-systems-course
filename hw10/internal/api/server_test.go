package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"hw10/kv/internal/cluster"
)

func strp(s string) *string { return &s }

func TestValidateSet(t *testing.T) {
	if ValidateSet(SetRequest{Key: "", Value: strp("x")}) == "" {
		t.Error("empty key must fail")
	}
	if ValidateSet(SetRequest{Key: "k"}) == "" {
		t.Error("missing value must fail")
	}
	if msg := ValidateSet(SetRequest{Key: "k", Value: strp("")}); msg != "" {
		t.Errorf("empty value should be allowed, got %q", msg)
	}
}

func newTestServer(role string, peers []cluster.Peer) *Server {
	return New(Config{NodeID: "n1", Role: role, LeaderURL: "http://leader", Peers: peers,
		Timeout: time.Second, W: 1, R: 1})
}

func do(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	return rec
}

func TestSetGetStatusCodes(t *testing.T) {
	h := newTestServer(RoleLeader, nil).Handler()
	cases := []struct {
		method, path, body string
		want               int
	}{
		{"POST", "/set", `{"key":"","value":"x"}`, 400},
		{"POST", "/set", `{"key":"k"}`, 400},
		{"POST", "/set", `not json`, 400},
		{"POST", "/set", `{"key":"k","value":""}`, 201},
		{"GET", "/get?key=k", "", 200},
		{"GET", "/get?key=missing", "", 404},
		{"GET", "/get", "", 400},
		{"POST", "/config", `{"w":0,"r":1}`, 400},
		{"POST", "/config", `{"w":1,"r":2}`, 400}, // N=1 here
	}
	for _, c := range cases {
		if rec := do(h, c.method, c.path, c.body); rec.Code != c.want {
			t.Errorf("%s %s %s: got %d want %d (%s)", c.method, c.path, c.body, rec.Code, c.want, rec.Body)
		}
	}
}

func TestFollowerRejectsWrites(t *testing.T) {
	rec := do(newTestServer(RoleFollower, nil).Handler(), "POST", "/set", `{"key":"k","value":"v"}`)
	if rec.Code != http.StatusMisdirectedRequest || !strings.Contains(rec.Body.String(), "http://leader") {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
}

func TestWriteReturns503WhenQuorumUnreachable(t *testing.T) {
	dead := httptest.NewServer(http.NotFoundHandler())
	url := dead.URL
	dead.Close()
	s := newTestServer(RoleLeader, []cluster.Peer{{ID: "n2", URL: url}})
	s.w = 2
	if rec := do(s.Handler(), "POST", "/set", `{"key":"k","value":"v"}`); rec.Code != 503 {
		t.Fatalf("got %d want 503", rec.Code)
	}
}

func TestConfigPropagatesToPeers(t *testing.T) {
	peer := newTestServer(RoleFollower, []cluster.Peer{{ID: "x", URL: "http://unused"}})
	ps := httptest.NewServer(peer.Handler())
	defer ps.Close()
	leader := newTestServer(RoleLeader, []cluster.Peer{{ID: "n2", URL: ps.URL}})
	if rec := do(leader.Handler(), "POST", "/config", `{"w":2,"r":2}`); rec.Code != 200 {
		t.Fatalf("config: %d %s", rec.Code, rec.Body)
	}
	if w, r := peer.quorum(); w != 2 || r != 2 {
		t.Fatalf("peer has w=%d r=%d", w, r)
	}
}
