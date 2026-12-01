package version

import "testing"

func TestNewer(t *testing.T) {
	cases := []struct {
		a, b Version
		want bool
	}{
		{Version{2, "n1"}, Version{1, "n5"}, true},  // counter dominates
		{Version{1, "n5"}, Version{2, "n1"}, false}, // counter dominates
		{Version{3, "n2"}, Version{3, "n1"}, true},  // leaderless tie-break by node id
		{Version{3, "n1"}, Version{3, "n2"}, false},
		{Version{3, "n1"}, Version{3, "n1"}, false}, // equal is not newer
		{Version{1, ""}, Version{}, true},
	}
	for _, c := range cases {
		if got := c.a.Newer(c.b); got != c.want {
			t.Errorf("%v.Newer(%v) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

func TestTieBreakIsDeterministic(t *testing.T) {
	// Two coordinators that both pick counter 7: exactly one side wins,
	// whichever order the replica sees them in.
	a, b := Version{7, "n2"}, Version{7, "n4"}
	if a.Newer(b) == b.Newer(a) {
		t.Fatal("tie-break must pick exactly one winner")
	}
}

func TestParseRoundTrip(t *testing.T) {
	v := Version{42, "n3"}
	got, err := Parse(v.String())
	if err != nil || got != v {
		t.Fatalf("round trip: %v %v", got, err)
	}
	if _, err := Parse("nope"); err == nil {
		t.Fatal("expected error")
	}
}
