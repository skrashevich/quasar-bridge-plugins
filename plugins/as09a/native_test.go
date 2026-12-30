package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json/v2"
	"fmt"
	"github.com/skrashevich/quasar-bridge/pkg/platform/audio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/skrashevich/quasar-bridge/pkg/platform/v1"
)

func testNative(t *testing.T, mode string, handler http.HandlerFunc) *nativeClient {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return newNative(srv.Listener.Addr().(*net.TCPAddr).Port, "server-token", mode)
}

func TestNativeAudio(t *testing.T) {
	pcm := bytes.Repeat([]byte{1, 2, 3, 4}, 220003)
	var got bytes.Buffer
	var chunks, pages, streams atomic.Int32
	n := testNative(t, "audio", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.Header.Get("Authorization") != "Bearer server-token" || q.Get("device_id") != "as09a-speaker" {
			t.Error("wrong upstream credentials")
		}
		switch r.Method + " " + r.URL.Path {
		case "POST /phrase/create":
			fmt.Fprint(w, `{"result":{"phrase_id":"id&x","status":1}}`)
		case "POST /phrase/add":
			if q.Get("phrase_id") != "id&x" || q.Get("chunk_num") != strconv.Itoa(int(chunks.Add(1))-1) {
				t.Error("sequence")
			}
			chunk, _ := io.ReadAll(r.Body)
			data, err := decode(chunk)
			if err != nil || len(chunk) > 128<<10 {
				t.Error("bad chunk")
			}
			got.Write(data)
			if q.Get("last") == "1" {
				fmt.Fprint(w, `{"result":{"status":6}}`)
			} else {
				fmt.Fprint(w, `{"result":{"status":2}}`)
			}
		case "GET /phrase/result":
			if !bytes.Equal(got.Bytes(), pcm) {
				t.Error("audio was changed or truncated")
			}
			fmt.Fprint(w, `{"result":{"page_token":"id/1","asr_text":"новая команда","skill":"test"}}`)
		case "POST /phrase/commands":
			page := pages.Add(1)
			body, _ := io.ReadAll(r.Body)
			if string(body) != fmt.Sprintf(`{"page_token":"id/%d"}`, page) {
				t.Error("page token", string(body))
			}
			switch page {
			case 1:
				fmt.Fprint(w, `{"result":{"page_token":"id/2","commands":[]}}`)
			case 2:
				fmt.Fprint(w, `{"result":{"page_token":"id/3","commands":[{"type":"tts","stream_id":"a&b","text":"один"}]}}`)
			default:
				fmt.Fprint(w, `{"result":{"commands":[{"type":"tts","stream_id":"c"},{"type":"listen"},{"type":"play","url":"https://example.invalid"}],"controls":[{"type":"pause_control"}]}}`)
			}
		case "GET /stream":
			if streams.Add(1) == 1 {
				if q.Get("stream_id") != "a&b" {
					t.Error("bad stream")
				}
				w.Write(silence())
			} else {
				w.Write(append(wavHeader(4), 1, 2, 3, 4))
			}
		default:
			t.Error("unexpected request", r.URL.Path)
			w.WriteHeader(400)
		}
	})
	reply := n.forward(t.Context(), "новая команда", pcm)
	if reply.status != "handled" || reply.heard != "новая команда" || reply.skill != "test" || len(reply.commands) != 2 || len(reply.controls) != 1 || len(reply.streams) != 2 || streams.Load() != 2 || pages.Load() != 3 {
		t.Fatalf("wrong outcome %s, streams=%d pages=%d", reply.status, streams.Load(), pages.Load())
	}
	one := reply.commands[0]["stream_id"].(string)
	if len(reply.streams[one]) != 19200 || one == "a&b" || len(reply.streams[reply.last]) != 4 {
		t.Fatal("wrong local stream mapping")
	}
}

func TestNativeTerminalResults(t *testing.T) {
	for _, tc := range []struct {
		name, body, expected string
		code                 int
	}{
		{"denied", "", "refused", 403},
		{"no skill", `{"result":{"commands":[]}}`, "refused", 200},
		{"invalid", `{"result":{}}`, "unknown", 200},
		{"redirect", "", "unknown", 302},
		{"unsupported", `{"result":{"commands":[{"type":"listen"}]}}`, "refused", 200},
		{"fail after send", "", "unknown", 500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			n := testNative(t, "text", func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Location", "/retry")
				w.WriteHeader(tc.code)
				fmt.Fprint(w, tc.body)
			})
			if reply := n.forward(t.Context(), "сколько осталось?", nil); reply.status != tc.expected || calls.Load() != 1 {
				t.Fatal(reply.status, calls.Load())
			}
		})
	}
	n := testNative(t, "audio", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) })
	if reply := n.forward(t.Context(), "проверка", []byte{1, 2}); reply.status != "unavailable" {
		t.Fatal(reply.status)
	}
}

func request(t *testing.T, b *backend, method, path string, data []byte, want int) []byte {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), method, path, bytes.NewReader(data))
	r.Header.Set("Authorization", "Bearer "+b.token)
	w := httptest.NewRecorder()
	b.ServeHTTP(w, r)
	if w.Code != want {
		t.Fatalf("%s: got %d want %d", path, w.Code, want)
	}
	return w.Body.Bytes()
}

type peer struct {
	t *testing.T
	net.Conn
}

func (p peer) read(method string) v1.Frame {
	p.t.Helper()
	f, err := v1.Read(p.Conn)
	if err != nil || f.Method != method {
		p.t.Fatalf("want %s got %s %v", method, f.Method, err)
	}
	return f
}
func (p peer) send(m v1.Message) {
	p.t.Helper()
	if err := m.Write(p.Conn); err != nil {
		p.t.Fatal(err)
	}
}
func startPeer(t *testing.T, b *backend, grant bool) peer {
	t.Helper()
	host, adapter := net.Pipe()
	t.Cleanup(func() { host.Close() })
	host.SetDeadline(time.Now().Add(5 * time.Second))
	ready := make(chan struct{})
	go b.run(adapter, func() { close(ready) })
	p := peer{t, host}
	hello := p.read("hello")
	caps := hello.Params.Capabilities
	if slices.Contains(caps, "native.forward") != (b.upstream != nil || b.stock != nil) {
		t.Fatal("wrong native capability")
	}
	if !grant {
		caps = []string{"input.text", "output.pcm", "output.stop"}
	}
	p.send(v1.Response(hello.ID, v1.Result{Version: 1, Capabilities: caps}))
	reg := p.read("device.register")
	p.send(v1.Response(reg.ID, v1.Result{DeviceID: "dev", Capabilities: caps}))
	select {
	case <-ready:
	case <-time.After(time.Second):
		t.Fatal("adapter did not register")
	}
	return p
}

func TestNativeIPC(t *testing.T) {
	for _, mode := range []string{"disabled", "denied", "cancel", "success"} {
		t.Run(mode, func(t *testing.T) {
			b := newBackend("local", "direct")
			var calls atomic.Int32
			started := make(chan struct{})
			cancelled := make(chan struct{})
			done := make(chan struct{})
			if mode != "disabled" {
				b.upstream = testNative(t, "text", func(w http.ResponseWriter, r *http.Request) {
					if calls.Add(1) != 1 {
						t.Error("replayed")
						return
					}
					raw, _ := io.ReadAll(r.Body)
					if r.URL.Path != "/phrase/create/text" || string(raw) != `{"text":"решение Bridge"}` {
						t.Errorf("bad text %q", raw)
					}
					close(started)
					select {
					case <-r.Context().Done():
						close(cancelled)
					case <-done:
						fmt.Fprint(w, `{"result":{"phrase_result":{"commands":[{"type":"text","text":"готово"}]}}}`)
					case <-time.After(3 * time.Second):
						t.Error("native request left running")
					}
				})
			}
			p := startPeer(t, b, mode != "denied")
			if mode == "denied" {
				request(t, b, "POST", "/phrase/create", nil, 403)
			}
			request(t, b, "POST", "/phrase/create/text", []byte(`{"text":"исходная команда"}`), 200)
			id := "?phrase_id=" + b.lookup().id
			begin := p.read("input.begin")
			if begin.Params.Source != "text" || begin.Params.StreamID != 0 {
				t.Fatal("wrong input")
			}
			p.send(v1.Response(begin.ID, v1.Result{TurnID: "turn"}))
			if p.read("input.final").Params.Text != "исходная команда" {
				t.Fatal("missing final")
			}
			forward := func(turn string) bool {
				p.send(v1.Request("h:1", "native.forward", v1.Params{DeviceID: "dev", TurnID: turn, Text: "решение Bridge"}))
				return p.read("").Result.Accepted
			}
			if forward("stale") {
				t.Fatal("accepted wrong turn")
			}
			if mode == "denied" || mode == "disabled" {
				if forward("turn") || calls.Load() != 0 {
					t.Fatal("forwarded without grant")
				}
				return
			}
			if !forward("turn") {
				t.Fatal("rejected")
			}
			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("no request")
			}
			if forward("turn") {
				t.Fatal("duplicate")
			}
			p.send(v1.Request("h:2", "ping", v1.Params{}))
			if p.read("").ID != "h:2" {
				t.Fatal("blocked IPC")
			}
			if mode == "cancel" {
				request(t, b, "POST", "/phrase/cancel"+id, nil, 200)
				if p.read("input.cancel").Params.TurnID != "turn" {
					t.Fatal("bad cancel")
				}
				select {
				case <-cancelled:
				case <-time.After(time.Second):
					t.Fatal("upstream still running")
				}
				request(t, b, "GET", "/phrase/result"+id, nil, 404)
				return
			}
			close(done)
			result := p.read("native.result")
			if result.Params.DeviceID != "dev" || result.Params.TurnID != "turn" || result.Params.Status != "handled" {
				t.Fatal("bad result")
			}
			p.send(v1.Event("turn.finished", *result.Params))
			for range 2 {
				reply := request(t, b, "GET", "/phrase/result"+id, nil, 200)
				if !strings.Contains(string(reply), "готово") {
					t.Fatal(string(reply))
				}
			}
			if calls.Load() != 1 || b.create() == nil {
				t.Fatal("duplicate or blocked")
			}
		})
	}
}

func TestCaptureAndLegacy(t *testing.T) {
	b := newBackend("local", "paged")
	request(t, b, "POST", "/phrase/create/text", []byte("{}"), 400)
	request(t, b, "POST", "/phrase/create/event", nil, 200)
	request(t, b, "POST", "/phrase/create/0chunk", []byte("zero"), 200)
	p := b.lookup()
	path := "/phrase/add?phrase_id=" + p.id
	request(t, b, "POST", path+"&chunk_num=0", []byte("zero"), 200)
	request(t, b, "POST", path+"&status=END_OF_PHRASE", []byte("one"), 200)
	if job := <-b.jobs; string(job.raw) != "zeroone" {
		t.Fatal("lost initial chunk")
	}
	p.cancel()
	request(t, b, "POST", "/phrase/create?activation_type=keyword", nil, 200)
	p = b.lookup()
	path = "/phrase/add?phrase_id=" + p.id + "&chunk_num="
	request(t, b, "POST", path+"0", []byte("garbage"), 400)
	for i := range 50 {
		pcm := make([]byte, 2560)
		if i == 0 {
			pcm = make([]byte, 48000)
		} else if i < 27 {
			pcm = bytes.Repeat([]byte{3, 20}, 1280)
		}
		wav := append(wavHeader(len(pcm)), pcm...)
		var ack struct {
			Result struct {
				Status int `json:"status"`
			} `json:"result"`
		}
		u := path + strconv.Itoa(i)
		result := request(t, b, "POST", u, wav, 200)
		if json.Unmarshal(result, &ack) != nil {
			t.Fatal("bad ack")
		}
		if ack.Result.Status == 6 {
			if i < 35 || !bytes.Equal(result, request(t, b, "POST", u, wav, 200)) || len(b.jobs) != 1 || len((<-b.jobs).raw) != i*2560 {
				t.Fatal("wrong endpoint")
			}
			return
		}
		if ack.Result.Status != 2 {
			t.Fatal("wrong progress")
		}
	}
	t.Fatal("no endpoint")
}

func TestXiaomiChunkFormats(t *testing.T) {
	// A 10 ms Opus pre-skip and 10 ms of end padding on an independent stream.
	ogg := silence()
	ogg[5] = 4
	binary.LittleEndian.PutUint64(ogg[6:], 590*48)
	binary.LittleEndian.PutUint16(ogg[27+32+10:], 480)
	binary.LittleEndian.PutUint32(ogg[22:], audio.Checksum(ogg))
	if pcm, err := capturePCM(ogg); err != nil || len(pcm) != 580*32 {
		t.Fatal("bad opus trimming", len(pcm), err)
	}
	binary.LittleEndian.PutUint64(ogg[6:], 650*48)
	binary.LittleEndian.PutUint32(ogg[22:], audio.Checksum(ogg))
	if _, err := capturePCM(ogg); err == nil {
		t.Fatal("unsupported granule")
	}
	wav := wavHeader(4)
	binary.LittleEndian.PutUint32(wav[4:], 42)
	binary.LittleEndian.PutUint32(wav[16:], 18)
	wav = append(append(wav[:36:36], 0, 0), wav[36:]...)
	wav = append(wav, 1, 2, 3, 4)
	if pcm, err := capturePCM(wav); err != nil || !bytes.Equal(pcm, []byte{1, 2, 3, 4}) {
		t.Fatal("WAVEFORMATEX", err)
	}
	speech := bytes.Repeat([]byte{1, 10}, 16000)
	if !bytes.Equal(afterKeyword(speech), speech) {
		t.Fatal("truncated speech")
	}
	tail := append(bytes.Clone(speech[:100*32]), make([]byte, 500*32)...)
	if p := afterKeyword(append(tail, speech...)); len(p) != len(speech)+200*32 || !bytes.HasSuffix(p, speech) {
		t.Fatal("keyword tail")
	}
}
