package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json/v2"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/skrashevich/quasar-bridge/pkg/platform/audio"
	v1 "github.com/skrashevich/quasar-bridge/pkg/platform/v1"
)

func (s *phrases) create() *phrase { return s.open(false, false, "") }

// A small self-contained Ogg stream with 30 Opus silence packets.
func silence() []byte {
	page := make([]byte, 27)
	copy(page, "OggS")
	page[26] = 32
	page = append(page, 19, 16)
	page = append(page, bytes.Repeat([]byte{3}, 30)...)
	header := make([]byte, 19)
	copy(header, "OpusHead")
	header[8], header[9] = 1, 1
	page = append(page, header...)
	tags := make([]byte, 16)
	copy(tags, "OpusTags")
	page = append(page, tags...)
	page = append(page, bytes.Repeat([]byte{0xf8, 0xff, 0xfe}, 30)...)
	binary.LittleEndian.PutUint32(page[22:], audio.Checksum(page))
	return page
}

// Exercise the adapter from both sides, using only the public Bridge API.
func TestVoiceTurn(t *testing.T) {
	const token = "standalone-bridge-test-token"
	b := newBackend(token, "direct")
	host, adapter := net.Pipe()
	defer host.Close()
	if err := host.SetDeadline(time.Now().Add(8 * time.Second)); err != nil {
		t.Fatal(err)
	}
	registered := make(chan struct{})
	go b.run(adapter, func() { close(registered) })
	read := func(method string) v1.Frame {
		t.Helper()
		f, err := v1.Read(host)
		if err != nil || f.Method != method {
			t.Fatalf("expected %q, got %q: %v", method, f.Method, err)
		}
		return f
	}
	send := func(m v1.Message) {
		t.Helper()
		if err := m.Write(host); err != nil {
			t.Fatal(err)
		}
	}
	hello := read("hello")
	if hello.Params.Adapter != "as09a" {
		t.Fatal("wrong adapter")
	}
	send(v1.Response(hello.ID, v1.Result{Version: 1}))
	reg := read("device.register")
	if reg.Params.Model != "as09a" || reg.Params.Endpoint != "speaker" || reg.Params.Language != "ru" {
		t.Fatal("wrong profile")
	}
	send(v1.Response(reg.ID, v1.Result{DeviceID: "device"}))
	select {
	case <-registered:
	case <-time.After(2 * time.Second):
		t.Fatal("no registration")
	}
	server := httptest.NewServer(b)
	defer server.Close()
	base := server.URL
	ogg := silence()
	pcm, err := audio.Decode(ogg)
	if err != nil || len(pcm) != 19200 {
		t.Fatalf("fixture: %v (%d)", err, len(pcm))
	}
	client := &http.Client{Timeout: 5 * time.Second}
	call := func(method, path string, body []byte, want int) []byte {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, base+path, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if want != 401 {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, err := io.ReadAll(res.Body)
		if err != nil || res.StatusCode != want {
			t.Fatalf("%s status %d, %v", path, res.StatusCode, err)
		}
		return b
	}
	call("POST", "/phrase/create", nil, 401)
	var created struct {
		Result struct {
			ID string `json:"phrase_id"`
		} `json:"result"`
	}
	if json.Unmarshal(call("POST", "/phrase/create", []byte("{}"), 200), &created) != nil || created.Result.ID == "" {
		t.Fatal("missing phrase ID")
	}
	suffix := "?phrase_id=" + created.Result.ID
	add := "/phrase/add" + suffix + "&chunk_num="
	call("POST", add+"1", ogg, 409)
	call("POST", add+"0", ogg[:19], 200)
	call("POST", add+"0", ogg[:18], 409)
	for range 2 {
		call("POST", add+"1&last=1", ogg[19:], 200)
	}

	begin := read("input.begin")
	input := begin.Params
	if input.DeviceID != "device" || input.Source != "pcm" || input.StreamID < v1.AdapterStream || input.Format != v1.Mono16K() {
		t.Fatal("invalid stream")
	}
	send(v1.Response(begin.ID, v1.Result{TurnID: "turn", Credits: 3200}))
	var got []byte
	var seq uint32
	for len(got) < len(pcm) {
		frame := read("")
		if frame.StreamID != input.StreamID || frame.Seq != seq || len(frame.PCM) == 0 || len(frame.PCM) > 3200 {
			t.Fatal("invalid input chunk")
		}
		got = append(got, frame.PCM...)
		seq++
		if len(got) < len(pcm) {
			send(v1.Event("stream.credit", v1.Params{DeviceID: "device", TurnID: "turn", StreamID: input.StreamID, Bytes: len(frame.PCM)}))
		}
	}
	end := read("input.end").Params
	if end.LastSeq == nil || *end.LastSeq != seq-1 || !bytes.Equal(got, pcm) {
		t.Fatal("bad input")
	}
	out := v1.Params{DeviceID: "device", TurnID: "turn", OutputID: "output", StreamID: 1, Mode: "pcm", Format: v1.Mono16K()}
	send(v1.Request("h:1", "output.speak", out))
	if ack := read(""); ack.ID != "h:1" || ack.Result == nil || !ack.Result.Accepted || ack.Result.Credits < 3200 {
		t.Fatal("output declined")
	}
	// A distinguishable response catches accidental input echo.
	answer := bytes.Repeat([]byte{1, 2, 3, 4}, 2400)
	for i := range 3 {
		if err := (v1.Frame{StreamID: out.StreamID, Seq: uint32(i), PCM: answer[i*3200 : (i+1)*3200]}).Write(host); err != nil {
			t.Fatal(err)
		}
		if credit := read("stream.credit").Params; credit.StreamID != out.StreamID || credit.Bytes != 3200 {
			t.Fatal("missing credit")
		}
	}
	out.LastSeq = new(uint32(2))
	send(v1.Event("output.end", out))
	result := call("GET", "/phrase/result"+suffix, nil, 200)
	if !bytes.Equal(call("GET", "/phrase/result"+suffix, nil, 200), result) {
		t.Fatal("result changed on retry")
	}
	var cmd struct {
		Result struct {
			Commands []struct {
				ID string `json:"stream_id"`
			} `json:"commands"`
		} `json:"result"`
	}
	if json.Unmarshal(result, &cmd) != nil || len(cmd.Result.Commands) != 1 {
		t.Fatalf("commands missing: %s", result)
	}
	for range 2 {
		wav := call("GET", "/stream"+suffix+"&stream_id="+cmd.Result.Commands[0].ID, nil, 200)
		decoded, err := decode(wav)
		if err != nil || !bytes.Equal(decoded, answer) {
			t.Fatalf("bad WAV response %d: %v", len(wav), err)
		}
	}

	if read("output.delivery").Params.Stage != "audio_served" || read("output.finished").Params.Status != "unconfirmed" {
		t.Fatal("wrong delivery status")
	}
	send(v1.Event("turn.finished", v1.Params{DeviceID: "device", TurnID: "turn"}))
	// Any duplicate delivery or duplicate turn would precede this response.
	send(v1.Request("h:2", "ping", v1.Params{}))
	if f := read(""); f.ID != "h:2" || f.Result == nil || !f.Result.Accepted {
		t.Fatal("duplicate execution")
	}
}

func TestResultProfiles(t *testing.T) {
	for _, profile := range []string{"direct", "nested", "paged"} {
		t.Run(profile, func(t *testing.T) {
			b := newBackend("test", profile)
			p := b.create()
			request := func(method, path, body string, status int) string {
				t.Helper()
				r := httptest.NewRequest(method, path, strings.NewReader(body))
				r.Header.Set("Authorization", "Bearer test")
				w := httptest.NewRecorder()
				b.ServeHTTP(w, r)
				if w.Code != status {
					t.Errorf("%s: status %d, expected %d", path, w.Code, status)
				}
				return w.Body.String()
			}
			suffix := "?phrase_id=" + p.id
			add := "/phrase/add" + suffix + "&chunk_num="
			for i := range 12 {
				data := request("POST", add+strconv.Itoa(i), "part", 200)
				if !strings.Contains(data, `"status":1`) || len(b.jobs) != 0 {
					t.Fatal("stopped at chunk", i)
				}
			}
			var wg sync.WaitGroup
			for range 8 {
				wg.Go(func() {
					data := request("POST", add+"12&last=1", "end", 200)
					if !strings.Contains(data, `"status":4`) {
						t.Error("unexpected end status", data)
					}
				})
			}
			wg.Wait()
			if len(b.jobs) != 1 || <-b.jobs != p {
				t.Fatal("expected a single submitted job")
			}
			result := "/phrase/result" + suffix
			commands := "/phrase/commands"
			page := `{"page_token":"` + p.page + `"}`
			if profile == "paged" {
				first := request("GET", result, "", 200)
				if !strings.Contains(first, p.page) || !strings.Contains(first, `"commands":[]`) {
					t.Fatal("bad first page", first)
				}
				request("POST", commands+suffix, `{"page_token":"`+p.id+`/wrong"}`, 404)
				request("POST", commands+"?phrase_id=other", page, 404)
				request("GET", commands+suffix, "", 404)
				if got := request("POST", commands, page, 200); got != first {
					t.Fatal("changed pending page")
				}
			} else {
				request("POST", commands, page, 404)
			}
			p.result = []byte{1, 2, 3, 4}
			close(p.ready)
			read := func() string {
				if profile == "paged" {
					return request("POST", commands, page, 200)
				}
				return request("GET", result, "", 200)
			}
			reply := read()
			if !strings.Contains(reply, p.stream) || strings.Contains(reply, "page_token") || strings.Contains(reply, "phrase_result") != (profile == "nested") {
				t.Fatal("bad envelope", reply)
			}
			if profile == "paged" && request("GET", commands+"?page_token="+p.page, "", 200) != reply {
				t.Fatal("page differs between GET and POST")
			}
			request("GET", "/stream?stream_id=wrong", "", 404)
			wav := request("GET", "/stream?stream_id="+p.stream, "", 200)
			if len(wav) != 48 || read() != reply || len(b.jobs) != 0 {
				t.Fatal("unstable replay")
			}
			if b.create() == nil {
				t.Fatal("next phrase not accepted")
			}
			request("POST", commands, page, 404)
			request("GET", result, "", 404)
			request("GET", "/stream?stream_id="+p.stream, "", 404)
		})
	}
}
