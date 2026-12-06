// Command loadtest drives concurrent traffic against an Album Store and
// prints latency percentiles and error rates per scenario.
//
//	go run ./cmd/loadtest -base http://localhost:8080 -c 50 -d 10s -s all
package main

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var (
	base   = flag.String("base", "http://localhost:8080", "service base URL")
	conc   = flag.Int("c", 32, "concurrent workers")
	dur    = flag.Duration("d", 10*time.Second, "duration per scenario")
	scen   = flag.String("s", "all", "put|upload|mixed|big|all")
	bigMB  = flag.Int("mb", 8, "size of big uploads in MB")
	client = &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 1024, MaxConnsPerHost: 0}, Timeout: 120 * time.Second}
)

func uuid() string {
	b := make([]byte, 16)
	rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

var (
	reasonMu sync.Mutex
	reasons  = map[string]int{}
)

func fail(reason string) bool {
	reasonMu.Lock()
	reasons[reason]++
	reasonMu.Unlock()
	return false
}

type result struct {
	mu   sync.Mutex
	lat  []time.Duration
	errs atomic.Int64
	n    atomic.Int64
}

func (r *result) record(start time.Time, ok bool) {
	r.n.Add(1)
	if !ok {
		r.errs.Add(1)
	}
	d := time.Since(start)
	r.mu.Lock()
	r.lat = append(r.lat, d)
	r.mu.Unlock()
}

func (r *result) print(name string, elapsed time.Duration) {
	sort.Slice(r.lat, func(i, j int) bool { return r.lat[i] < r.lat[j] })
	pct := func(p float64) time.Duration {
		if len(r.lat) == 0 {
			return 0
		}
		return r.lat[int(p*float64(len(r.lat)-1))]
	}
	n := r.n.Load()
	er := 0.0
	if n > 0 {
		er = 100 * float64(r.errs.Load()) / float64(n)
	}
	fmt.Printf("%-8s n=%-7d rps=%-8.0f p50=%-10v p95=%-10v p99=%-10v err=%.2f%%\n",
		name, n, float64(n)/elapsed.Seconds(), pct(.50).Round(time.Microsecond),
		pct(.95).Round(time.Microsecond), pct(.99).Round(time.Microsecond), er)
}

func do(method, url string, body io.Reader, ct string) (int, []byte, error) {
	req, _ := http.NewRequest(method, url, body)
	if ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	resp, err := client.Do(req)
	if err != nil {
		fail(method + " transport: " + trimErr(err))
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		fail(fmt.Sprintf("%s %s read body after %d of %d bytes: %s", method, route(url), len(b), resp.ContentLength, trimErr(err)))
	} else if resp.StatusCode >= 400 {
		fail(fmt.Sprintf("%s status %d", method, resp.StatusCode))
	}
	return resp.StatusCode, b, err
}

// route reduces a URL to its route shape, e.g. /albums/{id}/photos.
func route(url string) string {
	parts := strings.Split(strings.TrimPrefix(url, *base), "/")
	for i := range parts {
		if i >= 2 && parts[i] != "photos" {
			parts[i] = "{id}"
		}
	}
	return strings.Join(parts, "/")
}

// trimErr drops the URL so identical failures group together.
func trimErr(err error) string {
	s := err.Error()
	if i := strings.LastIndex(s, ": "); i >= 0 {
		return s[i+2:]
	}
	return s
}

func putAlbum(id string) bool {
	body := fmt.Sprintf(`{"album_id":%q,"title":"load","description":"generated","owner":"load@test"}`, id)
	code, _, err := do("PUT", *base+"/albums/"+id, strings.NewReader(body), "application/json")
	return err == nil && (code == 200 || code == 201)
}

func multipartBody(data []byte) (*bytes.Buffer, string) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile("photo", "p.jpg")
	fw.Write(data)
	mw.Close()
	return &buf, mw.FormDataContentType()
}

// uploadAndWait uploads a photo and polls until it is completed.
func uploadAndWait(album string, data []byte) bool {
	body, ct := multipartBody(data)
	code, b, err := do("POST", *base+"/albums/"+album+"/photos", body, ct)
	if err != nil || code != 202 {
		return false
	}
	var a struct {
		PhotoID string `json:"photo_id"`
	}
	json.Unmarshal(b, &a)
	for i := 0; i < 2000; i++ {
		code, b, err := do("GET", *base+"/albums/"+album+"/photos/"+a.PhotoID, nil, "")
		if err != nil || code != 200 {
			return false
		}
		if bytes.Contains(b, []byte(`"completed"`)) {
			return true
		}
		if bytes.Contains(b, []byte(`"failed"`)) {
			return false
		}
		time.Sleep(5 * time.Millisecond)
	}
	return false
}

func run(name string, op func(worker int) bool) {
	r := &result{}
	deadline := time.Now().Add(*dur)
	start := time.Now()
	var wg sync.WaitGroup
	for w := 0; w < *conc; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for time.Now().Before(deadline) {
				t := time.Now()
				r.record(t, op(w))
			}
		}(w)
	}
	wg.Wait()
	r.print(name, time.Since(start))
	reasonMu.Lock()
	for k, v := range reasons {
		fmt.Printf("    error x%d: %s\n", v, k)
	}
	clear(reasons)
	reasonMu.Unlock()
}

func main() {
	flag.Parse()
	small := make([]byte, 64<<10)
	rand.Read(small)
	albums := make([]string, *conc)
	for i := range albums {
		albums[i] = uuid()
		if !putAlbum(albums[i]) {
			fmt.Fprintln(os.Stderr, "setup: cannot create album at", *base)
			os.Exit(1)
		}
	}
	want := func(s string) bool { return *scen == "all" || *scen == s }
	if want("put") {
		run("put", func(int) bool { return putAlbum(uuid()) })
	}
	if want("upload") {
		run("upload", func(w int) bool { return uploadAndWait(albums[w], small) })
	}
	if want("mixed") {
		var i atomic.Int64
		run("mixed", func(w int) bool {
			switch i.Add(1) % 10 {
			case 0:
				return putAlbum(albums[w])
			case 1:
				code, _, err := do("GET", *base+"/albums", nil, "")
				return err == nil && code == 200
			default:
				code, _, err := do("GET", *base+"/albums/"+albums[w], nil, "")
				return err == nil && code == 200
			}
		})
	}
	if want("big") {
		big := make([]byte, *bigMB<<20)
		rand.Read(big)
		run("big", func(w int) bool { return uploadAndWait(albums[w], big) })
	}
}
