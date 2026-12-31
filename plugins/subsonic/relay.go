package main

import (
	"context"
	"crypto/rand"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// The speaker gets a random loopback path. Only the active track and its
// artwork are addressable. Rotating the path also cancels old downloads.
type relay struct {
	client  *client
	base    string
	mu      sync.Mutex
	path    string
	current song
	ctx     context.Context
	cancel  context.CancelFunc
}

func (r *relay) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cancel != nil {
		r.cancel()
	}
	r.path, r.current = "", song{}
}

func (r *relay) register(s song) (audio, cover string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cancel != nil {
		r.cancel()
	}
	r.ctx, r.cancel = context.WithTimeout(context.Background(), 24*time.Hour)
	r.current = s
	r.path = "/subsonic/" + rand.Text()
	if s.Cover != "" {
		cover = r.base + r.path + "/cover"
	}
	return r.base + r.path + "/audio.mp3", cover
}

// Station firmware can append a voice session ID. Accept it locally only.
func validQuery(raw string) bool {
	if raw == "" {
		return true
	}
	if len(raw) > 1552 || strings.Contains(raw, "&") {
		return false
	}
	q, err := url.ParseQuery(raw)
	id := q.Get("vsid")
	return err == nil && len(q) == 1 && len(id) > 0 && len(id) <= 512 &&
		!strings.ContainsFunc(id, func(r rune) bool { return r < 0x20 || r == 0x7f })
}

func (r *relay) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		w.WriteHeader(405)
		return
	}
	r.mu.Lock()
	path, s, active := r.path, r.current, r.ctx
	r.mu.Unlock()
	if path == "" || active.Err() != nil || !validQuery(req.URL.RawQuery) {
		http.NotFound(w, req)
		return
	}
	var endpoint string
	var args url.Values
	switch req.URL.Path {
	case path + "/audio.mp3":
		endpoint = "stream"
		args = url.Values{"id": {s.ID}, "format": {"mp3"}}
	case path + "/cover":
		if s.Cover == "" {
			http.NotFound(w, req)
			return
		}
		endpoint = "getCoverArt"
		args = url.Values{"id": {s.Cover}, "size": {"512"}}
	default:
		http.NotFound(w, req)
		return
	}
	byteRange := req.Header.Get("Range")
	if byteRange != "" && (!strings.HasPrefix(byteRange, "bytes=") || len(byteRange) > 64 || strings.Contains(byteRange, ",")) {
		w.WriteHeader(416)
		return
	}
	ctx, cancel := context.WithCancel(req.Context())
	defer cancel()
	defer context.AfterFunc(active, cancel)()
	resp, err := r.client.open(ctx, req.Method, endpoint, args, byteRange)
	if err != nil {
		w.WriteHeader(502)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode == 416 {
		w.Header().Set("Content-Range", resp.Header.Get("Content-Range"))
		w.WriteHeader(416)
		return
	}
	// Subsonic may return HTTP 200 with an XML error instead of media.
	typ, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if resp.StatusCode != 200 && resp.StatusCode != 206 || !mediaType(endpoint, typ) {
		w.WriteHeader(502)
		return
	}
	for _, k := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges"} {
		if v := resp.Header.Get(k); v != "" {
			w.Header().Set(k, v)
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(resp.StatusCode)
	if req.Method == http.MethodGet {
		_, _ = io.Copy(w, resp.Body)
	}
}

func mediaType(endpoint, typ string) bool {
	if endpoint == "getCoverArt" {
		return typ == "image/jpeg" || typ == "image/png" || typ == "image/webp"
	}
	return typ == "audio/mpeg" || typ == "audio/mp3" || typ == "application/octet-stream"
}
