package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skrashevich/quasar-bridge-plugins/plugins/as09a/speech"
	v1 "github.com/skrashevich/quasar-bridge/pkg/platform/v1"
	"google.golang.org/grpc"
)

type scriptedASR struct {
	speech.UnimplementedRecognizerServer
	mode  string
	pcm   []byte
	abort atomic.Bool
}

func (a *scriptedASR) Speech(s grpc.BidiStreamingServer[speech.SpeechRequest, speech.SpeechResponse]) error {
	msg, err := s.Recv()
	if err != nil || msg.GetInit() == nil {
		return speech.ErrRecognition
	}
	if err = s.Send(&speech.SpeechResponse{Payload: &speech.SpeechResponse_Init{Init: &speech.SpeechResponseInit{PhraseId: "test"}}}); err != nil {
		return err
	}
	var pcm []byte
	for i := 0; ; i++ {
		req, err := s.Recv()
		if err != nil {
			return err
		}
		if req.GetEos() != nil {
			break
		}
		part := req.GetChunk()
		if part == nil || int(part.ChunkNum) != i || len(part.Data) > 16000 {
			return speech.ErrRecognition
		}
		pcm = append(pcm, part.Data...)
	}
	if !bytes.Equal(pcm, a.pcm) {
		return speech.ErrRecognition
	}
	sendText := func(text string) error {
		return s.Send(&speech.SpeechResponse{Payload: &speech.SpeechResponse_TextSoFar{TextSoFar: &speech.SpeechResponseTextSoFar{Text: text}}})
	}
	if err = sendText("включи свет"); err != nil {
		return err
	}
	switch a.mode {
	case "partial":
		return nil
	case "commands":
		return s.Send(&speech.SpeechResponse{Payload: &speech.SpeechResponse_Commands{Commands: &speech.Empty{}}})
	case "silence":
		err = sendText(" ")
	case "stalled":
		<-s.Context().Done()
		return s.Context().Err()
	default:
		err = sendText("  поздоровайся со мной ")
	}
	if err != nil {
		return err
	}
	if err = s.Send(&speech.SpeechResponse{Payload: &speech.SpeechResponse_Eos{Eos: &speech.Empty{}}}); err != nil {
		return err
	}
	req, err := s.Recv()
	if err != nil || req.GetAbort().GetReason() != "recognition_only" {
		return speech.ErrRecognition
	}
	a.abort.Store(true)
	if _, err = s.Recv(); err != io.EOF {
		return speech.ErrRecognition
	}
	finish := &speech.SpeechResponseFinish{Continuation: &speech.SpeechResponseFinish_Abort{Abort: req.GetAbort()}}
	switch a.mode {
	case "missing":
		return nil
	case "result":
		finish.Continuation = &speech.SpeechResponseFinish_Result{Result: &speech.Empty{}}
	case "wrong":
		finish.GetAbort().Reason = "other"
	}
	if err := s.Send(&speech.SpeechResponse{Payload: &speech.SpeechResponse_Finish{Finish: finish}}); err != nil {
		return err
	}
	if a.mode == "late" {
		return sendText("late")
	}
	if a.mode == "failure" {
		return speech.ErrRecognition
	}
	return nil
}
func (a *scriptedASR) start(t *testing.T) recognizer {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	speech.RegisterRecognizerServer(srv, a)
	go srv.Serve(l)
	t.Cleanup(srv.Stop)
	return func(ctx context.Context, pcm []byte) (string, error) {
		return recognizeGRPC(ctx, l.Addr().String(), pcm)
	}
}
func TestGRPCRecognition(t *testing.T) {
	for _, mode := range []string{"ok", "partial", "commands", "silence", "missing", "wrong", "result", "late", "failure", "stalled"} {
		t.Run(mode, func(t *testing.T) {
			a := &scriptedASR{mode: mode, pcm: bytes.Repeat([]byte{1, 2}, 48001)}
			timeout := 3 * time.Second
			if mode == "stalled" {
				timeout = 200 * time.Millisecond
			}
			ctx, cancel := context.WithTimeout(t.Context(), timeout)
			defer cancel()
			text, err := a.start(t)(ctx, a.pcm)
			if mode == "ok" {
				if err != nil || text != "поздоровайся со мной" || !a.abort.Load() {
					t.Fatal("unconfirmed or wrong final", err)
				}
			} else if err == nil || text != "" {
				t.Fatal("unsafe result", text)
			}
		})
	}
}

func TestRemoteASR(t *testing.T) {
	pcm := bytes.Repeat([]byte{3, 5}, maxInput/2)
	var count atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		body, _ := io.ReadAll(r.Body)
		got, err := decode(body)
		if err != nil || !bytes.Equal(pcm, got) || r.Method != "POST" || r.Header.Get("Authorization") != "" {
			t.Error("wrong audio or leaked credentials")
		}
		switch r.URL.Path {
		case "/asr":
			fmt.Fprint(w, `{"text":"  привет ","ms":9}`)
		case "/redirect":
			http.Redirect(w, r, "/asr", 307)
		case "/empty":
			fmt.Fprint(w, `{"text":""}`)
		case "/error":
			fmt.Fprint(w, `{"text":"unsafe","error":"failed"}`)
		case "/big":
			fmt.Fprint(w, `{"text":"`+strings.Repeat("x", 70000)+`"}`)
		default:
			w.WriteHeader(503)
		}
	}))
	defer srv.Close()
	for i, path := range []string{"/asr", "/redirect", "/empty", "/error", "/big", "/fail"} {
		text, err := speech.ASR(t.Context(), srv.URL+path, pcm)
		if count.Load() != int32(i+1) || (path == "/asr") != (err == nil && text == "привет") || (path != "/asr" && (err == nil || text != "")) {
			t.Fatal(path, text, err)
		}
	}
}

func TestRecognitionLifecycle(t *testing.T) {
	for _, mode := range []string{"cancel", "mute", "disconnect", "unavailable", "denied", "text", "busy"} {
		t.Run(mode, func(t *testing.T) {
			b := newBackend("local", "direct")
			started, done := make(chan struct{}), make(chan struct{})
			b.recognize = func(ctx context.Context, _ []byte) (string, error) {
				close(started)
				defer close(done)
				if mode == "unavailable" {
					return "partial", speech.ErrRecognition
				}
				<-ctx.Done()
				return "stale", nil
			}
			h := startPeer(t, b, mode != "denied")
			if mode == "text" {
				b.open(false, false, "ready")
			} else {
				a := b.open(true, false, "")
				a.raw = []byte{1, 2, 3, 4}
				b.enqueue(a)
				if mode == "denied" {
					select {
					case <-a.ready:
					case <-time.After(time.Second):
						t.Fatal("still pending")
					}
					if a.live() {
						t.Fatal("no microphone grant")
					}
					return
				}
			}
			m := h.read("input.begin")
			if m.Params.Source != "text" || m.Params.StreamID != 0 {
				t.Fatal("expected text turn")
			}
			if mode == "busy" {
				h.send(v1.Response(m.ID, v1.Result{}))
				h.send(v1.Request("ping", "ping", v1.Params{}))
				h.read("")
				select {
				case <-started:
					t.Fatal("sent audio without host acceptance")
				default:
				}
				return
			}
			h.send(v1.Response(m.ID, v1.Result{TurnID: "t"}))
			if mode == "text" {
				if h.read("input.final").Params.Text != "ready" {
					t.Fatal("wrong transcript")
				}
				return
			}
			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("no ASR")
			}
			if mode != "unavailable" {
				h.send(v1.Request("ping", "ping", v1.Params{}))
				h.read("")
			}
			switch mode {
			case "mute":
				b.device.mu.Lock()
				b.device.report.State.Mic = new(false)
				b.device.mu.Unlock()
				b.device.muteChanged <- struct{}{}
				h.read("device.mute")
			case "cancel":
				b.lookup().cancel()
			case "disconnect":
				h.Close()
			}
			if mode != "disconnect" {
				h.read("input.cancel")
			}
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("ASR did not stop")
			}
		})
	}
}

func TestCaptureProfile(t *testing.T) {
	for _, tc := range []struct {
		name   string
		forced bool
		port   int
	}{
		{"", false, 0}, {"auto", false, 0}, {"xiaomi", true, 0},
		{"grpc", false, 18082}, {"xiaomi-grpc", true, 18082},
		{"asr-http", false, 8082}, {"xiaomi-asr-http", true, 8082},
	} {
		forced, rec, port, err := captureProfile(tc.name)
		if err != nil || forced != tc.forced || port != tc.port || (rec == nil) != (port == 0) {
			t.Fatal(tc.name)
		}
		cfg := settings{Capture: tc.name, Client: "http", Token: strings.Repeat("x", 24), Port: 19090}
		if _, err := cfg.validate(false); err != nil {
			t.Fatal(tc.name, err)
		}
		if port != 0 {
			cfg.Native = "audio"
			cfg.NativePort = port
			if _, err := cfg.validate(false); err == nil {
				t.Fatal("allowed native and STT to share port")
			}
		}
	}
	if _, _, _, err := captureProfile("invalid"); err == nil {
		t.Fatal("unknown profile")
	}
}
