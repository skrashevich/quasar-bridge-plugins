package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	v1 "github.com/skrashevich/quasar-bridge/pkg/platform/v1"
)

func stockBackend(t *testing.T, handler http.HandlerFunc) *backend {
	t.Helper()
	up := httptest.NewTLSServer(handler)
	t.Cleanup(up.Close)
	b := newBackend("", "direct")
	b.stock = &stockRoute{stats: &routeState{}}
	b.stock.configure(up.Listener.Addr().String(), up.Client().Transport)
	return b
}
func stockRequest(b *backend, m, path string, data []byte) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r := httptest.NewRequest(m, path, bytes.NewReader(data))
	r.Host = b.stock.origin
	r.TLS = &tls.ConnectionState{}
	r.Header.Set("X-Test-Session", "fixture")
	b.stock.dispatch(w, r, b)
	return w
}
func TestStockNative(t *testing.T) {
	for _, tc := range []string{"native", "local", "grpc-native", "grpc-local", "refused", "cancel", "page", "unknown", "no-grant", "early-end", "button"} {
		t.Run(tc, func(t *testing.T) {
			var calls, chunks, results atomic.Int32
			started := make(chan struct{})
			keyword := bytes.Repeat([]byte{111, 8}, 24000)
			command := bytes.Repeat([]byte{30, 7}, 3200)
			wav := func(x []byte) []byte { return append(wavHeader(len(x)), x...) }
			remote := "real/1+2"
			result := `{"result":{"commands":[{"type":"listen","vendor":{"field":42}},{"type":"tts","stream_id":"cloud-tts"}],"controls":[{"type":"future"}],"extra":123}}`
			if tc == "page" {
				result = `{"result":{"commands":[],"page_token":"remote-page"}}`
			}
			b := stockBackend(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.TLS == nil || r.Header.Get("X-Test-Session") != "fixture" {
					t.Error("lost current session or TLS")
				}
				data, _ := io.ReadAll(r.Body)
				if strings.Contains(r.URL.RawQuery, localPrefix) {
					t.Error("local identifier escaped")
				}
				if r.URL.Path != "/phrase/create" && r.URL.Path != "/stream" && r.URL.Query().Get("phrase_id") != remote {
					t.Error("wrong remote id")
				}
				switch r.URL.Path {
				case "/phrase/create":
					if string(data) != "fixture-body" || !strings.Contains(r.URL.RawQuery, "a=x%20y&a=z") {
						t.Error("lost original request")
					}
					if tc == "refused" {
						w.WriteHeader(403)
						fmt.Fprint(w, "no")
						return
					}
					fmt.Fprintf(w, `{"result":{"phrase_id":%q,"status":1}}`, remote)
				case "/phrase/add":
					n := chunks.Add(1)
					want := command
					if n == 1 && tc != "button" {
						want = keyword
					}
					if !bytes.Equal(data, wav(want)) {
						t.Error("changed original audio")
					}
					status := 2
					if tc == "early-end" {
						status = 6
					}
					fmt.Fprintf(w, `{"result":{"status":%d}}`, status)
				case "/phrase/result":
					results.Add(1)
					if tc == "cancel" {
						close(started)
						select {
						case <-r.Context().Done():
						case <-time.After(3 * time.Second):
							t.Error("no cancellation")
						}
						return
					}
					if tc == "unknown" {
						w.WriteHeader(502)
						return
					}
					w.Header().Set("X-Upstream", "ok")
					fmt.Fprint(w, result)
				case "/stream":
					fmt.Fprint(w, "audio")
				case "/phrase/cancel":
					if tc != "cancel" {
						t.Error("unexpected cancel")
					}
					fmt.Fprint(w, "{}")
				case "/phrase/commands":
					fmt.Fprint(w, "next")
				default:
					t.Error("unexpected request")
				}
			})
			var remoteASR *scriptedASR
			if strings.HasPrefix(tc, "grpc-") {
				tc = strings.TrimPrefix(tc, "grpc-")
				remoteASR = &scriptedASR{mode: "ok", pcm: command}
				b.recognize = remoteASR.start(t)
			}
			h := startPeer(t, b, tc != "no-grant")
			activation := "keyword"
			if tc == "button" {
				activation = "button"
			}
			w := stockRequest(b, "POST", "/phrase/create?activation_type="+activation+"&a=x%20y&a=z", []byte("fixture-body"))
			if tc == "no-grant" {
				if w.Code != 403 || calls.Load() != 0 {
					t.Fatal("missing grant ignored")
				}
				return
			}
			if w.Code != 200 {
				t.Fatal(w.Code)
			}
			id := "?phrase_id=" + url.QueryEscape(b.lookup().id)
			add := func(n int, x []byte, last bool) {
				path := fmt.Sprintf("/phrase/add%s&chunk_num=%d&last=%t", id, n, last)
				if stockRequest(b, "POST", path, wav(x)).Code != 200 {
					t.Fatal("chunk rejected")
				}
			}
			if tc == "button" {
				add(0, command, true)
			} else {
				add(0, keyword, false)
				add(0, keyword, false)
				add(1, command, true)
			}
			begin := h.read("input.begin")
			h.send(v1.Response(begin.ID, v1.Result{TurnID: "t", Credits: 64000}))
			if remoteASR != nil {
				if begin.Params.Source != "text" || h.read("input.final").Params.Text != "поздоровайся со мной" || !remoteASR.abort.Load() || calls.Load() != 0 {
					t.Fatal("premature or incorrect STT routing")
				}
			} else {
				var pcm []byte
				for {
					f, e := v1.Read(h.Conn)
					if e != nil {
						t.Fatal(e)
					}
					if f.Method == "input.end" {
						break
					}
					pcm = append(pcm, f.PCM...)
				}
				if !bytes.Equal(pcm, command) || calls.Load() != 0 {
					t.Fatal("wrong PCM or early upload")
				}

			}
			p := v1.Params{DeviceID: "dev", TurnID: "t", Text: "transcript"}
			if tc == "local" {
				p.OutputID = "out"
				p.StreamID = 2
				p.Mode = "pcm"
				p.Format = v1.Mono16K()
				h.send(v1.Request("play", "output.speak", p))
				h.read("")
				if e := (v1.Frame{StreamID: 2, PCM: command[:300]}).Write(h.Conn); e != nil {
					t.Fatal(e)
				}
				h.read("stream.credit")
				p.LastSeq = new(uint32(0))
				h.send(v1.Event("output.end", p))
				if stockRequest(b, "GET", "/phrase/result"+id, nil).Code != 200 || stockRequest(b, "GET", "/stream?stream_id="+b.lookup().stream, nil).Code != 200 || calls.Load() != 0 {
					t.Fatal("local route escaped")
				}
				return
			}
			forward := func() bool { h.send(v1.Request("fwd", "native.forward", p)); return h.read("").Result.Accepted }
			if !forward() {
				t.Fatal("declined")
			}
			polls := make(chan *httptest.ResponseRecorder, 2)
			for range 2 {
				go func() { polls <- stockRequest(b, "GET", "/phrase/result"+id, nil) }()
			}
			if tc == "cancel" {
				select {
				case <-started:
				case <-time.After(2 * time.Second):
					t.Fatal("no upstream")
				}
				stockRequest(b, "POST", "/phrase/cancel"+id, nil)
				h.read("input.cancel")
				for range 2 {
					<-polls
				}
				return
			}
			want, code := "handled", 200
			switch tc {
			case "refused":
				want, code = "refused", 403
			case "page":
				want = "unknown"
			case "unknown":
				want, code = "unknown", 502
			}
			if got := h.read("native.result").Params.Status; got != want {
				t.Fatalf("status %s want %s", got, want)
			}
			for range 2 {
				res := <-polls
				if res.Code != code || code == 200 && (res.Body.String() != result || res.Header().Get("X-Upstream") != "ok") {
					t.Fatalf("response changed: %d", res.Code)
				}
			}
			if forward() {
				t.Fatal("replayed")
			}
			if tc == "refused" {
				if calls.Load() != 1 {
					t.Fatal("retried refused command")
				}
				return
			}
			if replay := stockRequest(b, "GET", "/phrase/result?phrase_id="+url.QueryEscape(remote), nil); replay.Code != code {
				t.Fatal("remote alias lost")
			}
			expected := int32(2)
			if tc == "early-end" || tc == "button" {
				expected = 1
			}
			if results.Load() != 1 || chunks.Load() != expected || calls.Load() != expected+2 {
				t.Fatalf("duplicated native requests: %d %d", calls.Load(), chunks.Load())
			}
			if stockRequest(b, "GET", "/stream?stream_id=cloud-tts", nil).Body.String() != "audio" {
				t.Fatal("stream")
			}
			if stockRequest(b, "GET", "/phrase/commands"+id+"&page_token=remote-page", nil).Body.String() != "next" {
				t.Fatal("page mapping")
			}
		})
	}
}

func TestStockHTTPAndPush(t *testing.T) {
	b := stockBackend(t, func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil {
			t.Error("plaintext")
		}
		switch r.URL.Path {
		case "/connect":
			ws, e := websocket.Accept(w, r, nil)
			if e != nil {
				t.Error(e)
				return
			}
			defer ws.CloseNow()
			if ws.Write(r.Context(), websocket.MessageText, []byte("push")) != nil {
				return
			}
			k, data, e := ws.Read(r.Context())
			if e != nil || k != websocket.MessageBinary || !bytes.Equal(data, []byte{1, 3, 7}) {
				t.Error("lost binary client message")
				return
			}
			ws.Write(r.Context(), k, data)
		default:
			data, _ := io.ReadAll(r.Body)
			if r.Header.Get("X-Test-Session") != "fixture" || r.Header.Get("Connection") != "" || r.URL.RawQuery != "q=a%20b&q=%2f" || string(data) != "body" {
				t.Error("damaged request")
			}
			w.Header().Add("Set-Cookie", "a=1")
			w.Header().Add("Set-Cookie", "b=2")
			w.Header().Set("Location", "https://invalid.invalid/")
			w.WriteHeader(307)
			w.Write([]byte("opaque"))
		}
	})
	for _, path := range []string{"/account/info", "/device/settings/v1", "/rt_logs/send", "/phrase/create/event", "/phrase/unknown", "/other"} {
		w := stockRequest(b, "POST", path+"?q=a%20b&q=%2f", []byte("body"))
		if w.Code != 307 || len(w.Header().Values("Set-Cookie")) != 2 || w.Body.String() != "opaque" {
			t.Fatal("redirect followed or changed")
		}
	}
	if stockRequest(b, "CONNECT", "/", nil).Code != 403 || stockRequest(b, "GET", "https://unrelated.invalid/", nil).Code != 403 {
		t.Fatal("open proxy")
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { r.Host = b.stock.origin; b.stock.dispatch(w, r, b) }))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	ws, _, e := websocket.Dial(ctx, srv.URL+"/connect", &websocket.DialOptions{HTTPClient: srv.Client()})
	if e != nil {
		t.Fatal(e)
	}
	defer ws.CloseNow()
	_, data, e := ws.Read(ctx)
	if e != nil || string(data) != "push" || b.stock.online.Load() != 1 {
		t.Fatal("no push", e)
	}
	if e = ws.Write(ctx, websocket.MessageBinary, []byte{1, 3, 7}); e != nil {
		t.Fatal(e)
	}
	k, data, e := ws.Read(ctx)
	if e != nil || k != websocket.MessageBinary || !bytes.Equal(data, []byte{1, 3, 7}) {
		t.Fatal("no echo", e)
	}
	ws.CloseNow()
	for range 100 {
		if b.stock.online.Load() == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("stale WebSocket state")
}
func TestIdentityValidation(t *testing.T) {
	root := httptest.NewTLSServer(http.NotFoundHandler())
	defer root.Close()
	ca := root.Certificate()
	trust := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Raw})
	k, e := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if e != nil {
		t.Fatal(e)
	}
	info := &x509.Certificate{SerialNumber: big.NewInt(12), IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	raw, e := x509.CreateCertificate(rand.Reader, info, ca, &k.PublicKey, root.TLS.Certificates[0].PrivateKey)
	if e != nil {
		t.Fatal(e)
	}
	der, e := x509.MarshalPKCS8PrivateKey(k)
	if e != nil {
		t.Fatal(e)
	}
	key := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: raw})
	if _, err := serverIdentity(cert, key, trust, "127.0.0.1"); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []struct {
		root []byte
		name string
	}{{nil, "127.0.0.1"}, {trust, "other.invalid"}} {
		if _, err := serverIdentity(cert, key, bad.root, bad.name); err == nil {
			t.Error("unverified identity")
		}
	}
}

func TestStockInitialChunkAndText(t *testing.T) {
	for _, text := range []bool{true, false} {
		t.Run(fmt.Sprint(text), func(t *testing.T) {
			path := "/phrase/create/0chunk?activation_type=button&last=1"
			raw := append(wavHeader(640), bytes.Repeat([]byte{42, 11}, 320)...)
			if text {
				path = "/phrase/create/text"
				raw = []byte(`{"text":"fixture","extra":101}`)
			}
			var n atomic.Int32
			b := stockBackend(t, func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				switch n.Add(1) {
				case 1:
					if !bytes.Equal(body, raw) || r.RequestURI != path {
						t.Errorf("changed create %s", r.RequestURI)
					}
					fmt.Fprint(w, `{"result":{"phrase_id":"mapped"}}`)
				case 2:
					if r.URL.Path != "/phrase/result" || r.URL.Query().Get("phrase_id") != "mapped" || r.Method != "POST" || string(body) != "post data" {
						t.Error("bad result request")
					}
					fmt.Fprint(w, `{"result":{"commands":[{"type":"future"}]}}`)
				default:
					t.Error("unexpected call")
				}
			})
			h := startPeer(t, b, true)
			if w := stockRequest(b, "POST", path, raw); w.Code != 200 {
				t.Fatal(w.Code)
			}
			start := h.read("input.begin")
			h.send(v1.Response(start.ID, v1.Result{TurnID: "t", Credits: 64000}))
			if text {
				h.read("input.final")
			} else {
				h.read("")
				h.read("input.end")
			}
			h.send(v1.Request("fwd", "native.forward", v1.Params{DeviceID: "dev", TurnID: "t", Text: "fixture"}))
			if !h.read("").Result.Accepted {
				t.Fatal("unsupported route")
			}
			w := stockRequest(b, "POST", "/phrase/result?phrase_id="+b.lookup().id, []byte("post data"))
			if h.read("native.result").Params.Status != "handled" || w.Code != 200 || n.Load() != 2 {
				t.Fatal("native turn failed")
			}
		})
	}
}
