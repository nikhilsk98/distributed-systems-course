package app

import (
	"bufio"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// stageMargin is the free space always left on the staging tmpfs.
const stageMargin = 64 << 20

func (s *Store) tmpPathAt(staged bool, albumID, photoID string) string {
	if staged {
		return filepath.Join(s.cfg.StageDir, albumID, photoID+".tmp")
	}
	return s.tmpPath(albumID, photoID)
}

func (s *Store) finalPathAt(staged bool, albumID, photoID string) string {
	if staged {
		return filepath.Join(s.cfg.StageDir, albumID, photoID)
	}
	return s.finalPath(albumID, photoID)
}

func (s *Store) movePath(albumID, photoID string) string {
	return s.finalPath(albumID, photoID) + ".mig"
}

func (s *Store) stagedFileExists(albumID, photoID string) bool {
	return s.cfg.StageDir != "" &&
		(fileExists(s.tmpPathAt(true, albumID, photoID)) || fileExists(s.finalPathAt(true, albumID, photoID)))
}

// removeFiles deletes every place a photo's bytes can live.
func (s *Store) removeFiles(albumID, photoID string) {
	os.Remove(s.tmpPath(albumID, photoID))
	os.Remove(s.finalPath(albumID, photoID))
	if s.cfg.StageDir != "" {
		os.Remove(s.tmpPathAt(true, albumID, photoID))
		os.Remove(s.finalPathAt(true, albumID, photoID))
		os.Remove(s.movePath(albumID, photoID))
	}
}

// reserveStage decides whether an upload of n bytes goes to the tmpfs. It
// accounts for uploads still streaming so concurrent uploads cannot overfill it.
func (s *Store) reserveStage(n int64) bool {
	if s.cfg.StageDir == "" || n <= 0 {
		return false
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(s.cfg.StageDir, &st); err != nil {
		return false
	}
	free := int64(uint64(st.Bavail) * uint64(st.Bsize))
	s.stageMu.Lock()
	defer s.stageMu.Unlock()
	if free-s.stageInUse-n < stageMargin {
		return false
	}
	s.stageInUse += n
	return true
}

func (s *Store) releaseStage(n int64) {
	s.stageMu.Lock()
	s.stageInUse -= n
	s.stageMu.Unlock()
}

func (s *Store) enqueueMove(j job) {
	if s.moves == nil {
		return
	}
	select {
	case s.moves <- j:
	default:
		log.Printf("move queue full; %s stays on tmpfs", j.photoID)
	}
}

func (s *Store) mover() {
	defer s.wwg.Done()
	for {
		select {
		case <-s.stop:
			return
		case j := <-s.moves:
			s.move(j)
		}
	}
}

// move copies a completed photo from the tmpfs to disk, then switches the
// record to the disk copy. Like the worker, it re-checks the record under the
// shard lock so a concurrent delete always wins.
func (s *Store) move(j job) {
	if s.cfg.MigrateDelay > 0 {
		time.Sleep(s.cfg.MigrateDelay)
	}
	src, dst, tmp := s.finalPathAt(true, j.albumID, j.photoID), s.finalPath(j.albumID, j.photoID), s.movePath(j.albumID, j.photoID)
	if err := copyFile(src, tmp); err != nil {
		os.Remove(tmp)
		if !os.IsNotExist(err) {
			log.Printf("move %s: %v", j.photoID, err)
		}
		return
	}
	if err := os.Rename(tmp, dst); err != nil {
		os.Remove(tmp)
		return
	}
	sh := s.shard(j.photoID)
	sh.mu.Lock()
	p, ok := sh.m[j.photoID]
	moved := ok && p.AlbumID == j.albumID && p.Staged
	if moved {
		p.Staged = false
	}
	sh.mu.Unlock()
	if !moved {
		os.Remove(dst) // deleted while moving
	}
	os.Remove(src)
	if moved {
		s.persistPhoto(j.photoID)
	}
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	bp := bufPool.Get().(*[]byte)
	_, err = io.CopyBuffer(struct{ io.Writer }{out}, in, *bp)
	bufPool.Put(bp)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return err
}

// recoverStaged runs at startup: completed photos whose bytes are only on the
// tmpfs are queued for a move; completed photos whose bytes are gone (tmpfs
// lost on reboot) are marked failed rather than advertising a dead url.
func (s *Store) recoverStaged() {
	for i := range s.shards {
		sh := &s.shards[i]
		for _, p := range sh.m {
			if p.Status != StatusCompleted || fileExists(s.finalPath(p.AlbumID, p.ID)) {
				continue
			}
			if fileExists(s.finalPathAt(true, p.AlbumID, p.ID)) {
				p.Staged = true
				s.enqueueMove(job{p.AlbumID, p.ID, time.Now(), true})
			} else {
				p.Status = StatusFailed
				s.persistPhoto(p.ID)
			}
		}
	}
}

// ---- access log ----

// AccessLogPath resolves the ACCESS_LOG setting: "1" or "true" enables the log
// at dataDir/access.log, an absolute path enables it there, and anything else
// ("", "0", "false", ...) disables it.
func AccessLogPath(v, dataDir string) string {
	switch {
	case v == "1" || strings.EqualFold(v, "true"):
		return filepath.Join(dataDir, "access.log")
	case filepath.IsAbs(v):
		return v
	}
	return ""
}

type accessLog struct {
	ch   chan string
	done chan struct{}
}

func openAccessLog(path string) (*accessLog, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	a := &accessLog{ch: make(chan string, 1<<16), done: make(chan struct{})}
	go func() {
		defer close(a.done)
		w := bufio.NewWriterSize(f, 256<<10)
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case line, ok := <-a.ch:
				if !ok {
					w.Flush()
					f.Close()
					return
				}
				w.WriteString(line)
			case <-t.C:
				w.Flush()
			}
		}
	}()
	return a, nil
}

func (a *accessLog) close() {
	close(a.ch)
	<-a.done
}

// record never blocks the request: lines are dropped if the writer lags.
func (a *accessLog) record(r *http.Request, start time.Time, code int) {
	line := fmt.Sprintf("%d %d %s %s %d %d %s\n", start.UnixMilli(), time.Since(start).Milliseconds(),
		r.Method, routeShape(r.URL.Path), code, r.ContentLength, r.RemoteAddr)
	select {
	case a.ch <- line:
	default:
	}
}

func routeShape(p string) string {
	parts := strings.Split(p, "/")
	for i := range parts {
		if i >= 2 && parts[i] != "photos" {
			parts[i] = "{id}"
		}
	}
	return strings.Join(parts, "/")
}

type statusWriter struct {
	http.ResponseWriter
	code int
}

func (w *statusWriter) WriteHeader(c int) {
	if w.code == 0 {
		w.code = c
	}
	w.ResponseWriter.WriteHeader(c)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.code == 0 {
		w.code = 200
	}
	return w.ResponseWriter.Write(b)
}

// ReadFrom keeps the sendfile fast path for http.ServeContent.
func (w *statusWriter) ReadFrom(r io.Reader) (int64, error) {
	if w.code == 0 {
		w.code = 200
	}
	return io.Copy(w.ResponseWriter, r)
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
