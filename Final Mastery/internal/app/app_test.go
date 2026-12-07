package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

var client = &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 200}, Timeout: 30 * time.Second}

type env struct {
	t   *testing.T
	st  *Store
	srv *httptest.Server
	dir string
}

func newEnv(t *testing.T, dir string, cfg Config) *env {
	t.Helper()
	if dir == "" {
		dir = t.TempDir()
	}
	cfg.DataDir = dir
	st, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(st)
	st.SetBaseURL(srv.URL)
	e := &env{t, st, srv, dir}
	t.Cleanup(e.close)
	return e
}

func (e *env) close() {
	if e.srv != nil {
		e.srv.Close()
		e.st.Close()
		e.srv = nil
	}
}

func (e *env) do(method, path string, body io.Reader, ct string) (int, []byte) {
	e.t.Helper()
	url := path
	if !strings.HasPrefix(path, "http") {
		url = e.srv.URL + path
	}
	req, _ := http.NewRequest(method, url, body)
	if ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	resp, err := client.Do(req)
	if err != nil {
		e.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 204 && len(b) > 0 && !strings.HasPrefix(path, e.srv.URL+"/files/") && !strings.Contains(url, "/files/") {
		if !json.Valid(b) {
			e.t.Errorf("%s %s: non-JSON body %q", method, path, b)
		}
	}
	return resp.StatusCode, b
}

func (e *env) putAlbum(id string) {
	e.t.Helper()
	code, b := e.do("PUT", "/albums/"+id, strings.NewReader(fmt.Sprintf(
		`{"album_id":%q,"title":"t","description":"d","owner":"o"}`, id)), "application/json")
	if code != 201 && code != 200 {
		e.t.Fatalf("put album: %d %s", code, b)
	}
}

func multipartBody(field string, data []byte) (io.Reader, string) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	mw.WriteField("caption", "hello")
	if field != "" {
		fw, _ := mw.CreateFormFile(field, "p.jpg")
		fw.Write(data)
	}
	mw.Close()
	return &buf, mw.FormDataContentType()
}

type accepted struct {
	PhotoID string `json:"photo_id"`
	Seq     int64  `json:"seq"`
	Status  string `json:"status"`
}

type photoStatus struct {
	PhotoID string `json:"photo_id"`
	AlbumID string `json:"album_id"`
	Seq     *int64 `json:"seq"`
	Status  string `json:"status"`
	URL     string `json:"url"`
}

func (e *env) upload(album string, data []byte) accepted {
	e.t.Helper()
	body, ct := multipartBody("photo", data)
	code, b := e.do("POST", "/albums/"+album+"/photos", body, ct)
	if code != 202 {
		e.t.Fatalf("upload: %d %s", code, b)
	}
	var a accepted
	json.Unmarshal(b, &a)
	if a.Status != "processing" || a.Seq < 1 || a.PhotoID == "" {
		e.t.Fatalf("bad accepted %s", b)
	}
	return a
}

func (e *env) photo(album, pid string) (int, photoStatus) {
	code, b := e.do("GET", "/albums/"+album+"/photos/"+pid, nil, "")
	var p photoStatus
	json.Unmarshal(b, &p)
	return code, p
}

func (e *env) waitCompleted(album, pid string) photoStatus {
	e.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		code, p := e.photo(album, pid)
		if code != 200 {
			e.t.Fatalf("photo %s: %d", pid, code)
		}
		if p.Seq == nil {
			e.t.Fatalf("seq missing at status %s", p.Status)
		}
		if p.Status == "completed" {
			if p.URL == "" {
				e.t.Fatal("completed without url")
			}
			return p
		}
		if p.Status == "failed" {
			e.t.Fatalf("photo failed")
		}
		time.Sleep(5 * time.Millisecond)
	}
	e.t.Fatalf("photo %s never completed", pid)
	return photoStatus{}
}

func TestHealthAndRouting(t *testing.T) {
	e := newEnv(t, "", Config{Workers: 2, HealthDrain: true})
	code, b := e.do("GET", "/health", nil, "")
	if code != 200 || string(b) != `{"status":"ok"}` {
		t.Fatalf("health %d %s", code, b)
	}
	for _, c := range []struct {
		m, p string
		code int
	}{
		{"GET", "/nope", 404}, {"POST", "/health", 405}, {"DELETE", "/albums", 405},
		{"POST", "/albums/x", 405}, {"GET", "/albums/x/photos", 405}, {"PUT", "/albums/x/photos/y", 405},
		{"GET", "/albums/x/bogus", 404}, {"GET", "/albums//photos", 404},
	} {
		if code, _ := e.do(c.m, c.p, nil, ""); code != c.code {
			t.Errorf("%s %s = %d want %d", c.m, c.p, code, c.code)
		}
	}
}

func TestAlbums(t *testing.T) {
	e := newEnv(t, "", Config{Workers: 2})
	id := "a1b2c3d4-e5f6-7890-abcd-ef1234567890"
	body := `{"album_id":"` + id + `","title":"My Summer Trip","description":"Photos from Cancun","owner":"student@northeastern.edu"}`
	code, b := e.do("PUT", "/albums/"+id, strings.NewReader(body), "application/json")
	if code != 201 {
		t.Fatalf("create %d", code)
	}
	var got map[string]string
	json.Unmarshal(b, &got)
	want := map[string]string{"album_id": id, "title": "My Summer Trip", "description": "Photos from Cancun", "owner": "student@northeastern.edu"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %v", got)
	}
	if code, _ = e.do("PUT", "/albums/"+id, strings.NewReader(body), "application/json"); code != 200 {
		t.Fatalf("idempotent put %d", code)
	}
	upd := strings.Replace(body, "My Summer Trip", "Renamed", 1)
	code, b = e.do("PUT", "/albums/"+id, strings.NewReader(upd), "application/json")
	if code != 200 || !strings.Contains(string(b), "Renamed") {
		t.Fatalf("update %d %s", code, b)
	}
	code, b = e.do("GET", "/albums/"+id, nil, "")
	json.Unmarshal(b, &got)
	if code != 200 || got["title"] != "Renamed" || got["owner"] != want["owner"] {
		t.Fatalf("get %d %s", code, b)
	}
	code, b = e.do("GET", "/albums/00000000-0000-0000-0000-000000000000", nil, "")
	if code != 404 || string(b) != `{"error":"not found"}` {
		t.Fatalf("missing %d %s", code, b)
	}
	// Path ID is authoritative over a mismatched body ID.
	other := "11111111-2222-3333-4444-555555555555"
	code, b = e.do("PUT", "/albums/"+other, strings.NewReader(body), "application/json")
	json.Unmarshal(b, &got)
	if code != 201 || got["album_id"] != other {
		t.Fatalf("mismatch %d %s", code, b)
	}
	for _, bad := range []string{``, `{`, `not json`, `[]`, `{"title":"x","description":"d","owner":"o"}`,
		`{"album_id":"` + id + `","description":"d","owner":"o"}`, `{"album_id":"` + id + `","title":1,"description":"d","owner":"o"}`} {
		if code, _ := e.do("PUT", "/albums/"+id, strings.NewReader(bad), "application/json"); code != 400 {
			t.Errorf("bad body %q -> %d", bad, code)
		}
	}
	code, b = e.do("GET", "/albums", nil, "")
	var list []map[string]string
	if err := json.Unmarshal(b, &list); code != 200 || err != nil || len(list) != 2 {
		t.Fatalf("list %d %s", code, b)
	}
}

func TestListManyAlbums(t *testing.T) {
	e := newEnv(t, "", Config{})
	const n = 5000
	for i := 0; i < n; i++ {
		e.st.PutAlbum(fmt.Sprintf("alb-%05d", i), "t", "d", "o")
		if i%1000 == 0 {
			e.st.ListJSON() // interleave cache rebuilds with inserts
		}
	}
	_, b := e.do("GET", "/albums", nil, "")
	var list []map[string]string
	json.Unmarshal(b, &list)
	if len(list) != n || list[0]["album_id"] != "alb-00000" || list[n-1]["album_id"] != fmt.Sprintf("alb-%05d", n-1) {
		t.Fatalf("list len %d", len(list))
	}
}

func TestPhotoLifecycle(t *testing.T) {
	e := newEnv(t, "", Config{Workers: 2, HealthDrain: true})
	album, other := "album-1", "album-2"
	e.putAlbum(album)
	e.putAlbum(other)

	body, ct := multipartBody("photo", []byte("x"))
	if code, _ := e.do("POST", "/albums/unknown/photos", body, ct); code != 404 {
		t.Errorf("unknown album %d", code)
	}
	body, ct = multipartBody("", nil)
	if code, _ := e.do("POST", "/albums/"+album+"/photos", body, ct); code != 400 {
		t.Errorf("missing photo part %d", code)
	}
	body, ct = multipartBody("file", []byte("x"))
	if code, _ := e.do("POST", "/albums/"+album+"/photos", body, ct); code != 400 {
		t.Errorf("wrong field name %d", code)
	}
	if code, _ := e.do("POST", "/albums/"+album+"/photos", strings.NewReader("{}"), "application/json"); code != 400 {
		t.Errorf("non multipart %d", code)
	}
	if code, _ := e.do("POST", "/albums/"+album+"/photos", strings.NewReader("garbage"), "multipart/form-data; boundary=zzz"); code != 400 {
		t.Errorf("malformed multipart %d", code)
	}

	data := bytes.Repeat([]byte("photo-bytes-"), 50000)
	a := e.upload(album, data)
	if a.Seq != 1 {
		t.Fatalf("first seq %d", a.Seq)
	}
	p := e.waitCompleted(album, a.PhotoID)
	if *p.Seq != 1 || p.AlbumID != album || p.PhotoID != a.PhotoID {
		t.Fatalf("status %+v", p)
	}
	code, got := e.do("GET", p.URL, nil, "")
	if code != 200 || !bytes.Equal(got, data) {
		t.Fatalf("fetch url %d len %d", code, len(got))
	}
	if code, _ := e.photo(other, a.PhotoID); code != 404 {
		t.Errorf("wrong album get %d", code)
	}
	if code, _ := e.do("GET", "/albums/"+album+"/photos/nope", nil, ""); code != 404 {
		t.Errorf("missing photo %d", code)
	}
	if code, _ := e.do("GET", "/files/../../etc/passwd", nil, ""); code != 404 {
		t.Errorf("traversal %d", code)
	}
	if code, _ := e.do("GET", "/files/"+album+"/..%2f..%2falbum.db", nil, ""); code != 404 {
		t.Errorf("encoded traversal %d", code)
	}
	if a2 := e.upload(album, []byte("second")); a2.Seq != 2 {
		t.Fatalf("second seq %d", a2.Seq)
	}
	if a3 := e.upload(other, []byte("other")); a3.Seq != 1 {
		t.Fatalf("other album seq %d", a3.Seq)
	}
	if code, _ := e.do("DELETE", "/albums/"+album+"/photos/"+a.PhotoID, nil, ""); code != 204 {
		t.Fatalf("delete %d", code)
	}
	if code, _ := e.photo(album, a.PhotoID); code != 404 {
		t.Errorf("get after delete %d", code)
	}
	if code, _ := e.do("GET", p.URL, nil, ""); code != 404 {
		t.Errorf("url after delete %d", code)
	}
	if a4 := e.upload(album, []byte("third")); a4.Seq != 3 {
		t.Fatalf("seq reused after delete: %d", a4.Seq)
	}
}

func TestSeqStress(t *testing.T) {
	e := newEnv(t, "", Config{Workers: 8})
	albums := []string{"single"}
	for i := 0; i < 10; i++ {
		albums = append(albums, fmt.Sprintf("multi-%d", i))
	}
	for _, a := range albums {
		e.putAlbum(a)
	}
	var mu sync.Mutex
	seqs := map[string][]int64{}
	var wg sync.WaitGroup
	for i := 0; i < 600; i++ {
		album := "single"
		if i >= 300 {
			album = albums[1+i%10]
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			a := e.upload(album, []byte("img"))
			mu.Lock()
			seqs[album] = append(seqs[album], a.Seq)
			mu.Unlock()
		}()
	}
	wg.Wait()
	for album, s := range seqs {
		sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
		for i, v := range s {
			if v != int64(i+1) {
				t.Fatalf("album %s seqs not 1..%d: %v", album, len(s), s)
			}
		}
	}
	if len(seqs["single"]) != 300 {
		t.Fatalf("single album got %d", len(seqs["single"]))
	}
}

func (e *env) assertGone(album, pid string) {
	e.t.Helper()
	if code, _ := e.photo(album, pid); code != 404 {
		e.t.Errorf("photo %s still visible: %d", pid, code)
	}
	if code, _ := e.do("GET", "/files/"+album+"/"+pid, nil, ""); code != 404 {
		e.t.Errorf("file url for %s: %d", pid, code)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && e.st.Pending() > 0 {
		time.Sleep(5 * time.Millisecond)
	}
	for _, p := range []string{e.st.tmpPath(album, pid), e.st.finalPath(album, pid)} {
		if fileExists(p) {
			e.t.Errorf("file left behind: %s", filepath.Base(p))
		}
	}
}

func TestDeleteRaces(t *testing.T) {
	e := newEnv(t, "", Config{Workers: 4, ProcessDelay: 50 * time.Millisecond})
	album := "race"
	e.putAlbum(album)
	e.putAlbum("elsewhere")

	// Immediately after POST.
	for i := 0; i < 20; i++ {
		a := e.upload(album, []byte("img"))
		if code, _ := e.do("DELETE", "/albums/"+album+"/photos/"+a.PhotoID, nil, ""); code != 204 {
			t.Fatalf("delete after post %d", code)
		}
		e.assertGone(album, a.PhotoID)
	}
	// During processing (worker sleeping before rename).
	a := e.upload(album, []byte("img"))
	time.Sleep(20 * time.Millisecond)
	if _, p := e.photo(album, a.PhotoID); p.Status != "processing" {
		t.Fatalf("expected processing, got %s", p.Status)
	}
	if code, _ := e.do("DELETE", "/albums/"+album+"/photos/"+a.PhotoID, nil, ""); code != 204 {
		t.Fatalf("delete during processing")
	}
	e.assertGone(album, a.PhotoID)

	// Completed photo: wrong album, then twice in a row.
	a = e.upload(album, []byte("img"))
	p := e.waitCompleted(album, a.PhotoID)
	if code, _ := e.do("DELETE", "/albums/elsewhere/photos/"+a.PhotoID, nil, ""); code != 404 {
		t.Fatalf("wrong album delete %d", code)
	}
	if code, _ := e.do("GET", p.URL, nil, ""); code != 200 {
		t.Fatalf("wrong-album delete removed file")
	}
	if code, _ := e.do("DELETE", "/albums/"+album+"/photos/"+a.PhotoID, nil, ""); code != 204 {
		t.Fatalf("first delete")
	}
	if code, _ := e.do("DELETE", "/albums/"+album+"/photos/"+a.PhotoID, nil, ""); code != 404 {
		t.Fatalf("second delete should be 404")
	}
	if code, _ := e.do("GET", p.URL, nil, ""); code != 404 {
		t.Fatalf("url after delete")
	}
	e.assertGone(album, a.PhotoID)

	// Concurrent deletes of the same photo: exactly one 204.
	a = e.upload(album, []byte("img"))
	var wg sync.WaitGroup
	var mu sync.Mutex
	codes := map[int]int{}
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, _ := e.do("DELETE", "/albums/"+album+"/photos/"+a.PhotoID, nil, "")
			mu.Lock()
			codes[c]++
			mu.Unlock()
		}()
	}
	wg.Wait()
	if codes[204] != 1 || codes[404] != 9 {
		t.Fatalf("concurrent deletes %v", codes)
	}
	e.assertGone(album, a.PhotoID)
}

func TestRestartRecovery(t *testing.T) {
	dir := t.TempDir()
	e := newEnv(t, dir, Config{Workers: 0}) // no workers: photos stay processing
	e.putAlbum("persist")
	var ids []string
	for i := 0; i < 5; i++ {
		ids = append(ids, e.upload("persist", []byte(fmt.Sprintf("img-%d", i))).PhotoID)
	}
	if _, p := e.photo("persist", ids[0]); p.Status != "processing" {
		t.Fatalf("want processing before restart, got %s", p.Status)
	}
	deleted := e.upload("persist", []byte("gone")).PhotoID
	e.do("DELETE", "/albums/persist/photos/"+deleted, nil, "")
	// Lose one temp file to simulate an interrupted write.
	os.Remove(e.st.tmpPath("persist", ids[4]))
	e.close() // "crash": workers stop, queued jobs are dropped

	e2 := newEnv(t, dir, Config{Workers: 4})
	for _, id := range ids[:4] {
		e2.waitCompleted("persist", id)
	}
	if _, p := e2.photo("persist", ids[4]); p.Status != "failed" {
		t.Fatalf("photo without tmp file: %s", p.Status)
	}
	if code, _ := e2.photo("persist", deleted); code != 404 {
		t.Fatalf("deleted photo resurrected")
	}
	if a := e2.upload("persist", []byte("after")); a.Seq != 7 {
		t.Fatalf("seq after restart %d, want 7", a.Seq)
	}
	_, b := e2.do("GET", "/albums", nil, "")
	if !strings.Contains(string(b), `"persist"`) {
		t.Fatalf("album lost: %s", b)
	}
	for _, id := range ids[:4] {
		if _, p := e2.photo("persist", id); p.Status == "processing" {
			t.Fatalf("photo stuck processing")
		}
	}
}

func TestHealthDrain(t *testing.T) {
	e := newEnv(t, "", Config{Workers: 2, HealthDrain: true, ProcessDelay: 100 * time.Millisecond})
	e.putAlbum("d")
	a := e.upload("d", []byte("x"))
	if code, _ := e.do("GET", "/health", nil, ""); code != 200 {
		t.Fatal("health")
	}
	if _, p := e.photo("d", a.PhotoID); p.Status != "completed" {
		t.Fatalf("health did not drain: %s", p.Status)
	}
}

func (e *env) staged(pid string) bool {
	sh := e.st.shard(pid)
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	p, ok := sh.m[pid]
	return ok && p.Staged
}

func (e *env) waitMoved(pid string) {
	e.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if !e.staged(pid) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	e.t.Fatalf("photo %s never moved to disk", pid)
}

func TestStagedLifecycle(t *testing.T) {
	e := newEnv(t, "", Config{Workers: 2, StageDir: t.TempDir(), MigrateDelay: 100 * time.Millisecond})
	e.putAlbum("st")
	data := bytes.Repeat([]byte("staged"), 100000)
	a := e.upload("st", data)
	p := e.waitCompleted("st", a.PhotoID)
	if !e.staged(a.PhotoID) || !fileExists(e.st.finalPathAt(true, "st", a.PhotoID)) {
		t.Fatal("expected completed photo to be served from the stage dir")
	}
	if code, got := e.do("GET", p.URL, nil, ""); code != 200 || !bytes.Equal(got, data) {
		t.Fatalf("staged url %d", code)
	}
	e.waitMoved(a.PhotoID)
	if fileExists(e.st.finalPathAt(true, "st", a.PhotoID)) || !fileExists(e.st.finalPath("st", a.PhotoID)) {
		t.Fatal("file not moved to disk")
	}
	if code, got := e.do("GET", p.URL, nil, ""); code != 200 || !bytes.Equal(got, data) {
		t.Fatalf("url after move %d", code)
	}
	if code, _ := e.do("DELETE", "/albums/st/photos/"+a.PhotoID, nil, ""); code != 204 {
		t.Fatal("delete")
	}
	e.assertGone("st", a.PhotoID)

	// Delete while the photo is still on the tmpfs, and while it is being moved.
	for _, wait := range []time.Duration{0, 110 * time.Millisecond} {
		a := e.upload("st", data)
		e.waitCompleted("st", a.PhotoID)
		time.Sleep(wait)
		if code, _ := e.do("DELETE", "/albums/st/photos/"+a.PhotoID, nil, ""); code != 204 {
			t.Fatal("delete staged")
		}
		time.Sleep(200 * time.Millisecond) // let the mover finish
		e.assertGone("st", a.PhotoID)
		for _, f := range []string{e.st.finalPathAt(true, "st", a.PhotoID), e.st.movePath("st", a.PhotoID)} {
			if fileExists(f) {
				t.Fatalf("left behind %s", filepath.Base(f))
			}
		}
	}
}

func TestStageFullFallsBackToDisk(t *testing.T) {
	e := newEnv(t, "", Config{Workers: 2, StageDir: t.TempDir()})
	e.putAlbum("full")
	e.st.stageMu.Lock()
	e.st.stageInUse = 1 << 62 // pretend the tmpfs is full
	e.st.stageMu.Unlock()
	a := e.upload("full", []byte("disk"))
	e.waitCompleted("full", a.PhotoID)
	if e.staged(a.PhotoID) || !fileExists(e.st.finalPath("full", a.PhotoID)) {
		t.Fatal("expected disk fallback")
	}
}

func TestStagedRestart(t *testing.T) {
	dir, stage := t.TempDir(), t.TempDir()
	e := newEnv(t, dir, Config{Workers: 2, StageDir: stage, MigrateWorkers: -1}) // movers off
	e.putAlbum("r")
	a := e.upload("r", []byte("keep"))
	e.waitCompleted("r", a.PhotoID)
	b := e.upload("r", []byte("lost"))
	e.waitCompleted("r", b.PhotoID)
	os.Remove(e.st.finalPathAt(true, "r", b.PhotoID)) // tmpfs lost this one (reboot)
	e.close()

	e2 := newEnv(t, dir, Config{Workers: 2, StageDir: stage})
	e2.waitMoved(a.PhotoID)
	p := e2.waitCompleted("r", a.PhotoID)
	if code, got := e2.do("GET", p.URL, nil, ""); code != 200 || string(got) != "keep" {
		t.Fatalf("recovered url %d %q", code, got)
	}
	if _, p := e2.photo("r", b.PhotoID); p.Status != "failed" {
		t.Fatalf("lost staged file should be failed, got %s", p.Status)
	}
}

func TestAccessLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "access.log")
	e := newEnv(t, "", Config{Workers: 1, AccessLog: path})
	e.putAlbum("log")
	e.do("GET", "/albums/nope", nil, "")
	e.close()
	b, _ := os.ReadFile(path)
	if !strings.Contains(string(b), "PUT /albums/{id} 201") || !strings.Contains(string(b), "GET /albums/{id} 404") {
		t.Fatalf("access log: %q", b)
	}
}

func TestConnClose(t *testing.T) {
	e := newEnv(t, "", Config{Workers: 1, ConnClose: true})
	resp, err := http.Get(e.srv.URL + "/health")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if !resp.Close { // the client moves "Connection: close" into resp.Close
		t.Fatal("want Connection: close")
	}
	e2 := newEnv(t, "", Config{Workers: 1})
	resp, err = http.Get(e2.srv.URL + "/health")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.Close {
		t.Fatal("keep-alive expected when ConnClose is off")
	}
}

func TestAccessLogPath(t *testing.T) {
	for v, want := range map[string]string{"": "", "0": "", "false": "", "off": "", "1": "/d/access.log", "true": "/d/access.log", "TRUE": "/d/access.log", "/x/a.log": "/x/a.log"} {
		if got := AccessLogPath(v, "/d"); got != want {
			t.Errorf("AccessLogPath(%q) = %q, want %q", v, got, want)
		}
	}
}
