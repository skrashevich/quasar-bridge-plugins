package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skrashevich/quasar-bridge-plugins/plugins/as09a/speech"
	v1 "github.com/skrashevich/quasar-bridge/pkg/platform/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func TestRecognitionLifecycle(t *testing.T) {
	for _, mode := range []string{"cancel", "mute", "disconnect", "unavailable", "denied", "text", "busy"} {
		t.Run(mode, func(t *testing.T) {
			b := newBackend("local", "direct")
			started, done := make(chan struct{}), make(chan struct{})
			b.recognize = func(ctx context.Context, _ *phrase, _ []byte, _ chan<- routeProposal) recognition {
				close(started)
				defer close(done)
				if mode == "unavailable" {
					return recognition{}
				}
				<-ctx.Done()
				return recognition{text: "stale"}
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

type testVoiceFront struct {
	speech.UnimplementedClientProbeServer
	speech.UnimplementedPhraseServer
	t                    *testing.T
	mode                 string
	pcm                  []byte
	waiting              chan struct{}
	probeID              atomic.Value
	abort, speech, probe atomic.Int32
}

func (v *testVoiceFront) checkMetadata(ctx context.Context) string {
	md, _ := metadata.FromIncomingContext(ctx)
	for k, x := range map[string]string{"x-device-id": "device", "x-device-sn": "serial", "x-device-ver": "VER0201", "x-session-id": "session", "authorization": "Bearer test"} {
		if len(md.Get(k)) != 1 || md.Get(k)[0] != x {
			v.t.Errorf("incorrect %s", k)
		}
	}
	if len(md.Get("cookie")) != 0 || len(md.Get("x-unrelated")) != 0 {
		v.t.Error("unrelated metadata disclosed")
	}
	rid := md.Get("x-client-request-id")
	if len(rid) != 1 || len(rid[0]) != 36 {
		v.t.Error("missing request id")
		return ""
	}
	return rid[0]
}

func (v *testVoiceFront) AuthReady(ctx context.Context, _ *speech.AuthReadyRequest) (*speech.AuthReadyResponse, error) {
	v.probe.Add(1)
	v.probeID.Store(v.checkMetadata(ctx))
	if v.mode == "auth" {
		return nil, status.Error(codes.Unauthenticated, "denied")
	}
	return &speech.AuthReadyResponse{}, nil
}

func (v *testVoiceFront) Speech(s grpc.BidiStreamingServer[speech.SpeechRequest, speech.SpeechResponse]) error {
	v.speech.Add(1)
	if v.probeID.Load() == v.checkMetadata(s.Context()) {
		v.t.Error("request id reused")
	}
	req, err := s.Recv()
	if err != nil {
		return err
	}
	init := req.GetInit()
	if init.GetAudioOptions().GetFormat() != speech.AudioOptions_WAVE || init.GetMode() != speech.SpeechRequestInit_GENERAL ||
		init.GetKeywordOptions().GetNoKw() == nil || init.GetClientOptions().GetDeviceInfo().GetSerial() != "serial" ||
		string(init.GetClientOptions().GetCapabilities().GetJson()) != `{"capabilities_hex":"a101"}` ||
		!init.GetClientOptions().GetState().GetState().GetCapsulaState().GetMicOn() {
		v.t.Error("bad init")
		return errSpeech
	}
	if err = s.Send(&speech.SpeechResponse{Kind: &speech.SpeechResponse_Init{Init: &speech.SpeechResponseInit{PhraseId: "cloud/1", Qos: &speech.ResponseQoS{ChunkLengthMsHint: 80}}}}); err != nil {
		return err
	}
	sendText := func(text string) error {
		return s.Send(&speech.SpeechResponse{Kind: &speech.SpeechResponse_TextSoFar{TextSoFar: &speech.SpeechResponseTextSoFar{Text: text}}})
	}
	var pcm []byte
	for i := 0; len(pcm) < len(v.pcm); i++ {
		frame, err := s.Recv()
		if err != nil {
			return err
		}
		ch := frame.GetChunk()
		if ch == nil || int(ch.ChunkNum) != i || len(ch.Data) != 44+min(2560, len(v.pcm)-len(pcm)) || string(ch.Data[:4]) != "RIFF" ||
			int(binary.LittleEndian.Uint32(ch.Data[40:])) != len(ch.Data)-44 {
			v.t.Error("bad WAV framing")
			return errSpeech
		}
		if v.mode == "early-result" {
			return s.Send(&speech.SpeechResponse{Kind: &speech.SpeechResponse_Finish{Finish: &speech.SpeechResponseFinish{
				Continuation: &speech.SpeechResponseFinish_Result{Result: &speech.Empty{}},
			}}})
		}
		pcm = append(pcm, ch.Data[44:]...)
		if i == 0 && v.mode != "result" {
			if err = sendText("черновик"); err != nil {
				return err
			}
		}
	}
	if !bytes.Equal(pcm, v.pcm) {
		v.t.Error("wrong PCM")
	}
	finish := &speech.SpeechResponseFinish{}
	switch v.mode {
	case "partial":
		return nil
	case "timeout":
		close(v.waiting)
		<-s.Context().Done()
		return s.Context().Err()
	case "result":
		msg, err := s.Recv()
		if err != nil || msg.GetEos() == nil {
			v.t.Error("expected explicit EOS")
			return errSpeech
		}
		finish.Continuation = &speech.SpeechResponseFinish_Result{Result: &speech.Empty{}}
	case "commands":
		if err = s.Send(&speech.SpeechResponse{Kind: &speech.SpeechResponse_Commands{Commands: &speech.Empty{}}}); err != nil {
			return err
		}
		finish.Continuation = &speech.SpeechResponseFinish_Result{Result: &speech.Empty{}}
	default:
		if err = s.Send(&speech.SpeechResponse{Kind: &speech.SpeechResponse_Eos{Eos: &speech.Empty{}}}); err != nil {
			return err
		}
		if err = sendText("поздоровайся со мной"); err != nil {
			return err
		}
		if v.mode == "while-thinking" {
			select {
			case <-v.waiting:
			case <-s.Context().Done():
				return s.Context().Err()
			}
			finish.Continuation = &speech.SpeechResponseFinish_Result{Result: &speech.Empty{}}
			break
		}
		msg, err := s.Recv()
		if v.mode == "native" || v.mode == "native-fail" {
			if err != nil || msg.GetEos() == nil {
				v.t.Error("expected original stream EOS")
				return errSpeech
			}
			if v.mode == "native-fail" {
				return status.Error(codes.Unavailable, "test")
			}
			finish.Continuation = &speech.SpeechResponseFinish_Result{Result: &speech.Empty{}}
			break
		}
		if v.mode == "cancel-pending" {
			if err == nil {
				v.t.Error("received decision after cancel")
			}
			return nil
		}
		if err != nil || msg.GetAbort() == nil {
			v.t.Error("expected abort")
			return errSpeech
		}
		v.abort.Add(1)
		reason := msg.GetAbort().Reason
		switch v.mode {
		case "missing":
			return nil
		case "wrong":
			reason = "mismatch"
		case "revision":
			if err = sendText("изменено"); err != nil {
				return err
			}
		}
		finish.Continuation = &speech.SpeechResponseFinish_Abort{Abort: &speech.SpeechResponseFinish_ContinuationAbort{Reason: reason}}
		if v.mode == "noop" {
			finish.Continuation = &speech.SpeechResponseFinish_Noop{Noop: &speech.Empty{}}
		}
		if v.mode == "late-result" {
			finish.Continuation = &speech.SpeechResponseFinish_Result{Result: &speech.Empty{}}
		}
	}
	if err = s.Send(&speech.SpeechResponse{Kind: &speech.SpeechResponse_Finish{Finish: finish}}); err != nil {
		return err
	}
	if v.mode == "trailing" {
		return sendText("late")
	}
	if v.mode == "failure" {
		return status.Error(codes.Unavailable, "test")
	}
	return nil
}

func (v *testVoiceFront) start(t *testing.T) *voiceFront {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cert := httptest.NewTLSServer(http.NotFoundHandler())
	defer cert.Close()
	roots := x509.NewCertPool()
	roots.AddCert(cert.Certificate())
	srv := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{Certificates: cert.TLS.Certificates, MinVersion: tls.VersionTLS12})))
	speech.RegisterPhraseServer(srv, v)
	speech.RegisterClientProbeServer(srv, v)
	go srv.Serve(l)
	t.Cleanup(srv.Stop)
	cc, err := grpc.NewClient("passthrough:///"+l.Addr().String(), grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12})), grpc.WithNoProxy(), grpc.WithDisableRetry())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cc.Close() })
	return newVoiceFront(cc)
}

func TestVoiceFront(t *testing.T) {
	if speech.Phrase_Speech_FullMethodName != "/vk.voice.grpc.front.v1.service.Phrase/Speech" || speech.ClientProbe_AuthReady_FullMethodName != "/vk.voice.grpc.front.v1.service.ClientProbe/AuthReady" {
		t.Fatal("wrong wire RPC")
	}
	for _, mode := range []string{"local", "factory-sn", "native", "native-fail", "while-thinking", "cancel-pending", "result", "early-result", "late-result", "commands", "noop", "missing", "wrong", "revision", "partial", "auth", "trailing", "failure", "mismatch", "no-session"} {
		t.Run(mode, func(t *testing.T) {
			v := &testVoiceFront{t: t, mode: mode, waiting: make(chan struct{}), pcm: bytes.Repeat([]byte{1, 2}, 4807)}
			if mode == "early-result" {
				v.pcm = bytes.Repeat([]byte{1, 2}, 16_000*4)
			}
			var uploads, results atomic.Int32
			b := stockBackend(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer test" {
					t.Error("wrong context on result")
				}
				id := r.URL.Query().Get("phrase_id")
				switch r.URL.Path {
				case "/phrase/create", "/phrase/add":
					uploads.Add(1)
					t.Error("HTTP replay on active speech turn")
					w.WriteHeader(400)
				case "/phrase/result":
					if id != "cloud/1" {
						t.Error("wrong cloud phrase id")
					}
					results.Add(1)
					fmt.Fprint(w, `{"result":{"commands":[{"type":"tts","stream_id":"fixture"}],"controls":[]}}`)
				default:
					t.Error("unexpected request")
				}
			})
			b.stock.front = v.start(t)
			b.stock.front.serial = "other"
			b.recognize = b.stock.recognize
			q := "device_id=device&device_ver=VER0201&sn=serial&session_id=session&capabilities_hex=a101"
			if mode == "factory-sn" {
				b.stock.front.serial = "serial"
				q = strings.Replace(q, "&sn=serial", "", 1)
			}
			h := startPeer(t, b, true)
			if stockRequest(b, "POST", "/phrase/create?activation_type=button&"+q, []byte("{}")).Code != 200 {
				t.Fatal("create")
			}
			p := b.lookup()
			path := "?phrase_id=" + url.QueryEscape(p.id)
			if stockRequest(b, "POST", "/phrase/add"+path+"&chunk_num=0&last=1", append(wavHeader(len(v.pcm)), v.pcm...)).Code != 200 {
				t.Fatal("add")
			}
			begin := h.read("input.begin")
			if begin.Params.Source != "text" {
				t.Fatal("local STT required")
			}
			h.send(v1.Response(begin.ID, v1.Result{TurnID: "t"}))
			if mode == "mismatch" {
				q = strings.Replace(q, "session_id=session", "session_id=other", 1)
			}
			poll := func() *httptest.ResponseRecorder {
				r := httptest.NewRequest("GET", "/phrase/result"+path+"&"+q, nil)
				r.Host = b.stock.origin
				r.TLS = &tls.ConnectionState{}
				if mode != "no-session" {
					r.Header.Set("Authorization", "Bearer test")
				}
				r.Header.Set("Cookie", "private")
				r.Header.Set("X-Unrelated", "private")
				w := httptest.NewRecorder()
				b.stock.dispatch(w, r, b)
				return w
			}
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() { done <- poll() }()
			switch mode {
			case "result", "early-result", "commands", "partial", "auth", "mismatch", "no-session":
				h.read("input.cancel")
			default:
				proposed := h.read("input.propose")
				if proposed.Params.Text != "поздоровайся со мной" || v.abort.Load() != 0 || results.Load() != 0 {
					t.Fatal("unsafe or early dispatch")
				}
				args := *proposed.Params
				if mode == "while-thinking" {
					close(v.waiting)
					h.read("input.cancel")
					h.send(v1.Request("stale", "route.local", args))
					if h.read("").Result.Accepted || v.abort.Load() != 0 {
						t.Fatal("granted after cloud commit")
					}
					break
				}
				if mode == "cancel-pending" {
					p.cancel()
					h.read("input.cancel")
					break
				}
				if mode == "native" || mode == "native-fail" {
					if mode == "native" {
						time.Sleep(800 * time.Millisecond)
						bad := args
						bad.TurnID = "stale"
						h.send(v1.Request("stale", "route.local", bad))
						if h.read("").Result.Accepted {
							t.Fatal("stale decision")
						}
						if results.Load() != 0 || v.abort.Load() != 0 {
							t.Fatal("decision timeout sent EOS or Abort")
						}
					}
					h.send(v1.Request("native", "native.forward", args))
					if !h.read("").Result.Accepted {
						t.Fatal("forward rejected")
					}
					want := "handled"
					if mode == "native-fail" {
						want = "unknown"
					}
					if h.read("native.result").Params.Status != want || v.abort.Load() != 0 || b.stock.stats.sent.Load() != 1 {
						t.Fatal("bad native outcome")
					}
					if mode == "native" {
						h.send(v1.Request("again", "native.forward", args))
						if h.read("").Result.Accepted {
							t.Fatal("duplicate decision")
						}
					}
					break
				}
				h.send(v1.Request("local", "route.local", args))
				ack := h.read("")
				want := mode == "local" || mode == "factory-sn"
				if ack.ID != "local" || ack.Result.Accepted != want || v.abort.Load() != 1 {
					t.Fatalf("bad local decision: %+v", ack)
				}
				if want {
					p.cancel()
				}
				if want {
					h.read("input.cancel")
				}
			}
			if uploads.Load() != 0 {
				t.Fatal("replayed audio")
			}
			switch mode {
			case "native", "result", "while-thinking", "early-result", "late-result", "commands":
			default:
				select {
				case w := <-done:
					if w.Code != 410 {
						t.Fatal(w.Code)
					}
				case <-time.After(time.Second):
					t.Fatal("poll stuck")
				}
				if uploads.Load() != 0 || results.Load() != 0 {
					t.Fatal("executed after failure")
				}
				if (mode == "mismatch" || mode == "no-session") && v.probe.Load() != 0 || mode == "auth" && v.speech.Load() != 0 {
					t.Fatal("session validation bypassed")
				}
				return
			}
			if w := <-done; w.Code != 200 || !strings.Contains(w.Body.String(), "fixture") {
				t.Fatal("bad result", w.Code)
			}
			if poll().Code != 200 || results.Load() != 1 || v.speech.Load() != 1 || v.probe.Load() != 1 {
				t.Fatal("duplicate execution")
			}
		})
	}
}

func TestCaptureProfile(t *testing.T) {
	for _, mode := range []string{"auto", "xiaomi", "marusia", "grpc", "asr-http", "invalid"} {
		cfg := settings{Capture: mode, Client: "http", Token: strings.Repeat("x", 24), Port: 19090}
		_, err := cfg.validate(false)
		if (err == nil) != (mode == "auto" || mode == "xiaomi") {
			t.Fatal(mode, err)
		}
	}
}

func TestVoiceFrontCancellation(t *testing.T) {
	v := &testVoiceFront{t: t, mode: "timeout", waiting: make(chan struct{}), pcm: bytes.Repeat([]byte{1, 2}, 4807)}
	f := v.start(t)
	h := http.Header{"Authorization": {"Bearer test"}}
	r := wireResult{headers: h, part: &wirePart{query: "device_id=device&device_ver=VER0201&device_sn=serial&session_id=session&capabilities_hex=a101"}}
	call, err := callFor(newWireTurn(&wirePart{}), r)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := f.run(ctx, call, v.pcm, nil)
		done <- err
	}()
	select {
	case <-v.waiting:
		cancel()
	case <-ctx.Done():
		t.Fatal("stream didn't start")
	}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancelled stream accepted")
		}
	case <-time.After(time.Second):
		t.Fatal("stream didn't stop")
	}
}
