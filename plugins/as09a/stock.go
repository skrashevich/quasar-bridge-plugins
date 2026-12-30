package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"strings"
	"sync/atomic"
	"time"
)

const (
	productionHost = "vc.go.mail.ru"
	stockMode      = "stock"
	localPrefix    = "qb_as09a_"
	trustDir       = "/data/quasar-bridge/as09a-tls"
	agentCA        = trustDir + "/agent-ca.pem"
	factoryCA      = "/etc/ssl/certs/ca-certificates.crt"
)

type stockRoute struct {
	front     *voiceFront
	stats     *routeState
	online    atomic.Int32
	proxy     *httputil.ReverseProxy
	transport http.RoundTripper
	origin    string
}

// Inbound and outbound trust are deliberately separate. The operator supplies
// the server identity. No signing key, session file or account is needed here.
func serverIdentity(chain, key, bundle []byte, name string) (tls.Certificate, error) {
	pair, e := tls.X509KeyPair(chain, key)
	if e != nil {
		return tls.Certificate{}, errors.New("Не удалось загрузить сертификат сервера или ключ.")
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(bundle) {
		return tls.Certificate{}, errors.New("Пустой набор CA для voice-agent.")
	}
	inter := x509.NewCertPool()
	for _, raw := range pair.Certificate[1:] {
		c, e := x509.ParseCertificate(raw)
		if e != nil {
			return tls.Certificate{}, e
		}
		inter.AddCert(c)
	}
	leaf, e := x509.ParseCertificate(pair.Certificate[0])
	if e != nil || leaf.IsCA {
		return tls.Certificate{}, errors.New("Нужен конечный сертификат сервера.")
	}
	if _, e = leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: inter, DNSName: name}); e != nil {
		return tls.Certificate{}, errors.New("Сертификат сервера не подходит для заданного имени, срока действия или набора CA.")
	}
	return pair, nil
}

var loadIdentity func() (tls.Certificate, error)
var firmwarePeer func(net.Addr) bool
var hardwareSerial func(context.Context) string

func (s *stockRoute) serve(ctx context.Context, b *backend) error {
	if loadIdentity == nil || firmwarePeer == nil {
		return errors.New("Режим stock доступен на Linux ARM64.")
	}
	cert, e := loadIdentity()
	if e != nil {
		return e
	}
	l, e := net.Listen("tcp4", "127.0.0.1:443")
	if e != nil {
		return errors.New("Штатный клиент сохранён. Занят локальный порт 443.")
	}
	defer l.Close()
	// Load only the normal, system-provisioned cloud trust store. Never use
	// agent-ca.pem for outbound requests, even after the process is restarted.
	roots := x509.NewCertPool()
	pem, e := os.ReadFile(factoryCA)
	if e != nil || !roots.AppendCertsFromPEM(pem) {
		return errors.New("Недоступно штатное хранилище CA.")
	}
	tr := &http.Transport{
		DialContext:         (&net.Dialer{Timeout: 7 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots},
		MaxIdleConnsPerHost: 8, IdleConnTimeout: 70 * time.Second,
		TLSHandshakeTimeout: 8 * time.Second, ResponseHeaderTimeout: 35 * time.Second,
		DisableCompression: true,
	}
	defer tr.CloseIdleConnections()
	if b.recognize != nil {
		cc, e := openVoiceFront(tr.TLSClientConfig)
		if e != nil {
			return errors.New("Ошибка настройки Voice Front")
		}
		defer cc.Close()
		s.front = newVoiceFront(cc)
		if hardwareSerial != nil {
			s.front.serial = hardwareSerial(ctx)
		}
	}
	s.configure(productionHost, tr)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	srv := &http.Server{
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 90 * time.Second, MaxHeaderBytes: 64 << 10,
		TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}, NextProtos: []string{"http/1.1"},
			GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
				if !firmwarePeer(hello.Conn.RemoteAddr()) {
					return nil, errors.New("not voice-agent")
				}
				return nil, nil
			}},
		Handler:  http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { s.dispatch(w, r, b) }),
		ErrorLog: log.New(io.Discard, "", 0),
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer cancel()
		_ = srv.Serve(tls.NewListener(l, srv.TLSConfig))
	}()
	defer func() { cancel(); srv.Close(); <-done }()
	return manageClient(ctx, stockMode, &s.online, s.stats)
}

func (s *stockRoute) configure(origin string, tr http.RoundTripper) {
	s.origin = origin
	s.transport = tr
	s.proxy = &httputil.ReverseProxy{
		Rewrite: func(p *httputil.ProxyRequest) {
			// One origin only. Preserve the original query including duplicates.
			p.Out.URL.Scheme = "https"
			p.Out.URL.Host = origin
			p.Out.URL.User = nil
			p.Out.URL.RawQuery = p.In.URL.RawQuery
			p.Out.Host = origin
		},
		Transport: tr, FlushInterval: -1,
		ModifyResponse: func(resp *http.Response) error {
			if resp.StatusCode == 101 && resp.Request.URL.Path == "/connect" {
				s.online.Add(1)
				s.stats.connections.Add(1)
				// ReverseProxy owns the upgraded stream until either endpoint closes.
				// Tie the count to this request, not to the number of dials.
				context.AfterFunc(resp.Request.Context(), func() { s.online.Add(-1) })
			}
			return nil
		},
		ErrorLog:     log.New(io.Discard, "", 0),
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) { w.WriteHeader(http.StatusBadGateway) },
	}
}

func (s *stockRoute) dispatch(w http.ResponseWriter, r *http.Request, b *backend) {
	if r.TLS == nil || (r.Host != s.origin && r.Host != s.origin+":443") || r.Method == "CONNECT" || r.URL.IsAbs() || r.URL.User != nil || !strings.HasPrefix(r.URL.Path, "/") {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	switch r.Method + " " + r.URL.Path {
	case "POST /phrase/create", "POST /phrase/create/0chunk", "POST /phrase/create/text":
		b.startPhrase(w, r)
		return
	case "GET /stream":
		if strings.HasPrefix(r.URL.Query().Get("stream_id"), localPrefix) {
			b.local(w, r)
			return
		}
	case "POST /phrase/add", "GET /phrase/result", "POST /phrase/result", "POST /phrase/cancel", "POST /phrase/abort", "GET /phrase/commands", "POST /phrase/commands":
		id := r.URL.Query().Get("phrase_id")
		// Some firmware versions use the server identifier obtained in a
		// result on subsequent polls. It is the same turn, not a new action.
		p := b.lookup()
		if p != nil && p.wire != nil && r.URL.Path == "/phrase/result" {
			if target := p.wire.remote.Load(); target != nil && id == *target {
				b.answer(w, r, p, false)
				return
			}
		}
		if strings.HasPrefix(id, localPrefix) {
			if p == nil || p.id != id || p.wire == nil {
				w.WriteHeader(http.StatusGone)
				return
			}
			switch r.URL.Path {
			case "/phrase/commands", "/phrase/cancel", "/phrase/abort":
				target := p.wire.remote.Load()
				if r.URL.Path != "/phrase/commands" {
					p.cancel()
				}
				if target == nil {
					if r.URL.Path == "/phrase/commands" {
						w.WriteHeader(404)
					} else {
						respond(w, map[string]bool{"cancelled": true})
					}
					return
				}
				r.URL.RawQuery = replaceID(r.URL.RawQuery, *target)
			default:
				b.local(w, r)
				return
			}
		}
	}
	s.stats.requests.Add(1)
	s.proxy.ServeHTTP(w, r)
}
