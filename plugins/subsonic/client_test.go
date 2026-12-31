package main

import (
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

const sampleSongs = `<song id="7" title="Первый" artist="Тест" duration="60" coverArt="cover 7"/>
<song id="id+8" title="Второй" duration="90.5"/>`

func testConfig(base string) config {
	return config{Server: base + "/prefix/rest/", User: "demo+user", Password: "тест & ?!", Limit: 5}
}

func server(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	var salts sync.Map
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		cfg := testConfig("")
		salt := q.Get("s")
		token := md5.Sum([]byte(cfg.Password + salt))
		if _, used := salts.LoadOrStore(salt, true); used || len(salt) < 6 || q.Get("t") != hex.EncodeToString(token[:]) ||
			q.Has("p") || q.Get("u") != cfg.User || q.Get("v") != "1.13.0" || q.Get("f") != "xml" || q.Get("c") == "" {
			t.Error("invalid token authentication or reused salt")
		}
		if !strings.HasPrefix(r.URL.Path, "/prefix/rest/") || !strings.HasSuffix(r.URL.Path, ".view") {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func reply(w http.ResponseWriter, payload string) {
	w.Header().Set("Content-Type", "text/xml")
	fmt.Fprintf(w, `<subsonic-response xmlns="http://subsonic.org/restapi" status="ok" version="1.16.0">%s</subsonic-response>`, payload)
}

func TestCatalog(t *testing.T) {
	base := server(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch strings.TrimPrefix(r.URL.Path, "/prefix/rest/") {
		case "search3.view":
			switch q.Get("query") {
			case "R&B + поп":
				reply(w, `<searchResult3><song id="bad" title="video" duration="1" isVideo="true"/><song id="x" title="missing"/>`+sampleSongs+`</searchResult3>`)
			case "Тест":
				reply(w, `<searchResult3><artist id="artist" name="Тест"/></searchResult3>`)
			case "Альфа":
				reply(w, `<searchResult3><album id="a" name="Альфа 2"/><album id="b" name="АЛЬФА"/></searchResult3>`)
			default:
				t.Error("wrong query")
			}
		case "getArtist.view":
			if q.Get("id") != "artist" {
				t.Error("wrong artist")
			}
			reply(w, `<artist><album id="b"/></artist>`)
		case "getAlbum.view":
			if q.Get("id") != "b" {
				t.Error("wrong album")
			}
			reply(w, "<album>"+sampleSongs+"</album>")
		case "getPlaylists.view":
			reply(w, `<playlists><playlist id="list" name="Поездка"/></playlists>`)
		case "getPlaylist.view":
			if q.Get("id") != "list" {
				t.Error("wrong playlist")
			}
			reply(w, "<playlist>"+strings.ReplaceAll(sampleSongs, "<song", "<entry")+"</playlist>")
		case "getStarred2.view":
			reply(w, "<starred2>"+sampleSongs+"</starred2>")
		case "getRandomSongs.view":
			if q.Get("size") != "1" {
				t.Error("size not applied")
			}
			reply(w, "<randomSongs>"+sampleSongs+"</randomSongs>")
		default:
			t.Error("unexpected endpoint")
		}
	})
	cfg := testConfig(base)
	cfg.Server = base + "/prefix/"
	c, err := newClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer c.http.CloseIdleConnections()
	for _, tc := range []struct{ kind, query string }{
		{"track", "R&B + поп"}, {"album", "Альфа"}, {"", "Альфа"}, {"artist", "Тест"}, {"", "Тест"}, {"playlist", "поездка"}, {"starred", ""}, {"random", ""},
	} {
		songs, err := c.tracks(t.Context(), tc.kind, tc.query, 1)
		if err != nil || len(songs) != 1 || songs[0].ID != "7" || songs[0].duration() != 60000 {
			t.Fatalf("%+v => %+v %v", tc, songs, err)
		}
	}
	songs, err := c.tracks(t.Context(), "track", "Тест", 5)
	if err != nil || len(songs) != 0 {
		t.Fatal("explicit track search expanded into an artist")
	}
	if _, err := c.tracks(t.Context(), "playlist", "нет", 3); err == nil {
		t.Fatal("opened unrelated playlist")
	}
}

func TestConfigAndErrors(t *testing.T) {
	for _, base := range []string{"", "ftp://example.org", "https://u:p@example.org", "https://example.org?q=x", "https://example.org/#x"} {
		cfg := testConfig("")
		cfg.Server = base
		if _, err := newClient(cfg); err == nil {
			t.Errorf("accepted %q", base)
		}
	}
	for _, n := range []int{-1, 0, 101} {
		cfg := testConfig("https://example.org")
		cfg.Limit = n
		if _, err := newClient(cfg); err == nil {
			t.Errorf("accepted limit %d", n)
		}
	}
	foreign := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("followed cross-origin redirect") }))
	defer foreign.Close()
	base := server(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("query") {
		case "auth":
			io.WriteString(w, `<subsonic-response status="failed"><error code="40" message="secret"/></subsonic-response>`)
		case "redirect":
			http.Redirect(w, r, foreign.URL, 302)
		case "http":
			http.Error(w, "secret", 401)
		default:
			io.WriteString(w, "<html>secret</html>")
		}
	})
	c, err := newClient(testConfig(base))
	if err != nil {
		t.Fatal(err)
	}
	for q, want := range map[string]error{"auth": errLogin, "http": errLogin, "redirect": errResponse, "xml": errResponse} {
		if _, err = c.tracks(t.Context(), "track", q, 1); !errors.Is(err, want) {
			t.Errorf("%s: %v", q, err)
		}
	}
}
