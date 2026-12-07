// Package app implements the Album Store service: in-memory state that serves
// every request, a worker pool that finalizes uploads, and an asynchronous
// SQLite persister used for durability and crash recovery.
package app

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"
)

const (
	StatusProcessing = "processing"
	StatusCompleted  = "completed"
	StatusFailed     = "failed"
	numShards        = 64
)

var safeID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// Config controls the store. Zero values get sensible defaults in New.
type Config struct {
	DataDir         string
	BaseURL         string
	Workers         int // 0 means no workers (used by tests to freeze processing)
	QueueSize       int
	PersistBatch    int
	PersistInterval time.Duration
	HealthDrain     bool
	ProcessDelay    time.Duration // test hook: sleep before finalizing a photo
	// StageDir, when set, is a tmpfs mount. Uploads are written there (if it
	// has room) so the accept and complete path never waits on EBS; a mover
	// copies completed photos to DataDir in the background.
	StageDir       string
	MigrateWorkers int           // movers from StageDir to disk (default 2; <0 disables)
	MigrateDelay   time.Duration // test hook: sleep before moving a photo to disk
	AccessLog      string        // optional path for a per-request access log
	ConnClose      bool          // send "Connection: close" so the server closes every connection first
}

// Album is an album record plus its per-album sequence counter.
type Album struct {
	ID, Title, Description, Owner string // guarded by Store.mu
	CreatedAt                     int64
	json                          []byte // guarded by Store.mu

	seqMu sync.Mutex
	seq   int64

	dirOnce sync.Once
	dirErr  error
}

// Photo is a photo record. Fields are guarded by its shard lock.
type Photo struct {
	ID, AlbumID string
	Seq         int64
	Status      string
	Staged      bool // file currently lives in StageDir
	CreatedAt   int64
}

type shard struct {
	mu sync.RWMutex
	m  map[string]*Photo
}

type job struct {
	albumID, photoID string
	queued           time.Time
	staged           bool // the upload was written to StageDir
}

// Store holds all state.
type Store struct {
	cfg Config

	mu        sync.RWMutex
	albums    map[string]*Album
	order     []*Album
	listCache []byte

	shards [numShards]shard

	jobs    chan job
	pending atomic.Int64

	// Dirty sets: records whose current state must be written to SQLite.
	// Unbounded and deduplicated, so the request path never blocks on disk.
	dirtyMu     sync.Mutex
	dirtyAlbums map[string]struct{}
	dirtyPhotos map[string]struct{}
	notify      chan struct{}
	pstop       chan struct{}
	db          *sql.DB

	stop chan struct{}
	wwg  sync.WaitGroup

	stageMu    sync.Mutex
	stageInUse int64 // bytes reserved by uploads currently streaming to StageDir
	moves      chan job
	access     *accessLog
	pwg        sync.WaitGroup
}

// New opens (or creates) the store under cfg.DataDir, loads state from SQLite,
// starts the persister and workers, and re-enqueues interrupted photos.
func New(cfg Config) (*Store, error) {
	if cfg.DataDir == "" {
		cfg.DataDir = "data"
	}
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = 10000
	}
	if cfg.PersistBatch <= 0 {
		cfg.PersistBatch = 500
	}
	if cfg.PersistInterval <= 0 {
		cfg.PersistInterval = 10 * time.Millisecond
	}
	if err := os.MkdirAll(filepath.Join(cfg.DataDir, "photos"), 0o755); err != nil {
		return nil, err
	}
	dsn := "file:" + filepath.Join(cfg.DataDir, "album.db") +
		"?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`
CREATE TABLE IF NOT EXISTS albums(album_id TEXT PRIMARY KEY, title TEXT, description TEXT, owner TEXT, photo_count INTEGER NOT NULL DEFAULT 0, created_at INTEGER);
CREATE TABLE IF NOT EXISTS photos(photo_id TEXT PRIMARY KEY, album_id TEXT NOT NULL, seq INTEGER NOT NULL, status TEXT NOT NULL, url TEXT, file_path TEXT, created_at INTEGER, UNIQUE(album_id, seq));
CREATE INDEX IF NOT EXISTS idx_photos_album ON photos(album_id);`); err != nil {
		db.Close()
		return nil, err
	}
	s := &Store{
		cfg:         cfg,
		albums:      make(map[string]*Album),
		jobs:        make(chan job, cfg.QueueSize),
		dirtyAlbums: make(map[string]struct{}),
		dirtyPhotos: make(map[string]struct{}),
		notify:      make(chan struct{}, 1),
		pstop:       make(chan struct{}),
		db:          db,
		stop:        make(chan struct{}),
	}
	for i := range s.shards {
		s.shards[i].m = make(map[string]*Photo)
	}
	rec, err := s.load()
	if err != nil {
		db.Close()
		return nil, err
	}
	s.pwg.Add(1)
	go s.persister()
	for i := 0; i < cfg.Workers; i++ {
		s.wwg.Add(1)
		go s.worker()
	}
	if cfg.StageDir != "" {
		if cfg.MigrateWorkers == 0 {
			cfg.MigrateWorkers = 2
			s.cfg.MigrateWorkers = 2
		}
		s.moves = make(chan job, 100000)
		for i := 0; i < cfg.MigrateWorkers; i++ {
			s.wwg.Add(1)
			go s.mover()
		}
		s.recoverStaged()
	}
	if cfg.AccessLog != "" {
		if s.access, err = openAccessLog(cfg.AccessLog); err != nil {
			db.Close()
			return nil, err
		}
	}
	for _, p := range rec {
		staged := s.stagedFileExists(p.AlbumID, p.ID)
		if staged || fileExists(s.tmpPath(p.AlbumID, p.ID)) || fileExists(s.finalPath(p.AlbumID, p.ID)) {
			p.Staged = staged
			s.enqueue(job{p.AlbumID, p.ID, time.Now(), staged})
		} else {
			sh := s.shard(p.ID)
			sh.mu.Lock()
			p.Status = StatusFailed
			sh.mu.Unlock()
			s.persistPhoto(p.ID)
		}
	}
	return s, nil
}

func (s *Store) load() ([]*Photo, error) {
	rows, err := s.db.Query(`SELECT album_id, title, description, owner, photo_count, created_at FROM albums ORDER BY created_at, rowid`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		a := &Album{}
		if err := rows.Scan(&a.ID, &a.Title, &a.Description, &a.Owner, &a.seq, &a.CreatedAt); err != nil {
			rows.Close()
			return nil, err
		}
		a.json = albumJSON(a)
		s.albums[a.ID] = a
		s.order = append(s.order, a)
	}
	rows.Close()
	rows, err = s.db.Query(`SELECT photo_id, album_id, seq, status, created_at FROM photos`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var rec []*Photo
	for rows.Next() {
		p := &Photo{}
		if err := rows.Scan(&p.ID, &p.AlbumID, &p.Seq, &p.Status, &p.CreatedAt); err != nil {
			return nil, err
		}
		s.shard(p.ID).m[p.ID] = p
		if a := s.albums[p.AlbumID]; a != nil && p.Seq > a.seq {
			a.seq = p.Seq
		}
		if p.Status == StatusProcessing {
			rec = append(rec, p)
		}
	}
	return rec, rows.Err()
}

// Close stops workers (pending jobs are left for crash recovery), flushes the
// persister and closes the database.
func (s *Store) Close() error {
	close(s.stop)
	s.wwg.Wait()
	close(s.pstop)
	s.pwg.Wait()
	if s.access != nil {
		s.access.close()
	}
	return s.db.Close()
}

func (s *Store) shard(id string) *shard {
	h := fnv.New32a()
	h.Write([]byte(id))
	return &s.shards[h.Sum32()%numShards]
}

func (s *Store) albumDir(albumID string) string {
	return filepath.Join(s.cfg.DataDir, "photos", albumID)
}
func (s *Store) tmpPath(albumID, photoID string) string {
	return filepath.Join(s.albumDir(albumID), photoID+".tmp")
}
func (s *Store) finalPath(albumID, photoID string) string {
	return filepath.Join(s.albumDir(albumID), photoID)
}
func (s *Store) photoURL(albumID, photoID string) string {
	return s.cfg.BaseURL + "/files/" + albumID + "/" + photoID
}

// SetBaseURL sets the public base URL used to build photo urls.
func (s *Store) SetBaseURL(u string) { s.cfg.BaseURL = u }

// ---- albums ----

func albumJSON(a *Album) []byte {
	b, _ := json.Marshal(map[string]string{
		"album_id": a.ID, "title": a.Title, "description": a.Description, "owner": a.Owner,
	})
	return b
}

// PutAlbum upserts an album and returns its JSON and whether it was created.
func (s *Store) PutAlbum(id, title, desc, owner string) ([]byte, bool) {
	s.mu.Lock()
	a, ok := s.albums[id]
	created := !ok
	if !ok {
		a = &Album{ID: id, Title: title, Description: desc, Owner: owner, CreatedAt: time.Now().UnixNano()}
		a.json = albumJSON(a)
		s.albums[id] = a
		s.order = append(s.order, a)
		s.listCache = nil
	} else if a.Title != title || a.Description != desc || a.Owner != owner {
		a.Title, a.Description, a.Owner = title, desc, owner
		a.json = albumJSON(a)
		s.listCache = nil
	}
	out := a.json
	s.mu.Unlock()
	s.persistAlbum(id)
	return out, created
}

func (s *Store) getAlbum(id string) *Album {
	s.mu.RLock()
	a := s.albums[id]
	s.mu.RUnlock()
	return a
}

// AlbumJSON returns the album's JSON or nil.
func (s *Store) AlbumJSON(id string) []byte {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if a := s.albums[id]; a != nil {
		return a.json
	}
	return nil
}

// ListJSON returns a JSON array of every album, rebuilt only after changes.
func (s *Store) ListJSON() []byte {
	s.mu.RLock()
	c := s.listCache
	s.mu.RUnlock()
	if c != nil {
		return c
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listCache != nil {
		return s.listCache
	}
	n := 2
	for _, a := range s.order {
		n += len(a.json) + 1
	}
	buf := make([]byte, 0, n)
	buf = append(buf, '[')
	for i, a := range s.order {
		if i > 0 {
			buf = append(buf, ',')
		}
		buf = append(buf, a.json...)
	}
	buf = append(buf, ']')
	s.listCache = buf
	return buf
}

// ---- photos ----

// AddPhoto assigns the next seq for the album and records the photo as
// processing. The tmp file must already be on disk.
func (s *Store) AddPhoto(a *Album, photoID string, staged bool) int64 {
	a.seqMu.Lock()
	a.seq++
	seq := a.seq
	p := &Photo{ID: photoID, AlbumID: a.ID, Seq: seq, Status: StatusProcessing, CreatedAt: time.Now().UnixNano(), Staged: staged}
	sh := s.shard(photoID)
	sh.mu.Lock()
	sh.m[photoID] = p
	sh.mu.Unlock()
	a.seqMu.Unlock()
	s.persistPhoto(photoID)
	s.persistAlbum(a.ID)
	s.enqueue(job{a.ID, photoID, time.Now(), staged})
	return seq
}

// GetPhoto returns a copy of the photo if it exists in the album.
func (s *Store) GetPhoto(albumID, photoID string) (Photo, bool) {
	sh := s.shard(photoID)
	sh.mu.RLock()
	p, ok := sh.m[photoID]
	var cp Photo
	if ok {
		cp = *p
	}
	sh.mu.RUnlock()
	if !ok || cp.AlbumID != albumID {
		return Photo{}, false
	}
	return cp, true
}

// DeletePhoto removes the photo and its files. False if missing or wrong album.
func (s *Store) DeletePhoto(albumID, photoID string) bool {
	sh := s.shard(photoID)
	sh.mu.Lock()
	p, ok := sh.m[photoID]
	if !ok || p.AlbumID != albumID {
		sh.mu.Unlock()
		return false
	}
	delete(sh.m, photoID)
	sh.mu.Unlock()
	s.removeFiles(albumID, photoID)
	s.persistPhoto(photoID)
	return true
}

func (s *Store) ensureDir(a *Album) error {
	a.dirOnce.Do(func() {
		a.dirErr = os.MkdirAll(s.albumDir(a.ID), 0o755)
		if a.dirErr == nil && s.cfg.StageDir != "" {
			a.dirErr = os.MkdirAll(filepath.Join(s.cfg.StageDir, a.ID), 0o755)
		}
	})
	return a.dirErr
}

// ---- workers ----

func (s *Store) enqueue(j job) {
	s.pending.Add(1)
	select {
	case s.jobs <- j:
	default:
		go s.process(j) // never block the request path on a full queue
	}
}

// Pending reports photos accepted but not yet finalized.
func (s *Store) Pending() int64 { return s.pending.Load() }

func (s *Store) worker() {
	defer s.wwg.Done()
	for {
		select {
		case <-s.stop:
			return
		case j := <-s.jobs:
			s.process(j)
		}
	}
}

func (s *Store) process(j job) {
	defer s.pending.Add(-1)
	if s.cfg.ProcessDelay > 0 {
		time.Sleep(s.cfg.ProcessDelay)
	}
	tmp, fin := s.tmpPathAt(j.staged, j.albumID, j.photoID), s.finalPathAt(j.staged, j.albumID, j.photoID)
	err := os.Rename(tmp, fin)
	if err != nil && fileExists(fin) {
		err = nil // already renamed before a crash
	}
	sh := s.shard(j.photoID)
	sh.mu.Lock()
	p, ok := sh.m[j.photoID]
	if !ok || p.AlbumID != j.albumID {
		sh.mu.Unlock()
		os.Remove(fin) // deleted while processing
		os.Remove(tmp)
		return
	}
	if err != nil {
		p.Status = StatusFailed
	} else {
		p.Status = StatusCompleted
	}
	sh.mu.Unlock()
	s.persistPhoto(j.photoID)
	if err == nil && j.staged {
		s.enqueueMove(j)
	}
	if d := time.Since(j.queued); d > 500*time.Millisecond {
		log.Printf("slow processing: %s queued->done %v (err=%v)", j.photoID, d.Round(time.Millisecond), err)
	}
}

// ---- persistence ----

func (s *Store) persistAlbum(id string) { s.markDirty(false, id) }
func (s *Store) persistPhoto(id string) { s.markDirty(true, id) }

func (s *Store) markDirty(photo bool, id string) {
	s.dirtyMu.Lock()
	if photo {
		s.dirtyPhotos[id] = struct{}{}
	} else {
		s.dirtyAlbums[id] = struct{}{}
	}
	n := len(s.dirtyPhotos) + len(s.dirtyAlbums)
	s.dirtyMu.Unlock()
	if n >= s.cfg.PersistBatch {
		select {
		case s.notify <- struct{}{}:
		default:
		}
	}
}

// persister flushes the dirty sets every PersistInterval, or sooner once
// PersistBatch records are dirty. Each entry only names a record; the batch
// writes the record's current in-memory state (or deletes it), so ordering
// between handlers and workers can never resurrect a deleted photo.
func (s *Store) persister() {
	defer s.pwg.Done()
	t := time.NewTicker(s.cfg.PersistInterval)
	defer t.Stop()
	flush := func() {
		s.dirtyMu.Lock()
		albums, photos := s.dirtyAlbums, s.dirtyPhotos
		if len(albums)+len(photos) == 0 {
			s.dirtyMu.Unlock()
			return
		}
		s.dirtyAlbums, s.dirtyPhotos = make(map[string]struct{}), make(map[string]struct{})
		s.dirtyMu.Unlock()
		start := time.Now()
		if err := s.writeBatch(albums, photos); err != nil {
			log.Printf("persist: %v", err)
		}
		if d := time.Since(start); d > 250*time.Millisecond {
			log.Printf("slow persist batch: %d records in %v", len(albums)+len(photos), d)
		}
	}
	for {
		select {
		case <-s.pstop:
			flush()
			return
		case <-t.C:
			flush()
		case <-s.notify:
			flush()
		}
	}
}

func (s *Store) writeBatch(albums, photos map[string]struct{}) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	upA, err := tx.Prepare(`INSERT INTO albums(album_id,title,description,owner,photo_count,created_at) VALUES(?,?,?,?,?,?)
ON CONFLICT(album_id) DO UPDATE SET title=excluded.title, description=excluded.description, owner=excluded.owner, photo_count=excluded.photo_count`)
	if err != nil {
		return err
	}
	defer upA.Close()
	for id := range albums {
		s.mu.RLock()
		a := s.albums[id]
		var t, d, o string
		var c int64
		if a != nil {
			t, d, o, c = a.Title, a.Description, a.Owner, a.CreatedAt
		}
		s.mu.RUnlock()
		if a == nil {
			continue
		}
		a.seqMu.Lock()
		seq := a.seq
		a.seqMu.Unlock()
		if _, err := upA.Exec(id, t, d, o, seq, c); err != nil {
			return err
		}
	}
	upP, err := tx.Prepare(`INSERT OR REPLACE INTO photos(photo_id,album_id,seq,status,url,file_path,created_at) VALUES(?,?,?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer upP.Close()
	delP, err := tx.Prepare(`DELETE FROM photos WHERE photo_id=?`)
	if err != nil {
		return err
	}
	defer delP.Close()
	for id := range photos {
		sh := s.shard(id)
		sh.mu.RLock()
		p, ok := sh.m[id]
		var cp Photo
		if ok {
			cp = *p
		}
		sh.mu.RUnlock()
		if !ok {
			if _, err := delP.Exec(id); err != nil {
				return err
			}
			continue
		}
		url, path := "", s.tmpPathAt(cp.Staged, cp.AlbumID, cp.ID)
		if cp.Status == StatusCompleted {
			url, path = s.photoURL(cp.AlbumID, cp.ID), s.finalPathAt(cp.Staged, cp.AlbumID, cp.ID)
		}
		if _, err := upP.Exec(cp.ID, cp.AlbumID, cp.Seq, cp.Status, url, path, cp.CreatedAt); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ---- helpers ----

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func newUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(fmt.Sprintf("rand: %v", err))
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	var out [36]byte
	hex.Encode(out[0:8], b[0:4])
	out[8] = '-'
	hex.Encode(out[9:13], b[4:6])
	out[13] = '-'
	hex.Encode(out[14:18], b[6:8])
	out[18] = '-'
	hex.Encode(out[19:23], b[8:10])
	out[23] = '-'
	hex.Encode(out[24:], b[10:])
	return string(out[:])
}
