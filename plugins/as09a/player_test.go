package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	v1 "github.com/skrashevich/quasar-bridge/pkg/platform/v1"
)

func TestPlayerSourceBoundary(t *testing.T) {
	const suffix = "/audio/1234567890abcdef"
	valid := "http://127.0.0.1:18883" + suffix
	if !mediaSource(valid) {
		t.Fatal("relay rejected")
	}
	for _, url := range []string{"http://192.168.1.1:18883" + suffix, "http://example.org" + suffix, "file:///tmp/test", "http://127.0.0.1:80" + suffix, "http://127.0.0.1:18883/config", valid + "?target=x", "http://user@127.0.0.1:18883" + suffix, valid + "/../admin"} {
		if mediaSource(url) {
			t.Errorf("accepted %s", url)
		}
	}
	for _, m := range []*v1.Media{{URL: valid, OffsetMS: 1, Live: true}, {URL: valid, Format: &v1.Format{Codec: "pcm_s16le", Rate: 44100, Channels: 12}}} {
		if validMedia(m) {
			t.Fatal("invalid parameters")
		}
	}
}
func TestPlayerHLSAndRedirects(t *testing.T) {
	var base string
	mux := http.NewServeMux()
	const token = "/soundcloud/1234567890abcdef"
	mux.HandleFunc(token+".m3u8", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "#EXTM3U\n%s%s1\n%s%s2\n#EXT-X-ENDLIST\n", base, token, base, token)
	})
	mux.HandleFunc(token+"1", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "first") })
	mux.HandleFunc(token+"2", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "second") })
	mux.HandleFunc(token+"3", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, token+"1", 302) })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	base = srv.URL
	var b bytes.Buffer
	if err := streamMedia(t.Context(), base+token+".m3u8", &b); err != nil || b.String() != "firstsecond" {
		t.Fatal(err, b.String())
	}
	if err := streamMedia(t.Context(), base+token+"3", &b); err == nil {
		t.Fatal("followed redirect")
	}
	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprintln(w, "#EXTM3U\n"+base+token+"1") }))
	defer foreign.Close()
	if err := streamMedia(t.Context(), foreign.URL+token+".m3u8", &b); err == nil {
		t.Fatal("cross-origin HLS accepted")
	}
}
func TestPlayerTransportOwnership(t *testing.T) {
	p := new(mediaPlayer)
	s := &mediaStream{id: "current", cancel: func() {}}
	p.current = s
	for _, mode := range strings.Fields("pause resume stop seek") {
		if ok, _ := p.command(&v1.Params{Mode: mode, OutputID: "stale"}); ok {
			t.Fatal(mode)
		}
	}
	for _, mode := range []string{"pause", "resume", "stop"} {
		if ok, _ := p.command(&v1.Params{Mode: mode, OutputID: "current"}); !ok || s.paused.Load() != (mode == "pause") {
			t.Fatal(mode)
		}
	}
	if p.current != nil {
		t.Fatal("stop retained ownership")
	}
}
