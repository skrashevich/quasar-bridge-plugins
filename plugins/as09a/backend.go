package main

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"encoding/binary"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/skrashevich/quasar-bridge/pkg/platform/audio"
)

// HTTP response profiles are explicit. Device firmware generations do not
// necessarily use the same result envelope or support polling.
type backend struct {
	managed bool
	online  *atomic.Int32
	*phrases
	token    string
	delivery string
	capture  bool
}

func newBackend(token, delivery string) *backend {
	return &backend{phrases: &phrases{device: &speaker{muteChanged: make(chan struct{}, 1)}, jobs: make(chan *phrase, 1)}, token: token, delivery: delivery}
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
	b.local(w, r)
}
func (b *backend) local(w http.ResponseWriter, r *http.Request) {
	switch r.Method + " " + r.URL.Path {
	case "GET /connect":
		b.connect(w, r)
		return
	case "POST /phrase/create/event":
		if !b.report(w, r) {
			return
		}
		respond(w, command{"phrase_id": rand.Text(), "phrase_result": command{"commands": []any{}, "controls": []any{}}})
		return
	case "POST /player/status":
		if !b.firmware() {
			w.WriteHeader(404)
			return
		}
		b.device.playerStatus(w, r)
		return
	case "POST /bridge/announce", "GET /bridge/status", "POST /bridge/action":
		if b.online != nil || b.stock != nil {
			w.WriteHeader(404)
			return
		}
		b.automation(w, r)
		return
	case "GET /stream":
		if b.firmware() && b.device.serveClip(w, r) {
			return
		}
	case "POST /ready_check":
		respond(w, map[string]bool{"ready": true})
		return
	case "POST /phrase/create", "POST /phrase/create/0chunk", "POST /phrase/create/text":
		b.startPhrase(w, r)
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
	case "POST /phrase/cancel", "POST /phrase/abort":
		if id == "" {
			w.WriteHeader(400)
			return
		}
		p.cancel()
		respond(w, map[string]bool{"cancelled": true})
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
		if !b.finish(p) {
			w.WriteHeader(http.StatusConflict)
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
		// Stream IDs are issued only in a completed response. Stale IDs
		// cannot wait on or complete the next turn.
		select {
		case <-p.ready:
		default:
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if q.Get("stream_id") == "" {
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
	if p.wire != nil && r.URL.Path == "/phrase/result" {
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 128<<10))
		if err != nil {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		offer := wireResult{r.Context(), r.Method, r.Header.Clone(), partOf(r, data)}
		// A single outstanding poll supplies this turn's credentials to
		// either the gRPC stream or the legacy HTTP native route.
		bind := p.wire.speech
		deadline := time.After(24 * time.Second)
	rendezvous:
		for {
			select {
			case bind <- offer:
				bind = nil
			case p.wire.result <- offer:
				break rendezvous
			case <-p.ready:
				break rendezvous
			case <-p.cancelled:
				w.WriteHeader(http.StatusGone)
				return
			case <-r.Context().Done():
				return
			case <-deadline:
				w.WriteHeader(http.StatusGatewayTimeout)
				return
			}
		}
	}
	wait := 22 * time.Second
	if poll {
		wait = 500 * time.Millisecond
	}
	select {
	case <-p.ready:
	case <-p.cancelled:
		w.WriteHeader(410)
		return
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
	if !p.live() {
		w.WriteHeader(http.StatusGone)
		return
	}
	if p.native != nil && p.native.cloud != nil {
		if r.URL.Path == "/stream" {
			w.WriteHeader(404)
			return
		}
		p.native.cloud.write(w)
		p.once.Do(func() { close(p.fetched) })
		return
	}
	if p.native != nil && p.native.commands == nil {
		p.once.Do(func() { close(p.fetched) })
		switch p.native.status {
		case "unavailable":
			w.WriteHeader(503)
		case "refused":
			w.WriteHeader(403)
		default:
			w.WriteHeader(502)
		}
		return
	}
	if p.silent && r.URL.Path != "/stream" {
		respond(w, command{"commands": []command{}, "controls": []command{}})
		return
	}
	if len(p.result) == 0 && p.native == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	if r.URL.Path != "/stream" {
		reply := map[string]any{"commands": []any{map[string]any{"type": "tts", "blocking": true, "stream_id": p.stream}}, "controls": []any{}}
		if p.confirm && p.native == nil {
			reply["commands"] = append(reply["commands"].([]any), callbackCommand("qb_played", p.callback))
		}
		if n := p.native; n != nil {
			reply["commands"] = n.commands
			reply["controls"] = n.controls
			reply["asr_text"] = n.heard
			reply["skill"] = n.skill
			if len(n.streams) == 0 {
				p.once.Do(func() { close(p.fetched) })
			}
		}
		if b.delivery == "nested" {
			reply = map[string]any{"phrase_result": reply}
		}
		respond(w, reply)
		return
	}
	id := r.URL.Query().Get("stream_id")
	var pcm []byte
	if p.native != nil {
		pcm = p.native.streams[id]
	} else if id == p.stream {
		pcm = p.result
	}
	if len(pcm) == 0 {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if p.confirm {
		p.started.CompareAndSwap(nil, new(time.Now()))
	}
	writeAudio(w, pcm, func() {
		if p.native == nil || id == p.native.last {
			p.once.Do(func() { close(p.fetched) })
		}
	})
}
func writeAudio(w http.ResponseWriter, pcm []byte, served func()) {
	header := wavHeader(len(pcm))
	w.Header().Set("Content-Type", "audio/wav")
	w.Header().Set("Content-Length", strconv.Itoa(len(header)+len(pcm)))
	if n, err := w.Write(header); err != nil || n != len(header) {
		return
	}
	if n, err := w.Write(pcm); err == nil && n == len(pcm) {
		served()
	}
}

func endOfInput(r *http.Request) bool {
	q := r.URL.Query()
	return q.Get("last") == "1" || q.Get("last") == "true" || q.Get("status") == "END_OF_PHRASE" || q.Get("status") == "4"
}

func (b *backend) startPhrase(w http.ResponseWriter, r *http.Request) {
	if b.pcmDisabled && r.URL.Path != "/phrase/create/text" {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	q := r.URL.Query()
	var text string
	var initial []byte
	var wire *wireTurn
	if b.stock != nil {
		data, e := io.ReadAll(http.MaxBytesReader(w, r.Body, 128<<10))
		if e != nil {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		wire = newWireTurn(partOf(r, data))
		r.Body = io.NopCloser(bytes.NewReader(data))
	}
	switch r.URL.Path {
	case "/phrase/create":
		if !b.report(w, r) {
			return
		}
	case "/phrase/create/text":
		text = q.Get("text")
		if text == "" {
			var body struct {
				Text string `json:"text"`
			}
			if json.UnmarshalRead(http.MaxBytesReader(w, r.Body, 64<<10), &body) != nil {
				w.WriteHeader(400)
				return
			}
			text = body.Text
		}
		text = strings.TrimSpace(text)
		if text == "" || len(text) > 16000 || strings.ContainsRune(text, 0) {
			w.WriteHeader(400)
			return
		}
	case "/phrase/create/0chunk":
		var err error
		initial, err = io.ReadAll(http.MaxBytesReader(w, r.Body, 128<<10))
		if err != nil {
			w.WriteHeader(413)
			return
		}
	}
	activation := q.Get("activation_type")
	keyword := activation == "keyword"
	follow := activation == "listen_command"
	if b.firmware() && text == "" {
		mic, known := b.device.microphone()
		if known && !mic || follow && !b.device.consumeListen() {
			w.WriteHeader(403)
			return
		}
	}
	capture := keyword || follow || activation == "button" || activation == "touch"
	confirm := b.firmware() && text == "" && (b.online != nil || capture) && b.device.online()
	p := b.openClient(b.capture || capture, keyword, text, wire, confirm, follow && b.firmware())
	if p == nil {
		w.WriteHeader(http.StatusConflict)
		return
	}
	status := 1
	if len(initial) > 0 {
		n := b.submit(p, 0, initial, endOfInput(r))
		if n <= 0 {
			p.cancel()
			w.WriteHeader(400)
			return
		}
		if n == 4 || n == 6 {
			status = n
		}
	}
	respond(w, map[string]any{"phrase_id": p.id, "status": status, "chunk_length_hint": 80})
}

func (b *backend) add(w http.ResponseWriter, r *http.Request, p *phrase) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 128<<10))
	if err != nil {
		w.WriteHeader(413)
		return
	}
	q := r.URL.Query()
	n := -1
	if q.Has("chunk_num") {
		n, err = strconv.Atoi(q.Get("chunk_num"))
		if err != nil || n < 0 || n >= 1024 {
			w.WriteHeader(400)
			return
		}
	}
	var part *wirePart
	if p.wire != nil {
		part = partOf(r, body)
	}
	status := b.submitWire(p, n, body, endOfInput(r), part)
	if status <= 0 {
		switch {
		case p.stopped.Load():
			w.WriteHeader(http.StatusServiceUnavailable)
		case status < 0:
			w.WriteHeader(400)
		default:
			w.WriteHeader(http.StatusConflict)
		}
		return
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
		if len(raw) < 44 || string(raw[:4]) != "RIFF" || !bytes.Equal(raw[8:16], wavHeader(0)[8:16]) || !bytes.Equal(raw[20:36], wavHeader(0)[20:36]) {
			return nil, errors.New("unsupported WAV")
		}
		off := 44
		switch binary.LittleEndian.Uint32(raw[16:]) {
		case 16:
		case 18:
			if len(raw) < 46 || binary.LittleEndian.Uint16(raw[36:]) != 0 {
				return nil, errors.New("unsupported WAV extension")
			}
			off = 46
		default:
			return nil, errors.New("unsupported WAV format")
		}
		if string(raw[off-8:off-4]) != "data" {
			return nil, errors.New("missing WAV data")
		}
		n := int(binary.LittleEndian.Uint32(raw[off-4:]))
		if n <= 0 || n%2 != 0 || n > len(raw)-off || binary.LittleEndian.Uint32(raw[4:]) != uint32(off-8+n) {
			return nil, errors.New("bad WAV length")
		}
		pcm = append(pcm, raw[off:off+n]...)
		raw = raw[off+n:]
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
