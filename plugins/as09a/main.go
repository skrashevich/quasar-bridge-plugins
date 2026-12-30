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
	"strconv"
	"sync/atomic"
	"syscall"
	"time"

	v1 "github.com/skrashevich/quasar-bridge/pkg/platform/v1"
)

const (
	agentPath = "/usr/bin/voice-agent"
	localHost = "voice-test2.ngx.openstack.go.devmail.ru"
)

type thresholds struct {
	KWS       int  `json:"kws_threshold"`
	Playing   int  `json:"kws_threshold_playback"`
	SP        int  `json:"kws_sp_threshold"`
	SPPlaying int  `json:"kws_sp_threshold_playback"`
	Raw       bool `json:"disable_opus"`
}

func (t thresholds) flags() ([]string, error) {
	var flags []string
	for _, v := range []struct {
		name  string
		value int
	}{
		{"kws_threshold", t.KWS}, {"kws_threshold_playback", t.Playing}, {"kws_sp_threshold", t.SP}, {"kws_sp_threshold_playback", t.SPPlaying},
	} {
		if v.value < 0 || v.value > 1000 {
			return nil, errors.New("Пороги активации задаются в тысячных от 1 до 1000. 0 сохраняет настройку прошивки.")
		}
		if v.value != 0 {
			flags = append(flags, fmt.Sprintf("-%s=%.3f", v.name, float64(v.value)/1000))
		}
	}
	if t.Raw {
		flags = append(flags, "-disable_opus=true")
	}
	return flags, nil
}

type settings struct {
	AlarmZone string `json:"alarm_zone"`
	thresholds
	MediaPort   int    `json:"media_port"`
	TTSPort     int    `json:"tts_port"`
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
	Args   arguments `json:"args"`
	Method string    `json:"method"`
	Config settings  `json:"config"`
}
type routeState struct {
	label                       atomic.Value
	tuning                      thresholds
	stock, failed               atomic.Bool
	connections, sent, requests atomic.Uint64
}

func (s *routeState) set(v string) { s.label.Store(v) }
func (s *routeState) get() string  { v, _ := s.label.Load().(string); return v }

func (c settings) validate(hasAgent bool) (bool, error) {
	_, _, sttPort, err := captureProfile(c.Capture)
	if err != nil {
		return false, errors.New("Неизвестный профиль распознавания.")
	}
	if sttPort != 0 && (c.Token != "" && c.Port == sttPort || c.Native != "off" && c.Native != "" && c.Native != "firmware" && c.Native != "local" && c.NativePort == sttPort || c.MediaPort == sttPort || c.TTSPort == sttPort) {
		return false, errors.New("Порт распознавания занят другим сервисом адаптера.")
	}
	if c.Client == "stock" {
		if !hasAgent || loadIdentity == nil {
			return false, errors.New("Нужен штатный voice-agent AS09A на Linux ARM64.")
		}
		if c.Token != "" || c.NativeToken != "" || c.Native != "firmware" || (c.Delivery != "" && c.Delivery != "direct") {
			return false, errors.New("Для stock выберите native_mode=firmware и delivery=direct. Оба поля токенов должны быть пустыми.")
		}
		return true, nil
	}
	if _, err := c.flags(); err != nil {
		return false, err
	}
	for _, p := range []int{c.MediaPort, c.TTSPort} {
		if p != 0 && (p < 1024 || p > 65535 || p == c.Port || p == c.NativePort && c.Native != "" && c.Native != "off") {
			return false, errors.New("Проверьте локальные порты медиа и синтеза.")
		}
	}
	managed := hasAgent && c.Client != "http"
	switch {
	case c.Client != "" && c.Client != "auto" && c.Client != "http":
		return false, errors.New("Неизвестный режим управления клиентом.")
	case managed && c.Delivery != "" && c.Delivery != "direct":
		return false, errors.New("Для клиента Xiaomi выберите delivery=direct.")
	case (!managed || c.Token != "") && (len(c.Token) < 24 || c.Port < 1024 || c.Port > 65535):
		return false, errors.New("Проверьте локальный токен и порт HTTP.")
	case c.Native == "local":
		if c.AlarmZone != "" {
			t, err := time.Parse("-07:00", c.AlarmZone)
			_, offset := t.Zone()
			if err != nil || t.Format("-07:00") != c.AlarmZone || offset < -12*3600 || offset > 14*3600 {
				return false, errors.New("Укажите сдвиг часового пояса в формате +03:00.")
			}
		}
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
	var adapter *backend
	var conn net.Conn
	var finished <-chan struct{}
	reply := func(state string, err error) {
		fields := map[string]any{"state": state, "route": route.get()}
		if adapter != nil && state == "running" {
			if status := adapter.recognitionStatus.Load(); status != nil {
				fields["route"] = route.get() + " · STT " + status.(string)
			}
		}
		if adapter != nil && state == "running" && !route.stock.Load() {
			adapter.device.status(fields)
		}
		if route.stock.Load() {
			fields["prod_connections"] = strconv.FormatUint(route.connections.Load(), 10)
			fields["prod_sent"] = strconv.FormatUint(route.sent.Load(), 10)
			fields["prod_requests"] = strconv.FormatUint(route.requests.Load(), 10)
		}
		msg := map[string]any{"status": fields}
		if state == "stopped" && route.stock.Load() && route.failed.Load() {
			msg["message"] = route.get()
		}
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
				adapter = b
				b.managed = managed
				route.tuning = cfg.thresholds
				b.device.mediaPort = cfg.MediaPort
				b.device.ttsPort = cfg.TTSPort
				if cfg.Client != "stock" {
					dir := os.Getenv("QUASAR_PLUGIN_DATA")
					// For a single-file plugin Bridge sets the private working directory
					// but only exports QUASAR_PLUGIN_DATA for a bundle.
					if dir == "" && os.Getenv(v1.EnvFD) != "" {
						dir, _ = os.Getwd()
					}
					b.device.clock.load(dir)
				}
				b.capture, b.recognize, _, _ = captureProfile(cfg.Capture)
				if b.recognize == nil {
					b.recognitionStatus.Store("Bridge")
				} else {
					b.recognitionStatus.Store(cfg.Capture)
				}
				if cfg.Client == "stock" {
					route.stock.Store(true)
					b.stock = &stockRoute{stats: &route}
				} else if cfg.Native == "local" {
					b.localCommands = true
					b.offset = cfg.AlarmZone
				} else if cfg.Native != "" && cfg.Native != "off" {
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
				if route.stock.Load() && route.failed.Load() {
					reply("stopped", nil)
					return
				}
				if conn == nil {
					reply("stopped", nil)
					continue
				}
			default:
				if adapter == nil {
					reply("stopped", errOffline)
					continue
				}
				reply("running", adapter.action(ctx, req.Method, req.Args))
				continue
			}
			reply("running", nil)
		}
	}
}

func serveAdapter(parent context.Context, conn net.Conn, b *backend, external net.Listener, route *routeState, device deviceSession) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	defer b.device.disconnect()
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
			route.failed.Store(true)
		} else if err := device(ctx, b, route); err != nil {
			route.set(err.Error())
			route.failed.Store(true)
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
	if b.stock != nil && !b.nativeGranted {
		return errors.New("Маруся • для stock разрешите native в настройках плагина.")
	}
	if manageClient == nil {
		return errors.New("Управление клиентом доступно на Linux ARM64.")
	}
	if b.stock != nil {
		return b.stock.serve(ctx, b)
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

	tuning, err := json.Marshal(route.tuning)
	if err != nil {
		return err
	}
	return manageClient(ctx, key+" "+string(tuning), &online, route)
}
