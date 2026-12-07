package app

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var (
	jsonOK          = []byte(`{"status":"ok"}`)
	jsonNotFound    = []byte(`{"error":"not found"}`)
	jsonMethod      = []byte(`{"error":"method not allowed"}`)
	jsonInternal    = []byte(`{"error":"internal error"}`)
	bufPool         = sync.Pool{New: func() any { b := make([]byte, 256<<10); return &b }}
	errMissingPhoto = errors.New(`missing "photo" part`)
	writeErrLogs    atomic.Int64
)

func writeJSON(w http.ResponseWriter, code int, b []byte) {
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Content-Length", strconv.Itoa(len(b)))
	w.WriteHeader(code)
	if _, err := w.Write(b); err != nil && writeErrLogs.Add(1) <= 20 {
		log.Printf("response write failed after headers (%d bytes): %v", len(b), err)
	}
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	b, _ := json.Marshal(map[string]string{"error": msg})
	writeJSON(w, code, b)
}

// ServeHTTP routes requests. Every response, including errors, is JSON.
func (s *Store) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	if s.cfg.ConnClose {
		w.Header().Set("Connection", "close")
	}
	if s.access != nil {
		sw := &statusWriter{ResponseWriter: w}
		w = sw
		defer func() { s.access.record(r, start, sw.code) }()
	}
	defer func() {
		if d := time.Since(start); d > time.Second {
			log.Printf("slow request: %s %s %v len=%d", r.Method, r.URL.Path, d.Round(time.Millisecond), r.ContentLength)
		}
	}()
	defer func() {
		if v := recover(); v != nil {
			if v == http.ErrAbortHandler {
				panic(v)
			}
			log.Printf("panic: %v", v)
			writeJSON(w, http.StatusInternalServerError, jsonInternal)
		}
	}()
	p := r.URL.Path
	switch {
	case p == "/health":
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			writeJSON(w, 405, jsonMethod)
			return
		}
		s.health(w)
	case p == "/albums" || p == "/albums/":
		if r.Method != http.MethodGet {
			writeJSON(w, 405, jsonMethod)
			return
		}
		writeJSON(w, 200, s.ListJSON())
	case strings.HasPrefix(p, "/albums/"):
		s.routeAlbum(w, r, strings.Split(p[len("/albums/"):], "/"))
	case strings.HasPrefix(p, "/files/"):
		s.serveFile(w, r, strings.Split(p[len("/files/"):], "/"))
	default:
		writeJSON(w, 404, jsonNotFound)
	}
}

func (s *Store) routeAlbum(w http.ResponseWriter, r *http.Request, parts []string) {
	for _, x := range parts {
		if x == "" {
			writeJSON(w, 404, jsonNotFound)
			return
		}
	}
	switch {
	case len(parts) == 1:
		switch r.Method {
		case http.MethodPut:
			s.putAlbum(w, r, parts[0])
		case http.MethodGet:
			if b := s.AlbumJSON(parts[0]); b != nil {
				writeJSON(w, 200, b)
			} else {
				writeJSON(w, 404, jsonNotFound)
			}
		default:
			writeJSON(w, 405, jsonMethod)
		}
	case len(parts) == 2 && parts[1] == "photos":
		if r.Method != http.MethodPost {
			writeJSON(w, 405, jsonMethod)
			return
		}
		s.upload(w, r, parts[0])
	case len(parts) == 3 && parts[1] == "photos":
		switch r.Method {
		case http.MethodGet:
			s.getPhoto(w, parts[0], parts[2])
		case http.MethodDelete:
			if s.DeletePhoto(parts[0], parts[2]) {
				w.WriteHeader(http.StatusNoContent)
			} else {
				writeJSON(w, 404, jsonNotFound)
			}
		default:
			writeJSON(w, 405, jsonMethod)
		}
	default:
		writeJSON(w, 404, jsonNotFound)
	}
}

func (s *Store) health(w http.ResponseWriter) {
	if s.cfg.HealthDrain && s.Pending() > 0 {
		deadline := time.Now().Add(2 * time.Second)
		for s.Pending() > 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
	}
	writeJSON(w, 200, jsonOK)
}

type albumReq struct {
	AlbumID     *string `json:"album_id"`
	Title       *string `json:"title"`
	Description *string `json:"description"`
	Owner       *string `json:"owner"`
}

func (s *Store) putAlbum(w http.ResponseWriter, r *http.Request, id string) {
	if !safeID.MatchString(id) {
		writeErr(w, 400, "invalid album_id")
		return
	}
	var req albumReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeErr(w, 400, "malformed JSON body")
		return
	}
	if req.AlbumID == nil || req.Title == nil || req.Description == nil || req.Owner == nil {
		writeErr(w, 400, "album_id, title, description and owner are required")
		return
	}
	// The path ID is authoritative; a different body album_id is ignored.
	b, created := s.PutAlbum(id, *req.Title, *req.Description, *req.Owner)
	code := 200
	if created {
		code = 201
	}
	writeJSON(w, code, b)
}

func (s *Store) upload(w http.ResponseWriter, r *http.Request, albumID string) {
	start := time.Now()
	a := s.getAlbum(albumID)
	if a == nil {
		writeJSON(w, 404, jsonNotFound)
		return
	}
	ct, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || ct != "multipart/form-data" {
		writeErr(w, 400, "expected multipart/form-data with a photo part")
		return
	}
	mr, err := r.MultipartReader()
	if err != nil {
		writeErr(w, 400, "malformed multipart body")
		return
	}
	if err := s.ensureDir(a); err != nil {
		writeErr(w, 500, "storage unavailable")
		return
	}
	photoID := newUUID()
	staged := s.reserveStage(r.ContentLength)
	tmp := s.tmpPathAt(staged, albumID, photoID)
	err = s.receive(mr, tmp)
	if staged {
		s.releaseStage(r.ContentLength) // the bytes now show up in statfs instead
	}
	if err != nil {
		os.Remove(tmp)
		if errors.Is(err, errMissingPhoto) {
			writeErr(w, 400, "missing photo field")
		} else {
			writeErr(w, 400, "malformed photo upload")
		}
		return
	}
	recv := time.Since(start)
	seq := s.AddPhoto(a, photoID, staged)
	if d := time.Since(start); d > time.Second {
		log.Printf("slow upload: receive %v total %v", recv.Round(time.Millisecond), d.Round(time.Millisecond))
	}
	b, _ := json.Marshal(struct {
		PhotoID string `json:"photo_id"`
		Seq     int64  `json:"seq"`
		Status  string `json:"status"`
	}{photoID, seq, StatusProcessing})
	writeJSON(w, http.StatusAccepted, b)
}

// receive streams the "photo" part to path.
func (s *Store) receive(mr *multipart.Reader, path string) error {
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			return errMissingPhoto
		}
		if err != nil {
			return err
		}
		if part.FormName() != "photo" {
			part.Close()
			continue
		}
		f, err := os.Create(path)
		if err != nil {
			return err
		}
		bp := bufPool.Get().(*[]byte)
		// Wrap f so io.CopyBuffer uses our pooled buffer instead of ReadFrom.
		_, err = io.CopyBuffer(struct{ io.Writer }{f}, part, *bp)
		bufPool.Put(bp)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		return err
	}
}

func (s *Store) getPhoto(w http.ResponseWriter, albumID, photoID string) {
	p, ok := s.GetPhoto(albumID, photoID)
	if !ok {
		writeJSON(w, 404, jsonNotFound)
		return
	}
	resp := struct {
		PhotoID string `json:"photo_id"`
		AlbumID string `json:"album_id"`
		Seq     int64  `json:"seq"`
		Status  string `json:"status"`
		URL     string `json:"url,omitempty"`
	}{p.ID, p.AlbumID, p.Seq, p.Status, ""}
	if p.Status == StatusCompleted {
		resp.URL = s.photoURL(p.AlbumID, p.ID)
	}
	b, _ := json.Marshal(resp)
	writeJSON(w, 200, b)
}

func (s *Store) serveFile(w http.ResponseWriter, r *http.Request, parts []string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeJSON(w, 405, jsonMethod)
		return
	}
	if len(parts) != 2 || !safeID.MatchString(parts[0]) || !safeID.MatchString(parts[1]) {
		writeJSON(w, 404, jsonNotFound)
		return
	}
	p, ok := s.GetPhoto(parts[0], parts[1])
	if !ok || p.Status != StatusCompleted {
		writeJSON(w, 404, jsonNotFound)
		return
	}
	f, err := os.Open(s.finalPathAt(p.Staged, p.AlbumID, p.ID))
	if err != nil && s.cfg.StageDir != "" {
		// The mover may have just switched the file between tmpfs and disk.
		f, err = os.Open(s.finalPathAt(!p.Staged, p.AlbumID, p.ID))
	}
	if err != nil {
		writeJSON(w, 404, jsonNotFound)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		writeJSON(w, 404, jsonNotFound)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, "", st.ModTime(), f)
}
