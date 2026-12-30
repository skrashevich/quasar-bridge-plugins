package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

var errArgs = errors.New("Проверьте параметры команды Xiaomi.")

type arguments struct {
	Action  string `json:"action"`
	URL     string `json:"url"`
	Text    string `json:"text"`
	Seconds int    `json:"seconds"`
	At      string `json:"at"`
	State   string `json:"state"`
	Track   int    `json:"track"`
}

func (d *speaker) consumeListen() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	x := d.report.State.Running
	ok := d.peer != nil && time.Now().Before(d.listenUntil) && x != nil && x.Type == "listen" && x.ID == d.listenOrigin
	d.listenUntil = time.Time{}
	return ok
}
func (d *speaker) listen() bool {
	if d.push(context.Background(), []command{{"type": "listen", "min_waiting_time": 1}}, false, nil) != nil {
		d.consumeListen()
		return false
	}
	return true
}

// VER0201 has 24 RGB LEDs. Finite animations leave the native speech and
// wake-word animations in control after the short indication.
func animation(state string) command {
	color := map[string]string{"listening": "#047474", "thinking": "#4932ac", "speaking": "#228a58", "error": "#af1707", "tool": "#af6504", "idle": "#000000"}[state]
	if color == "" {
		return nil
	}
	colors := make([]string, 24)
	for i := range colors {
		colors[i] = color
	}
	return command{"type": "led_animation", "frames": []command{{"duration": 0.18, "colors": colors}}, "iteration_count": 1}
}
func (d *speaker) indicate(state string, firmware bool) {
	cmd := animation(state)
	if cmd == nil {
		return
	}
	d.mu.Lock()
	d.phase = state
	d.mu.Unlock()
	// Don't replace an executing TTS/listen queue with a new push.
	if firmware && state != "idle" && state != "speaking" {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		_ = d.push(ctx, []command{cmd}, false, nil)
	}
}

func (d *speaker) playerStatus(w http.ResponseWriter, r *http.Request) {
	var p struct {
		State   string `json:"state"`
		Playing bool   `json:"is_playing"`
	}
	if json.UnmarshalRead(http.MaxBytesReader(w, r.Body, 64<<10), &p) != nil {
		w.WriteHeader(400)
		return
	}
	d.mu.Lock()
	switch {
	case p.Playing:
		d.player = "playing"
	case p.State == "PAUSE" || p.State == "PAUSED":
		d.player = "paused"
	default:
		d.player = "stopped"
	}
	d.mu.Unlock()
	respond(w, command{})
}

// Only the configured loopback media server is reachable. Never accept
// arbitrary client queues, file: schemes or remote URLs.
func (d *speaker) playlist(list string) command {
	urls := strings.Fields(list)
	if d.mediaPort < 1024 || len(urls) == 0 || len(urls) > 12 || len(list) > 8192 {
		return nil
	}
	var tracks []command
	for i, s := range urls {
		u, err := url.Parse(s)
		if err != nil || u.Scheme != "http" || u.User != nil || u.Host != "127.0.0.1:"+strconv.Itoa(d.mediaPort) || u.Fragment != "" || !strings.HasPrefix(u.Path, "/") {
			return nil
		}
		tracks = append(tracks, command{"url": s, "media_type": 1, "event_media_end": "", "append": false,
			"meta": command{"media_type": 1, "title": fmt.Sprintf("Bridge %d", i+1), "artist": "Bridge", "duration": 0, "stat_flags": "", "seek": 0}})
	}
	return command{"type": "playlist", "tracks": tracks, "eof": true, "media_type": 1, "tracks_type": "media", "seek_track": 0, "seek_second": 0, "append": false}
}

func mediaCommand(a arguments) command {
	switch a.Action {
	case "play", "resume":
		return command{"type": "resume_control"}
	case "pause", "stop", "next", "previous":
		return command{"type": a.Action + "_control", "delay": 0}
	case "shuffle":
		// VER0201 sets random=1 even when turn_on is false.
		return command{"type": "shuffle_control"}
	case "repeat", "repeat_playlist", "repeat_off", "repeat_playlist_off":
		kind := strings.TrimSuffix(a.Action, "_off")
		count := 1
		if a.Action != kind {
			count = 0
		}
		return command{"type": kind + "_control", "count": count}
	}
	return nil
}

func (b *backend) action(ctx context.Context, method string, a arguments) error {
	if b.stock != nil || !b.device.online() {
		return errOffline
	}
	if b.replyBusy() {
		return errBusy
	}
	d := b.device
	var cmd command
	switch method {
	case "play-url":
		cmd = d.playlist(a.URL)
	case "media":
		cmd = mediaCommand(a)
	case "seek":
		if a.Seconds < 0 || a.Seconds > 86400 || a.Track < 1 || a.Track > 12 {
			return errArgs
		}
		cmd = command{"type": "rewind_control", "elapsed": a.Seconds, "position": a.Track - 1}
	case "track":
		if a.Track < 1 || a.Track > 12 {
			return errArgs
		}
		cmd = command{"type": "go_to_track_in_playlist_control", "index": a.Track - 1, "position": a.Track - 1}
	case "led":
		cmd = animation(a.State)
	case "timer", "alarm", "cancel-timer":
		return d.schedule(ctx, method, a)
	case "announce":
		pcm, err := d.synthesize(ctx, a.Text)
		if err != nil {
			return err
		}
		return b.announce(ctx, pcm)
	default:
		return errArgs
	}
	if cmd == nil {
		return errArgs
	}
	return d.push(ctx, []command{cmd}, true, nil)
}

type clip struct {
	id, origin, status string
	pcm                []byte
	started            time.Time
	expires            time.Time
}

func (a *clip) live() bool { return a != nil && a.status != "played" && time.Now().Before(a.expires) }

// Asynchronous commands can replace the current command queue. Keep
// automation out of microphone capture and of unconfirmed TTS playback.
func (b *backend) replyBusy() bool {
	p := b.lookup()
	if p == nil || !p.confirm {
		return false
	}
	// ready and played are both closed after successful playback. A
	// select across the two would randomly report the speaker as busy.
	select {
	case <-p.ready:
	default:
		return true
	}
	if p.silent {
		return false
	}
	done := p.played
	if p.native != nil {
		done = p.fetched
	}
	select {
	case <-done:
		return false
	default:
		start := p.started.Load()
		return start == nil || time.Since(*start) < pcmDuration(p.result)+4*time.Second
	}
}

func (b *backend) announce(ctx context.Context, pcm []byte) error {
	if len(pcm) < 2 || len(pcm) > maxInput || len(pcm)%2 != 0 {
		return errArgs
	}
	if b.replyBusy() {
		return errBusy
	}
	a := &clip{id: rand.Text(), pcm: pcm, expires: time.Now().Add(pcmDuration(pcm) + 10*time.Second), status: "queued"}
	d := b.device
	err := d.push(ctx, []command{{"type": "tts", "blocking": true, "stream_id": a.id}, callbackCommand("qb_announcement", a.id)}, false, a)
	if err != nil {
		d.mu.Lock()
		if d.announcement == a {
			d.announcement = nil
		}
		d.mu.Unlock()
		return err
	}
	time.AfterFunc(time.Until(a.expires), func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.announcement == a && a.status != "played" {
			a.pcm = nil
			a.status = "unconfirmed"
		}
	})
	return nil
}
func (d *speaker) serveClip(w http.ResponseWriter, r *http.Request) bool {
	d.mu.Lock()
	a := d.announcement
	if !a.live() || r.URL.Query().Get("stream_id") != a.id {
		d.mu.Unlock()
		return false
	}
	if a.started.IsZero() {
		a.started = time.Now()
	}
	pcm := a.pcm
	d.mu.Unlock()
	writeAudio(w, pcm, func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		if a.live() {
			a.status = "audio_served"
		}
	})
	return true
}

// Optional local OpenAI-compatible TTS endpoint, raw mono s16le at 24 kHz.
func (d *speaker) synthesize(ctx context.Context, text string) ([]byte, error) {
	if d.ttsPort < 1024 || strings.TrimSpace(text) == "" || len(text) > 1024 {
		return nil, errArgs
	}
	data, _ := json.Marshal(command{"input": text, "model": "tts-1", "voice": "alloy", "response_format": "pcm"})
	req, err := http.NewRequestWithContext(ctx, "POST", fmt.Sprintf("http://127.0.0.1:%d/v1/audio/speech", d.ttsPort), bytes.NewReader(data))
	if err != nil {
		return nil, errArgs
	}
	req.Header.Set("Content-Type", "application/json")
	client := http.Client{Timeout: 6 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	bad := errors.New("Локальный синтез речи не вернул PCM.")
	if err != nil {
		return nil, bad
	}
	defer resp.Body.Close()
	typ, _, _ := strings.Cut(resp.Header.Get("Content-Type"), ";")
	if resp.StatusCode != 200 || (typ != "audio/pcm" && typ != "application/octet-stream") {
		return nil, bad
	}
	pcm, err := io.ReadAll(io.LimitReader(resp.Body, maxInput*3/2+1))
	if err != nil || len(pcm) < 6 || len(pcm)%2 != 0 || len(pcm) > maxInput*3/2 {
		return nil, bad
	}
	return resample24(pcm), nil
}

func (b *backend) automation(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/bridge/status" {
		fields := map[string]any{}
		b.device.status(fields)
		respond(w, fields)
		return
	}
	var err error
	if r.URL.Path == "/bridge/announce" {
		raw, e := io.ReadAll(http.MaxBytesReader(w, r.Body, maxInput+46))
		if e != nil || !bytes.HasPrefix(raw, []byte("RIFF")) {
			w.WriteHeader(400)
			return
		}
		pcm, e := decode(raw)
		if e != nil {
			w.WriteHeader(400)
			return
		}
		err = b.announce(r.Context(), pcm)
	} else {
		var req serviceRequest
		if json.UnmarshalRead(http.MaxBytesReader(w, r.Body, 16<<10), &req) != nil {
			w.WriteHeader(400)
			return
		}
		err = b.action(r.Context(), req.Method, req.Args)
	}
	if err != nil {
		code := 409
		if errors.Is(err, errArgs) {
			code = 400
		}
		http.Error(w, err.Error(), code)
		return
	}
	respond(w, command{"accepted": true})
}

// Each group of three 24 kHz samples spans two 16 kHz sample periods.
func resample24(src []byte) []byte {
	out := make([]byte, len(src)/6*4)
	le := binary.LittleEndian
	for i, j := 0, 0; i+6 <= len(src); i, j = i+6, j+4 {
		a, b, c := int(int16(le.Uint16(src[i:]))), int(int16(le.Uint16(src[i+2:]))), int(int16(le.Uint16(src[i+4:])))
		le.PutUint16(out[j:], uint16((2*a+b)/3))
		le.PutUint16(out[j+2:], uint16((b+2*c)/3))
	}
	return out
}
