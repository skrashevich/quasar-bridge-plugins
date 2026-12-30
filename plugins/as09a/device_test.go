package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json/v2"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	v1 "github.com/skrashevich/quasar-bridge/pkg/platform/v1"
)

func postDevice(b *backend, path string, body any) *httptest.ResponseRecorder {
	buf, _ := json.Marshal(body)
	r := httptest.NewRequest("POST", path, bytes.NewReader(buf))
	r.Header.Set("Authorization", "Bearer "+b.token)
	w := httptest.NewRecorder()
	b.ServeHTTP(w, r)
	return w
}
func reportFor(id, nonce string) command {
	return command{"callback_data": nonce, "client_state": command{"volume": 40, "mic_on": true,
		"phrase_executing": command{"phrase_id": id, "commands_executed": 1, "commands_left": 0, "current_command_type": "send_event", "stage": "commands"}},
		"client_data": command{"bluetooth": command{"connected": true, "pairing": false}}}
}
func TestFirmwareEventsAndMute(t *testing.T) {
	b := newBackend("abc", "direct")
	host, plugin := net.Pipe()
	defer host.Close()
	host.SetDeadline(time.Now().Add(3 * time.Second))
	reg := make(chan struct{})
	go b.run(plugin, func() { close(reg) })
	for _, method := range []string{"hello", "device.register"} {
		f, e := v1.Read(host)
		if e != nil || f.Method != method {
			t.Fatal(e, f.Method)
		}
		caps := []string{"input.pcm", "device.state"}
		if err := v1.Response(f.ID, v1.Result{Version: 1, DeviceID: "speaker", Capabilities: caps}).Write(host); err != nil {
			t.Fatal(err)
		}
	}
	<-reg
	last := ""
	for _, mic := range []bool{false, true} {
		body := reportFor("initial", "")
		body["client_state"].(command)["mic_on"] = mic
		w := postDevice(b, "/phrase/create/event?event=start", body)
		var reply struct {
			Result struct {
				ID    string      `json:"phrase_id"`
				Queue *nativePage `json:"phrase_result"`
			} `json:"result"`
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &reply) != nil || reply.Result.ID == "" || reply.Result.ID == last || reply.Result.Queue == nil || reply.Result.Queue.Commands == nil || reply.Result.Queue.Controls == nil || b.lookup() != nil {
			t.Fatal(w.Code, w.Body.String())
		}
		last = reply.Result.ID
		f, e := v1.Read(host)
		if e != nil || f.Method != "device.mute" || f.Params.Muted == nil || *f.Params.Muted == mic || f.Params.DeviceID != "speaker" {
			t.Fatal(e, f)
		}
		fields := command{}
		b.device.status(fields)
		if fields["bluetooth"] != "true" || fields["volume"] != "40" || fields["command"] != "send_event" {
			t.Fatal(fields)
		}
		if !mic && postDevice(b, "/phrase/create?activation_type=keyword", command{}).Code != 403 {
			t.Fatal("captured when muted")
		}
	}
	if postDevice(b, "/phrase/create?activation_type=listen_command", reportFor("other", "")).Code != 403 {
		t.Fatal("unsolicited listen accepted")
	}
}
func TestCorrelatedPlayback(t *testing.T) {
	b := newBackend("test", "direct")
	p := b.openClient(true, true, "", nil, true, false)
	p.result = make([]byte, 32000)
	close(p.ready)
	notify := func(id, nonce string, want bool) {
		t.Helper()
		if postDevice(b, "/phrase/create/event?event=qb_played", reportFor(id, nonce)).Code != 200 {
			t.Fatal("event")
		}
		select {
		case <-p.played:
			if !want {
				t.Fatal("premature playback")
			}
		default:
			if want {
				t.Fatal("missing confirmation")
			}
		}
	}
	notify(p.id, p.callback, false)
	p.started.Store(new(time.Now()))
	close(p.fetched)
	notify(p.id, p.callback, false)
	p.started.Store(new(time.Now().Add(-time.Second)))
	if !b.replyBusy() {
		t.Fatal("unconfirmed speech must not be interrupted")
	}
	notify("stale", p.callback, false)
	notify(p.id, "wrong", false)
	notify(p.id, p.callback, true)
	notify(p.id, p.callback, true)
	for range 256 {
		if b.replyBusy() {
			t.Fatal("already played speech blocked control")
		}
	}
	q := b.openClient(true, false, "", nil, true, true)
	q.endpoint.samples = 5 * 16000
	q.raw = []byte{0, 0}
	if !b.finish(q) || !q.silent || len(b.jobs) != 0 {
		t.Fatal("silence created a new turn")
	}
	w := postDevice(b, "/phrase/result?phrase_id="+q.id, command{})
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"commands":[]`) {
		t.Fatal(w.Code, w.Body.String())
	}
}
func TestCommandReceipt(t *testing.T) {
	b := newBackend("test", "direct")
	srv := httptest.NewServer(b)
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/connect", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer test"}}})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	for !b.device.online() && ctx.Err() == nil {
		time.Sleep(time.Millisecond)
	}
	result := make(chan error, 1)
	go func() { result <- b.action(ctx, "led", arguments{State: "error"}) }()
	kind, f, err := ws.Read(ctx)
	if err != nil || kind != websocket.MessageBinary || len(f) <= 32 || binary.BigEndian.Uint32(f) != 10 || int(binary.BigEndian.Uint32(f[4:])) != len(f)-32 {
		t.Fatal(err)
	}
	var payload nativePage
	if json.Unmarshal(f[32:], &payload) != nil || len(payload.Commands) != 2 || payload.Commands[0]["type"] != "led_animation" || payload.Commands[1]["type"] != "send_event" {
		t.Fatal("bad queue")
	}
	nonce := payload.Commands[1]["callback_data"].(string)
	a := receipt{id: [16]byte(f[16:32])}
	ack := make([]byte, 32)
	binary.BigEndian.PutUint32(ack, 1)
	copy(ack[16:], a.id[:])
	if err = ws.Write(ctx, websocket.MessageBinary, ack); err != nil {
		t.Fatal(err)
	}
	postDevice(b, "/phrase/create/event?event=qb_done", reportFor("other", nonce))
	select {
	case <-result:
		t.Fatal("ACK alone confirmed execution")
	case <-time.After(20 * time.Millisecond):
	}
	postDevice(b, "/phrase/create/event?event=qb_done", reportFor(a.origin(), nonce))
	if err = <-result; err != nil {
		t.Fatal(err)
	}
	if !b.device.listenUntil.IsZero() {
		t.Fatal("LED opened mic")
	}
}
func TestLocalControls(t *testing.T) {
	d := speaker{mediaPort: 18095}
	for _, u := range []string{"http://127.0.0.1:18094/a", "file:///tmp/a", "http://127.0.0.1:18095@remote/a", "https://127.0.0.1:18095/a", "http://127.0.0.1:18095/a http://evil/a"} {
		if d.playlist(u) != nil {
			t.Errorf("allowed %s", u)
		}
	}
	if d.playlist("http://127.0.0.1:18095/a") == nil || mediaCommand(arguments{Action: "listen"}) != nil || mediaCommand(arguments{Action: "shuffle_off"}) != nil {
		t.Fatal("command scope")
	}
	if !errors.Is(d.schedule(t.Context(), "timer", arguments{Seconds: -1}), errArgs) {
		t.Fatal("bad timer accepted")
	}
	dir := t.TempDir()
	d.clock.load(dir)
	want := deadline{"alarm", time.Now().Unix() + 120}
	if d.clock.save(want) != nil {
		t.Fatal("save")
	}
	var restored alarmClock
	restored.load(dir)
	if restored.current != want {
		t.Fatal(restored.current)
	}
	if err := restored.save(deadline{}); err != nil {
		t.Fatal(err)
	}
	var stopped alarmClock
	stopped.load(dir)
	if stopped.current.At != 0 {
		t.Fatal("resurrected alarm")
	}
	if _, err := (thresholds{Playing: 1001}).flags(); err == nil {
		t.Fatal("invalid threshold")
	}
	if flags, err := (thresholds{Playing: 230, SP: 970, Raw: true}).flags(); err != nil || strings.Join(flags, " ") != "-kws_threshold_playback=0.230 -kws_sp_threshold=0.970 -disable_opus=true" {
		t.Fatal(flags)
	}
}
func TestLocalVoice(t *testing.T) {
	now := time.Date(2026, 1, 1, 16, 30, 0, 0, time.UTC)
	for _, tc := range []struct {
		text, key string
		args      arguments
	}{
		{"поставь таймер на пять минут", "timer", arguments{Seconds: 300}},
		{"таймер на 45 секунд", "timer", arguments{Seconds: 45}},
		{"поставь будильник на семь утра", "alarm", arguments{At: "2026-01-02T07:00:00+03:00"}},
		{"будильник на 21:00", "alarm", arguments{At: "2026-01-01T21:00:00+03:00"}},
		{"поставь на паузу", "media", arguments{Action: "pause"}},
		{"не ставь таймер на пять минут", "", arguments{}},
		{"что значит отмени таймер", "", arguments{}},
	} {
		if k, a := localIntent(tc.text, "+03:00", now); k != tc.key || a != tc.args {
			t.Errorf("%s got %s %+v", tc.text, k, a)
		}
	}
	if k, _ := localIntent("будильник на 12:00", "", now); k != "" {
		t.Fatal("guessed time zone")
	}
}
