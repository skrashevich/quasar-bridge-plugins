package main

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	v1 "github.com/skrashevich/quasar-bridge/pkg/platform/v1"
)

func TestClientSettings(t *testing.T) {
	const token = "local-standalone-service-token"
	for _, tc := range []struct {
		name                    string
		cfg                     settings
		present, managed, valid bool
	}{
		{"on device without external API", settings{Client: "auto"}, true, true, true},
		{"outside Xiaomi without token", settings{}, false, false, false},
		{"legacy HTTP", settings{Port: 18090, Token: token}, false, false, true},
		{"explicit HTTP leaves firmware alone", settings{Client: "http", Port: 18090, Token: token}, true, false, true},
		{"HTTP token required", settings{Client: "http", Port: 18090}, true, false, false},
		{"wrong response envelope", settings{Client: "auto", Delivery: "paged"}, true, false, false},
		{"unknown mode", settings{Client: "on"}, true, false, false},
		{"optional native", settings{Native: "audio", NativePort: 18081}, true, true, true},
		{"loop", settings{Token: token, Port: 18090, Native: "text", NativePort: 18090}, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			managed, err := tc.cfg.validate(tc.present)
			if managed != tc.managed || (err == nil) != tc.valid {
				t.Fatalf("managed=%v, err=%v", managed, err)
			}
		})
	}
}

// Exercise the real stdio and Platform v1 handshakes without a privileged
// listener or host process. Rollback must finish before the stop reply.
func TestServiceHandoff(t *testing.T) {
	for _, mode := range []string{"stop", "stdin EOF", "platform EOF", "signal", "no microphone", "missing grants", "declined"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			host, plugin := net.Pipe()
			control, stdio := net.Pipe()
			for _, c := range []net.Conn{host, plugin, control, stdio} {
				defer c.Close()
				c.SetDeadline(time.Now().Add(4 * time.Second))
			}
			entered, restored, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			device := func(ctx context.Context, b *backend, route *routeState) error {
				close(entered)
				<-ctx.Done()
				route.set("restored")
				close(restored)
				return nil
			}
			go func() {
				defer close(done)
				service(ctx, stdio, stdio, func() (net.Conn, error) { return plugin, nil }, device)
			}()
			replies := bufio.NewReader(control)
			send := func(method string) map[string]string {
				t.Helper()
				if _, e := fmt.Fprintf(control, "{\"method\":%q,\"config\":{\"client\":\"auto\"}}\n", method); e != nil {
					t.Fatal(e)
				}
				line, e := replies.ReadBytes('\n')
				if e != nil {
					t.Fatal(e)
				}
				var res struct {
					Status map[string]string `json:"status"`
				}
				if e = json.Unmarshal(line, &res); e != nil {
					t.Fatal(e)
				}
				return res.Status
			}
			if send("start")["state"] != "running" {
				t.Fatal("startup failed")
			}
			for _, method := range []string{"hello", "device.register"} {
				f, e := v1.Read(host)
				if e != nil || f.Method != method {
					t.Fatalf("%s: %v", method, e)
				}
				select {
				case <-entered:
					t.Fatal("activated before registration")
				default:
				}
				result := v1.Result{Version: 1}
				if method == "device.register" {
					result = v1.Result{DeviceID: "speaker", Capabilities: []string{"input.pcm", "input.text"}}
					switch mode {
					case "no microphone":
						result.Capabilities = []string{"input.text"}
					case "missing grants":
						result.Capabilities = nil
					case "declined":
						result.DeviceID = ""
					}
				}
				if e = v1.Response(f.ID, result).Write(host); e != nil {
					t.Fatal(e)
				}
			}
			denied := mode == "no microphone" || mode == "missing grants" || mode == "declined"
			if !denied {
				select {
				case <-entered:
				case <-time.After(2 * time.Second):
					t.Fatal("no takeover")
				}
				if send("start")["state"] != "running" {
					t.Fatal("duplicate start")
				}
			}
			switch mode {
			case "stop":
				if s := send("stop"); s["state"] != "stopped" || s["route"] != "restored" {
					t.Fatalf("early reply: %+v", s)
				}
			case "stdin EOF":
				control.Close()
			case "platform EOF":
				host.Close()
			case "signal":
				cancel()
			case "no microphone", "missing grants":
				for range 100 {
					if strings.Contains(send("status")["route"], "микрофон") {
						break
					}
					time.Sleep(time.Millisecond)
				}
				if !strings.Contains(send("status")["route"], "микрофон") {
					t.Fatal("no grant status")
				}
				control.Close()
			}
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("service leaked")
			}
			if denied {
				select {
				case <-entered:
					t.Fatal("takeover without grant")
				default:
				}
			} else {
				select {
				case <-restored:
				default:
					t.Fatal("no rollback")
				}
			}
		})
	}
}

func TestFirmwareOnlyWebSocket(t *testing.T) {
	b := newBackend("external-token", "direct")
	var active atomic.Int32
	server := httptest.NewServer(firmwareHandler(b, "ephemeral-token", &active))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	dial := func(host, key string) (*websocket.Conn, *http.Response, error) {
		return websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/connect", &websocket.DialOptions{Host: host, HTTPHeader: http.Header{"Authorization": {"Bearer " + key}}})
	}
	for _, item := range []struct {
		host, key string
		code      int
	}{{"localhost", "ephemeral-token", 403}, {localHost, "external-token", 401}} {
		if c, r, e := dial(item.host, item.key); e == nil || c != nil || r == nil || r.StatusCode != item.code || active.Load() != 0 {
			t.Fatalf("untrusted client: %v %v", r, e)
		}
	}
	c, _, e := dial(localHost+":80", "ephemeral-token")
	if e != nil {
		t.Fatal(e)
	}
	defer c.CloseNow()
	wait := func(n int32) {
		t.Helper()
		for active.Load() != n {
			select {
			case <-ctx.Done():
				t.Fatal("unexpected WebSocket state")
			case <-time.After(time.Millisecond):
			}
		}
	}
	wait(1)
	c.CloseNow()
	wait(0)
}
