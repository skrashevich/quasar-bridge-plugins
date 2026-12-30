package main

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/coder/websocket"
)

type command = map[string]any

type execution struct {
	ID    string `json:"phrase_id"`
	Stage string `json:"stage"`
	Type  string `json:"current_command_type"`
	Done  int    `json:"commands_executed"`
	Left  int    `json:"commands_left"`
}
type clientReport struct {
	Callback string `json:"callback_data"`
	State    struct {
		Mic     *bool      `json:"mic_on"`
		Volume  *int       `json:"volume"`
		Demo    *bool      `json:"demo_mode"`
		Stereo  *bool      `json:"stereo_connected"`
		Running *execution `json:"phrase_executing"`
	} `json:"client_state"`
	Data struct {
		Bluetooth *struct {
			Connected bool `json:"connected"`
			Pairing   bool `json:"pairing"`
		} `json:"bluetooth"`
		Timer *struct {
			Time   int64 `json:"time"`
			Status int   `json:"status"`
		} `json:"timer"`
	} `json:"client_data"`
}

type receipt struct {
	id        [16]byte
	ack, done chan struct{}
	nonce     string
}

func (a *receipt) origin() string {
	u := a.id
	return fmt.Sprintf("%x-%x-%x-%x-%x", u[:4], u[4:6], u[6:8], u[8:10], u[10:])
}

type speaker struct {
	mu                 sync.Mutex
	peer               *websocket.Conn
	pending            *receipt
	report             clientReport
	updated            time.Time
	muteChanged        chan struct{}
	phase, player      string
	listenUntil        time.Time
	listenOrigin       string
	mediaPort, ttsPort int
	announcement       *clip
	clock              alarmClock
}

func (b *backend) firmware() bool { return b.stock == nil && (!b.managed || b.online != nil) }

func (d *speaker) online() bool { d.mu.Lock(); defer d.mu.Unlock(); return d.peer != nil }
func (d *speaker) microphone() (bool, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	mic := d.report.State.Mic
	return mic != nil && *mic, mic != nil
}
func (d *speaker) status(fields map[string]any) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.peer != nil {
		fields["connected"] = true
		fields["playback_state"] = d.player
		fields["capabilities"] = []string{"pause", "resume", "play", "stop", "next", "previous"}
		fields["link"] = "online"
	} else {
		fields["link"] = "offline"
	}
	if d.phase != "" {
		fields["phase"] = d.phase
	}
	if !d.updated.IsZero() {
		fields["updated"] = d.updated.UTC().Format(time.RFC3339)
	}
	if d.announcement != nil {
		fields["announcement"] = d.announcement.status
	}
	s := d.report.State
	if v := s.Volume; v != nil {
		fields["volume"] = strconv.Itoa(*v)
	}
	for k, v := range map[string]*bool{"mic_on": s.Mic, "demo_mode": s.Demo, "stereo_connected": s.Stereo} {
		if v != nil {
			fields[k] = strconv.FormatBool(*v)
		}
	}
	if bt := d.report.Data.Bluetooth; bt != nil {
		fields["bluetooth"] = strconv.FormatBool(bt.Connected)
		fields["pairing"] = strconv.FormatBool(bt.Pairing)
	}
	if x := s.Running; x != nil {
		fields["phrase_id"] = x.ID
		fields["stage"] = x.Stage
		fields["command"] = x.Type
		fields["commands_executed"] = strconv.Itoa(x.Done)
		fields["commands_left"] = strconv.Itoa(x.Left)
		fields["execution"] = fmt.Sprintf("%s %s · %d/%d", x.Stage, x.Type, x.Done, x.Left)
	}
	if t := d.report.Data.Timer; t != nil && t.Time > time.Now().Unix() {
		fields["timer_until"] = strconv.FormatInt(t.Time, 10)
	}
	if a := d.clock.current; a.At > time.Now().Unix() {
		fields["alarm"] = a.Kind + " " + time.Unix(a.At, 0).UTC().Format(time.RFC3339)
	}
}

func (b *backend) report(w http.ResponseWriter, r *http.Request) bool {
	if !b.firmware() {
		return true
	}
	var e clientReport
	err := json.UnmarshalRead(http.MaxBytesReader(w, r.Body, 64<<10), &e)
	if err != nil && !errors.Is(err, io.EOF) && r.ContentLength != 0 {
		w.WriteHeader(400)
		return false
	}
	d := b.device
	d.mu.Lock()
	if e.State.Mic != nil {
		old := d.report.State.Mic
		if old == nil || *old != *e.State.Mic {
			d.report.State.Mic = e.State.Mic
			if !*e.State.Mic {
				d.listenUntil = time.Time{}
			}
			select {
			case d.muteChanged <- struct{}{}:
			default:
			}
		}
	}
	if v := e.State.Volume; v != nil && *v >= 0 && *v <= 100 {
		d.report.State.Volume = v
	}
	if e.State.Demo != nil {
		d.report.State.Demo = e.State.Demo
	}
	if e.State.Stereo != nil {
		d.report.State.Stereo = e.State.Stereo
	}
	if e.Data.Bluetooth != nil {
		d.report.Data.Bluetooth = e.Data.Bluetooth
	}
	if e.State.Mic != nil || e.State.Volume != nil {
		d.updated = time.Now()
		d.report.Data.Timer = e.Data.Timer
	}
	x := e.State.Running
	if x != nil && len(x.Type) <= 64 && len(x.Stage) <= 32 && len(x.ID) <= 128 {
		d.report.State.Running = x
	}
	event := r.URL.Query().Get("event")
	callback := r.URL.Path == "/phrase/create/event" && x != nil && x.Type == "send_event" && x.Stage == "commands" && x.Left == 0 && x.Done > 0
	if a := d.pending; callback && x.Done == 1 && event == "qb_done" && a != nil && e.Callback == a.nonce && x.ID == a.origin() {
		select {
		case a.done <- struct{}{}:
		default:
		}
	}
	if a := d.announcement; callback && x.Done == 1 && event == "qb_announcement" && a != nil && e.Callback == a.id && x.ID == a.origin && a.status == "audio_served" && time.Since(a.started)+100*time.Millisecond >= pcmDuration(a.pcm) {
		a.status = "played"
		a.pcm = nil
	}
	d.mu.Unlock()
	if callback && event == "qb_played" {
		b.mu.Lock()
		p := b.current
		if p.live() && p.confirm && x.ID == p.id && e.Callback == p.callback && x.Done == 1 {
			select {
			case <-p.fetched:
				if started := p.started.Load(); started != nil && time.Since(*started)+100*time.Millisecond >= pcmDuration(p.result) {
					p.confirmed.Do(func() { close(p.played) })
				}
			default:
			}
		}
		b.mu.Unlock()
	}
	return true
}

func pcmDuration(pcm []byte) time.Duration { return time.Duration(len(pcm)) * time.Second / 32000 }

func (b *backend) connect(w http.ResponseWriter, r *http.Request) {
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer c.CloseNow()
	c.SetReadLimit(64 << 10)
	d := b.device
	if b.firmware() {
		d.mu.Lock()
		old := d.peer
		d.peer = c
		d.listenUntil = time.Time{}
		d.player = "stopped"
		// /start can race the WebSocket handshake. Keep that fresh snapshot.
		if old != nil || time.Since(d.updated) > 2*time.Second {
			d.report = clientReport{}
			d.updated = time.Time{}
		}
		d.mu.Unlock()
		if old != nil {
			old.CloseNow()
		}
		defer func() {
			d.mu.Lock()
			if d.peer == c {
				d.peer = nil
			}
			d.mu.Unlock()
		}()
		go d.restoreClock(c)
	}
	if b.online != nil {
		b.online.Add(1)
		defer b.online.Add(-1)
	}
	for {
		kind, buf, err := c.Read(r.Context())
		if err != nil {
			return
		}
		if kind == websocket.MessageBinary && len(buf) == 32 && binary.BigEndian.Uint32(buf) == 1 && binary.BigEndian.Uint32(buf[4:]) == 0 {
			d.mu.Lock()
			if a := d.pending; d.peer == c && a != nil && a.id == [16]byte(buf[16:]) {
				select {
				case a.ack <- struct{}{}:
				default:
				}
			}
			d.mu.Unlock()
		}
	}
}

func callbackCommand(event, nonce string) command {
	return command{"type": "send_event", "event": event, "callback_data": nonce}
}

var errOffline = errors.New("Нет локального соединения с Xiaomi.")
var errBusy = errors.New("Клиент Xiaomi занят.")
var errUnconfirmed = errors.New("Клиент не подтвердил команду.")

// Code 10 carries one queue. Transport ACK arrives even for a parser
// error. Require a second, correlated callback for synchronous controls.
func (d *speaker) push(ctx context.Context, commands []command, confirm bool, clip *clip) error {
	a := &receipt{ack: make(chan struct{}, 1), done: make(chan struct{}, 1), nonce: rand.Text()}
	rand.Read(a.id[:])
	if confirm {
		commands = append(commands, callbackCommand("qb_done", a.nonce))
	}
	body, err := json.Marshal(command{"commands": commands, "controls": []command{}, "skill": "push"})
	if err != nil {
		return err
	}
	frame := make([]byte, 32, len(body)+32)
	binary.BigEndian.PutUint32(frame, 10)
	binary.BigEndian.PutUint32(frame[4:], uint32(len(body)))
	copy(frame[16:], a.id[:])
	d.mu.Lock()
	c := d.peer
	if c == nil {
		d.mu.Unlock()
		return errOffline
	}
	if d.pending != nil || d.announcement.live() || time.Now().Before(d.listenUntil) {
		d.mu.Unlock()
		return errBusy
	}
	if len(commands) == 1 && commands[0]["type"] == "listen" {
		if d.report.State.Mic == nil || !*d.report.State.Mic {
			d.mu.Unlock()
			return errOffline
		}
		d.listenOrigin = a.origin()
		d.listenUntil = time.Now().Add(5 * time.Second)
	}
	if clip != nil {
		clip.origin = a.origin()
		d.announcement = clip
	}
	d.pending = a
	d.mu.Unlock()
	defer func() { d.mu.Lock(); d.pending = nil; d.mu.Unlock() }()
	ctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if c.Write(ctx, websocket.MessageBinary, append(frame, body...)) != nil {
		return errOffline
	}
	for _, signal := range []chan struct{}{a.ack, a.done} {
		select {
		case <-signal:
		case <-ctx.Done():
			return errUnconfirmed
		}
		if !confirm {
			break
		}
	}
	return nil
}

func (d *speaker) disconnect() {
	d.mu.Lock()
	c := d.peer
	d.peer = nil
	d.mu.Unlock()
	if c != nil {
		c.CloseNow()
	}
}
