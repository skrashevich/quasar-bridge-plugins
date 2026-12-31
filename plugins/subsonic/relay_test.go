package main

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestRelay(t *testing.T) {
	p := testPlayer(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Has("vsid") {
			t.Error("forwarded local session ID")
		}
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Error("forwarded a caller header")
		}
		w.Header().Set("Set-Cookie", "secret")
		switch r.URL.Path {
		case "/prefix/rest/getCoverArt.view":
			if q.Get("id") != "cover 7" || q.Get("size") != "512" {
				t.Error("wrong cover")
			}
			w.Header().Set("Content-Type", "image/jpeg")
			io.WriteString(w, "image")
		case "/prefix/rest/stream.view":
			if q.Get("id") == "bad" {
				w.Header().Set("Content-Type", "text/xml")
				io.WriteString(w, "<error>secret</error>")
				return
			}
			if q.Get("id") != "id+8" || q.Get("format") != "mp3" {
				t.Error("wrong stream")
			}
			w.Header().Set("Content-Type", "audio/mpeg")
			http.ServeContent(w, r, "test.mp3", time.Time{}, strings.NewReader("0123456789"))
		default:
			t.Error("unexpected endpoint")
		}
	})
	fetch := func(method, raw, byteRange string, status int, want string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, raw, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "secret")
		req.Header.Set("Cookie", "a=b")
		if byteRange != "" {
			req.Header.Set("Range", byteRange)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != status || resp.Header.Get("Set-Cookie") != "" || strings.Contains(string(body), "secret") || status < 400 && string(body) != want {
			t.Fatalf("%s: %d, %q, %v", method, resp.StatusCode, body, err)
		}
		if status == 206 && (resp.Header.Get("Content-Range") != "bytes 2-4/10" || resp.ContentLength != 3) {
			t.Error("missing range headers")
		}
	}
	audio, cover := p.relay.register(song{ID: "id+8", Cover: "cover 7"})
	fetch("HEAD", audio, "", 200, "")
	fetch("GET", audio+"?vsid=local-token", "", 200, "0123456789")
	fetch("GET", audio+"?vsid=a&vsid=b", "", 404, "")
	fetch("GET", audio+"?vsid=%00", "", 404, "")
	fetch("GET", audio, "bytes=2-4", 206, "234")
	fetch("GET", audio, "", 200, "0123456789")
	fetch("GET", cover, "", 200, "image")
	fetch("POST", audio, "", 405, "")
	fetch("GET", audio+"?id=9", "", 404, "")
	fetch("GET", audio, "bytes=1-2,4-5", 416, "")
	next, _ := p.relay.register(song{ID: "bad"})
	fetch("GET", audio, "", 404, "")
	fetch("GET", cover, "", 404, "")
	fetch("GET", next, "", 502, "")
	p.stop()
	fetch("GET", next, "", 404, "")
}
