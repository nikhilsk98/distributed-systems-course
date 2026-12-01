// Package version defines the version stamp attached to every stored value.
//
// Leader-Follower only ever compares Counter (the leader is the single
// writer, so counters are unique per key). Leaderless uses the pair
// (Counter, Node): the coordinator picks local counter + 1, and if two
// coordinators pick the same counter concurrently, the node id breaks the
// tie so every replica converges on the same winner (last-writer-wins).
package version

import (
	"fmt"
	"strconv"
	"strings"
)

// Version is a (counter, node) pair compared lexicographically.
type Version struct {
	Counter int64  `json:"counter"`
	Node    string `json:"node"`
}

// Newer reports whether v is strictly newer than o.
func (v Version) Newer(o Version) bool {
	if v.Counter != o.Counter {
		return v.Counter > o.Counter
	}
	return v.Node > o.Node
}

// IsZero is true for the "no value" version.
func (v Version) IsZero() bool { return v.Counter == 0 && v.Node == "" }

// String renders "counter:node", the format used in load-test CSV logs.
func (v Version) String() string { return fmt.Sprintf("%d:%s", v.Counter, v.Node) }

// Parse is the inverse of String.
func Parse(s string) (Version, error) {
	c, n, ok := strings.Cut(s, ":")
	if !ok {
		return Version{}, fmt.Errorf("bad version %q", s)
	}
	x, err := strconv.ParseInt(c, 10, 64)
	return Version{Counter: x, Node: n}, err
}
