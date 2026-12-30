package main

import (
	"bytes"
	"crypto/subtle"
	"encoding/binary"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/coder/websocket"
	"github.com/skrashevich/quasar-bridge/pkg/platform/audio"
)

// HTTP response profiles are explicit. Device firmware generations do not
// necessarily use the same result envelope or support polling.
type backend struct {
	*phrases
	token    string
	delivery string
}

func newBackend(token, delivery string) *backend {
	return &backend{phrases: &phrases{jobs: make(chan *phrase, 1)}, token: token, delivery: delivery}
}

func respond(w http.ResponseWriter, result any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.MarshalWrite(w, map[string]any{"result": result}, json.Deterministic(true))
}

func (b *backend) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+b.token)) != 1 {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch r.Method + " " + r.URL.Path {
	case "GET /connect":
		// The test profile supports WebSocket liveness only, no push commands.
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		for {
			if _, _, err := c.Read(r.Context()); err != nil {
				return
			}
		}
	case "POST /ready_check":
		respond(w, map[string]bool{"ready": true})
		return
	case "POST /phrase/create":
		p := b.create()
		if p == nil {
			w.WriteHeader(http.StatusConflict)
			return
		}
		respond(w, map[string]any{"phrase_id": p.id, "status": 1, "chunk_length_hint": 80})
		return
	}
	p := b.lookup()
	q := r.URL.Query()
	id := q.Get("phrase_id")
	if p == nil || id != "" && p.id != id {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	switch r.Method + " " + r.URL.Path {
	case "POST /phrase/add":
		if id == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		b.add(w, r, p)
	case "GET /phrase/result", "POST /phrase/result":
		if id == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if b.delivery == "paged" {
			pending(w, p)
			return
		}
		b.answer(w, r, p, false)
	case "GET /phrase/commands", "POST /phrase/commands":
		if b.delivery != "paged" || !validPage(w, r, p) {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		b.answer(w, r, p, true)
	case "GET /stream":
		if q.Get("stream_id") != p.stream {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		b.answer(w, r, p, false)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// Bind each page to its exact phrase. The prefix alone is not a token.
func validPage(w http.ResponseWriter, r *http.Request, p *phrase) bool {
	token := r.URL.Query().Get("page_token")
	if token == "" && r.Method == "POST" {
		var body struct {
			Token string `json:"page_token"`
		}
		if json.UnmarshalRead(http.MaxBytesReader(w, r.Body, 4096), &body) != nil {
			return false
		}
		token = body.Token
	}
	return token == p.page
}

func pending(w http.ResponseWriter, p *phrase) {
	respond(w, map[string]any{"page_token": p.page, "commands": []any{}, "controls": []any{}})
}

func (b *backend) answer(w http.ResponseWriter, r *http.Request, p *phrase, poll bool) {
	wait := 22 * time.Second
	if poll {
		wait = 500 * time.Millisecond
	}
	select {
	case <-p.ready:
	case <-r.Context().Done():
		return
	case <-time.After(wait):
		if poll && p.live() {
			pending(w, p)
			return
		}
		w.WriteHeader(http.StatusGatewayTimeout)
		return
	}
	if len(p.result) == 0 || !p.live() {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	if r.URL.Path != "/stream" {
		reply := map[string]any{"commands": []any{map[string]any{"type": "tts", "blocking": true, "stream_id": p.stream}}, "controls": []any{}}
		if b.delivery == "nested" {
			reply = map[string]any{"phrase_result": reply}
		}
		respond(w, reply)
		return
	}
	header := wavHeader(len(p.result))
	w.Header().Set("Content-Type", "audio/wav")
	w.Header().Set("Content-Length", strconv.Itoa(len(header)+len(p.result)))
	if n, err := w.Write(header); err != nil || n != len(header) {
		return
	}
	if n, err := w.Write(p.result); err == nil && n == len(p.result) {
		p.once.Do(func() { close(p.fetched) })
	}
}

func (b *backend) add(w http.ResponseWriter, r *http.Request, p *phrase) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 128<<10))
	if err != nil {
		w.WriteHeader(413)
		return
	}
	q := r.URL.Query()
	n, err := strconv.Atoi(q.Get("chunk_num"))
	if err != nil || n < 0 || n >= 1024 {
		w.WriteHeader(400)
		return
	}
	// An explicit EOS ends input, independently of its duration. Reporting
	// end of input is not an assertion that recognition has succeeded.
	last := q.Get("last") == "1"
	if !b.submit(p, n, body, last) {
		if p.stopped.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusConflict)
		return
	}
	status := 1
	if last {
		status = 4
	}
	respond(w, map[string]int{"status": status, "chunk_length_hint": 80})
}

// Accept a split Ogg bitstream or one or more complete canonical mono WAVs.
// Never interpret a compressed or malformed payload as PCM.
func decode(raw []byte) ([]byte, error) {
	if bytes.HasPrefix(raw, []byte("OggS")) {
		return audio.Decode(raw)
	}
	var pcm []byte
	for len(raw) > 0 {
		if len(raw) < 44 || !bytes.Equal(raw[:4], []byte("RIFF")) || !bytes.Equal(raw[8:40], wavHeader(0)[8:40]) {
			return nil, errors.New("unsupported WAV")
		}
		n := int(binary.LittleEndian.Uint32(raw[40:]))
		if n <= 0 || n%2 != 0 || n > len(raw)-44 || binary.LittleEndian.Uint32(raw[4:]) != uint32(36+n) {
			return nil, errors.New("bad WAV length")
		}
		pcm = append(pcm, raw[44:44+n]...)
		raw = raw[44+n:]
	}
	return pcm, nil
}
func wavHeader(n int) []byte {
	b := []byte("RIFF....WAVEfmt ....................data....")
	le := binary.LittleEndian
	le.PutUint32(b[4:], uint32(n+36))
	le.PutUint32(b[16:], 16)
	le.PutUint16(b[20:], 1)
	le.PutUint16(b[22:], 1)
	le.PutUint32(b[24:], 16000)
	le.PutUint32(b[28:], 32000)
	le.PutUint16(b[32:], 2)
	le.PutUint16(b[34:], 16)
	le.PutUint32(b[40:], uint32(n))
	return b
}
