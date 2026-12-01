// loadtest is a closed-loop load generator for the replicated KV store.
//
// Each of -workers goroutines loops: pick read or write (by -write-ratio),
// pick a key, send the request, wait for the answer, record it, repeat.
//
// Keys are chosen to be "local in time": writes draw from a Zipf
// distribution over -keys keys, and reads, with probability -recent-p, pick
// one of the -recent-k most recently written keys (otherwise Zipf). A read
// that hits the recency buffer therefore targets a key written roughly
// within the last K / (write rate) seconds, which is what lands reads inside
// the 0-1.2 s replication window.
//
// Every operation is logged to a CSV; staleness is computed offline from
// that log (analysis/plot.py) so it is exact even under concurrency.
package main

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type record struct {
	op       string // "read" or "write"
	key      string
	node     int // index into targets
	start    int64
	end      int64
	status   int // HTTP status, 0 = transport error
	version  string
	follower bool // LF: read served by a follower
}

// recent is a ring buffer of the K most recently written keys, shared by
// all workers.
type recent struct {
	mu   sync.Mutex
	keys []string
	next int
	full bool
}

func (r *recent) push(k string) {
	r.mu.Lock()
	r.keys[r.next] = k
	r.next = (r.next + 1) % len(r.keys)
	if r.next == 0 {
		r.full = true
	}
	r.mu.Unlock()
}

func (r *recent) pick(rng *rand.Rand) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := r.next
	if r.full {
		n = len(r.keys)
	}
	if n == 0 {
		return "", false
	}
	return r.keys[rng.Intn(n)], true
}

type versionBody struct {
	Version struct {
		Counter int64  `json:"counter"`
		Node    string `json:"node"`
	} `json:"version"`
}

func main() {
	mode := flag.String("mode", "lf", "lf (leader-follower) or ll (leaderless)")
	targetsF := flag.String("targets", "http://localhost:8081,http://localhost:8082,http://localhost:8083,http://localhost:8084,http://localhost:8085", "comma-separated node URLs; for lf the first is the leader")
	workers := flag.Int("workers", 32, "concurrent closed-loop workers")
	duration := flag.Duration("duration", 10*time.Second, "measured duration")
	warmup := flag.Duration("warmup", 0, "unrecorded warmup before measuring")
	writeRatio := flag.Float64("write-ratio", 0.1, "fraction of ops that are writes")
	seed := flag.Int64("seed", 1, "random seed")
	nKeys := flag.Int("keys", 1000, "key space size")
	zipfS := flag.Float64("zipf-s", 1.1, "Zipf exponent (> 1)")
	recentK := flag.Int("recent-k", 20, "size of the recently-written key buffer")
	recentP := flag.Float64("recent-p", 0.7, "probability a read uses the recency buffer")
	out := flag.String("out", "ops.csv", "per-operation CSV log")
	summary := flag.String("summary", "", "optional JSON summary output")
	label := flag.String("label", "", "run label stored in the summary")
	flag.Parse()

	targets := strings.Split(*targetsF, ",")
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		MaxIdleConns: 1000, MaxIdleConnsPerHost: 200, IdleConnTimeout: 60 * time.Second}}
	ring := &recent{keys: make([]string, *recentK)}

	begin := time.Now()
	measureFrom := begin.Add(*warmup)
	stopAt := measureFrom.Add(*duration)
	base := measureFrom.UnixNano() // timestamps in the log are relative to this

	results := make([][]record, *workers)
	var wg sync.WaitGroup
	for w := 0; w < *workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(*seed*1000 + int64(w)))
			zipf := rand.NewZipf(rng, *zipfS, 1, uint64(*nKeys-1))
			zipfKey := func() string { return "k" + strconv.FormatUint(zipf.Uint64(), 10) }
			for time.Now().Before(stopAt) {
				var rec record
				if rng.Float64() < *writeRatio {
					key := zipfKey()
					node := 0
					if *mode == "ll" {
						node = rng.Intn(len(targets))
					}
					ring.push(key) // pushed at send time so reads can chase in-flight writes
					body, _ := json.Marshal(map[string]string{"key": key, "value": strconv.FormatInt(rng.Int63(), 36)})
					rec = record{op: "write", key: key, node: node}
					rec.start = time.Now().UnixNano()
					rec.status, rec.version = call(client, "POST", targets[node]+"/set", body)
				} else {
					key, ok := "", false
					if rng.Float64() < *recentP {
						key, ok = ring.pick(rng)
					}
					if !ok {
						key = zipfKey()
					}
					node := rng.Intn(len(targets))
					rec = record{op: "read", key: key, node: node, follower: *mode == "lf" && node != 0}
					rec.start = time.Now().UnixNano()
					rec.status, rec.version = call(client, "GET", targets[node]+"/get?key="+url.QueryEscape(key), nil)
				}
				rec.end = time.Now().UnixNano()
				if rec.start >= base {
					rec.start -= base
					rec.end -= base
					results[w] = append(results[w], rec)
				}
			}
		}(w)
	}
	wg.Wait()

	var all []record
	for _, r := range results {
		all = append(all, r...)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].start < all[j].start })
	if err := writeCSV(*out, all); err != nil {
		log.Fatal(err)
	}
	s := summarize(all, *duration, *label, *mode, *writeRatio)
	b, _ := json.MarshalIndent(s, "", "  ")
	fmt.Println(string(b))
	if *summary != "" {
		os.WriteFile(*summary, b, 0o644)
	}
}

// call sends one request and returns the status and "counter:node" version.
func call(c *http.Client, method, u string, body []byte) (int, string) {
	var resp *http.Response
	var err error
	if method == "POST" {
		resp, err = c.Post(u, "application/json", bytes.NewReader(body))
	} else {
		resp, err = c.Get(u)
	}
	if err != nil {
		return 0, ""
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 && resp.StatusCode != 201 {
		return resp.StatusCode, ""
	}
	var vb versionBody
	json.Unmarshal(data, &vb)
	return resp.StatusCode, fmt.Sprintf("%d:%s", vb.Version.Counter, vb.Version.Node)
}

func writeCSV(path string, recs []record) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	w := csv.NewWriter(f)
	w.Write([]string{"op", "key", "node", "start_ns", "end_ns", "latency_ms", "status", "version", "is_follower"})
	for _, r := range recs {
		w.Write([]string{r.op, r.key, strconv.Itoa(r.node), strconv.FormatInt(r.start, 10), strconv.FormatInt(r.end, 10),
			strconv.FormatFloat(float64(r.end-r.start)/1e6, 'f', 3, 64), strconv.Itoa(r.status), r.version, strconv.FormatBool(r.follower)})
	}
	w.Flush()
	return w.Error()
}

type opStats struct {
	Count  int     `json:"count"`
	Errors int     `json:"errors"`
	P50    float64 `json:"p50_ms"`
	P95    float64 `json:"p95_ms"`
	P99    float64 `json:"p99_ms"`
	Max    float64 `json:"max_ms"`
	Mean   float64 `json:"mean_ms"`
}

func stats(lat []float64, errs int) opStats {
	s := opStats{Count: len(lat), Errors: errs}
	if len(lat) == 0 {
		return s
	}
	sort.Float64s(lat)
	q := func(p float64) float64 { return lat[int(p*float64(len(lat)-1))] }
	sum := 0.0
	for _, x := range lat {
		sum += x
	}
	s.P50, s.P95, s.P99, s.Max, s.Mean = q(0.50), q(0.95), q(0.99), lat[len(lat)-1], sum/float64(len(lat))
	return s
}

func summarize(recs []record, d time.Duration, label, mode string, ratio float64) map[string]any {
	var rl, wl []float64
	re, we, notFound := 0, 0, 0
	for _, r := range recs {
		ms := float64(r.end-r.start) / 1e6
		switch {
		case r.op == "read" && r.status == 404:
			notFound++ // a valid answer (key not written yet), not an error
			rl = append(rl, ms)
		case r.op == "read":
			if r.status != 200 {
				re++
			}
			rl = append(rl, ms)
		default:
			if r.status != 201 {
				we++
			}
			wl = append(wl, ms)
		}
	}
	return map[string]any{
		"label": label, "mode": mode, "write_ratio": ratio, "duration_s": d.Seconds(),
		"ops": len(recs), "throughput_ops_s": float64(len(recs)) / d.Seconds(),
		"read": stats(rl, re), "write": stats(wl, we), "read_not_found": notFound,
	}
}
