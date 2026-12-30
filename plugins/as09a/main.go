// The stdio service owns both the platform session and the optional Xiaomi
// client. The host can close either channel without sending a stop request.
package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	v1 "github.com/skrashevich/quasar-bridge/pkg/platform/v1"
)

const (
	agentPath = "/usr/bin/voice-agent"
	localHost = "voice-test2.ngx.openstack.go.devmail.ru"
)

type settings struct {
	Client      string `json:"client"`
	Delivery    string `json:"delivery"`
	Token       string `json:"token"`
	Port        int    `json:"port"`
	Capture     string `json:"capture"`
	Native      string `json:"native_mode"`
	NativePort  int    `json:"native_port"`
	NativeToken string `json:"native_token"`
}
type serviceRequest struct {
	Method string   `json:"method"`
	Config settings `json:"config"`
}
type routeState struct{ label atomic.Value }

func (s *routeState) set(v string) { s.label.Store(v) }
func (s *routeState) get() string  { v, _ := s.label.Load().(string); return v }

func (c settings) validate(hasAgent bool) (bool, error) {
	managed := hasAgent && c.Client != "http"
	switch {
	case c.Client != "" && c.Client != "auto" && c.Client != "http":
		return false, errors.New("Неизвестный режим управления клиентом.")
	case managed && c.Delivery != "" && c.Delivery != "direct":
		return false, errors.New("Для клиента Xiaomi выберите delivery=direct.")
	case (!managed || c.Token != "") && (len(c.Token) < 24 || c.Port < 1024 || c.Port > 65535):
		return false, errors.New("Проверьте локальный токен и порт HTTP.")
	case c.Native != "" && c.Native != "off" && (c.Native != "audio" && c.Native != "text" || c.NativePort < 1024 || c.NativePort > 65535 || c.Token != "" && (c.NativePort == c.Port || c.NativeToken == c.Token)):
		return false, errors.New("Проверьте отдельный локальный порт, режим и токен штатного помощника.")
	}
	return managed, nil
}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer cancel()
	var device deviceSession
	_, err := os.Lstat(agentPath)
	if !os.IsNotExist(err) {
		device = onDevice
	}
	service(ctx, os.Stdin, os.Stdout, v1.Open, device)
}

// Linux supplies the on-device implementation. Other builds support HTTP only.
var manageClient func(context.Context, string, *atomic.Int32, *routeState) error

type deviceSession func(context.Context, *backend, *routeState) error

func service(ctx context.Context, in io.Reader, out io.Writer, open func() (net.Conn, error), device deviceSession) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	requests := make(chan serviceRequest)
	go func() {
		defer close(requests)
		scanner := bufio.NewScanner(in)
		for scanner.Scan() {
			var r serviceRequest
			if json.Unmarshal(scanner.Bytes(), &r) != nil {
				return
			}
			select {
			case requests <- r:
			case <-ctx.Done():
				return
			}
		}
	}()
	var route routeState
	var conn net.Conn
	var finished <-chan struct{}
	reply := func(state string, err error) {
		msg := map[string]any{"status": map[string]string{"state": state, "route": route.get()}}
		if err != nil {
			msg["error"] = err.Error()
		}
		data, _ := json.Marshal(msg)
		fmt.Fprintln(out, string(data))
	}
	stop := func() {
		cancel()
		if finished != nil {
			<-finished
			finished = nil
		}
	}
	// Closing the Platform FD first makes the host treat a normal panel
	// stop as a protocol crash and kill us before it reads the reply.
	defer func() {
		stop()
		if conn != nil {
			conn.Close()
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case <-finished:
			return
		case req, ok := <-requests:
			if !ok {
				return
			}
			switch req.Method {
			case "stop":
				stop()
				reply("stopped", nil)
				return
			case "start":
				if conn != nil {
					break
				}
				cfg := req.Config
				managed, err := cfg.validate(device != nil)
				if err != nil {
					reply("stopped", err)
					return
				}
				var external net.Listener
				if cfg.Token != "" {
					external, err = net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", cfg.Port))
					if err != nil {
						reply("stopped", errors.New("Локальный порт HTTP недоступен."))
						return
					}
					defer external.Close()
				}
				conn, err = open()
				if err != nil {
					reply("stopped", errors.New("Нет соединения с Bridge."))
					return
				}
				b := newBackend(cfg.Token, cfg.Delivery)
				b.capture = cfg.Capture == "xiaomi"
				if cfg.Native != "" && cfg.Native != "off" {
					b.upstream = newNative(cfg.NativePort, cfg.NativeToken, cfg.Native)
				}
				route.set("Регистрация в Bridge")
				// Host starts the Platform v1 handshake only after receiving this reply.
				reply("running", nil)
				done := make(chan struct{})
				finished = done
				if !managed {
					device = nil
				}
				go func(c net.Conn) {
					defer close(done)
					serveAdapter(ctx, c, b, external, &route, device)
				}(conn)
				continue
			case "status":
				if conn == nil {
					reply("stopped", nil)
					continue
				}
			default:
				return
			}
			reply("running", nil)
		}
	}
}

func serveAdapter(parent context.Context, conn net.Conn, b *backend, external net.Listener, route *routeState, device deviceSession) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	registered := make(chan struct{})
	go func() {
		defer cancel()
		b.run(conn, func() { close(registered) })
	}()
	select {
	case <-ctx.Done():
		return
	case <-registered:
	}
	if ctx.Err() != nil {
		return
	}
	if external != nil {
		closeServer := startHTTP(external, b, cancel)
		defer closeServer()
		route.set("Только локальный HTTP")
	}
	if device != nil {
		if !b.micGranted {
			route.set("Штатный клиент сохранён. Разрешите доступ к микрофону.")
		} else if err := device(ctx, b, route); err != nil {
			route.set(err.Error())
		}
	}
	<-ctx.Done()
}

func startHTTP(l net.Listener, h http.Handler, cancel context.CancelFunc) func() {
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 6 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10}
	go func() {
		if err := srv.Serve(l); !errors.Is(err, http.ErrServerClosed) {
			cancel()
		}
	}()
	return func() { srv.Close() }
}

func firmwareHandler(b *backend, key string, online *atomic.Int32) http.Handler {
	// Both listeners share the same phrase queue. Only the firmware session
	// knows the ephemeral token, and only its WebSocket confirms the switch.
	local := &backend{phrases: b.phrases, delivery: "direct", capture: b.capture, token: key, online: online}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != localHost && r.Host != localHost+":80" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		local.ServeHTTP(w, r)
	})
}
func onDevice(ctx context.Context, b *backend, route *routeState) error {
	if manageClient == nil {
		return errors.New("Управление клиентом доступно на Linux ARM64.")
	}
	l, err := net.Listen("tcp4", "127.0.0.1:80")
	if err != nil {
		return errors.New("Штатный клиент сохранён. Недоступен 127.0.0.1:80.")
	}
	defer l.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	key := rand.Text() + rand.Text()
	var online atomic.Int32
	closeServer := startHTTP(l, firmwareHandler(b, key, &online), cancel)
	defer closeServer()
	return manageClient(ctx, key, &online, route)
}
