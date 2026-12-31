package main

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func testPlayer(t *testing.T, handler http.HandlerFunc) *player {
	t.Helper()
	p, closePlayer, err := start(testConfig(server(t, handler)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closePlayer)
	return p
}

func command(t *testing.T, p *player, raw string) response {
	t.Helper()
	var req request
	if err := json.Unmarshal([]byte(raw), &req); err != nil {
		t.Fatal(err)
	}
	return p.handle(t.Context(), req)
}

func TestSearchAndSelect(t *testing.T) {
	p := testPlayer(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("query") == "нет" {
			reply(w, "<searchResult3/>")
			return
		}
		if q.Get("query") != "Тест" || q.Get("songCount") != "5" {
			t.Error("wrong query")
		}
		reply(w, "<searchResult3>"+sampleSongs+"</searchResult3>")
	})
	for _, raw := range []string{
		`{"method":"find","text":"Саб соник найди Тест!"}`,
		`{"method":"find","args":{"query":"Тест"},"player":{"available":true}}`,
		`{"method":"find","text":"В моей коллекции Тест","context":{"prefix":"в моей коллекции"}}`,
	} {
		res := command(t, p, raw)
		if len(res.Result) != 2 || res.Playback != nil || res.Status["connected"] != false {
			t.Fatalf("bad search %+v", res)
		}
	}
	if res := command(t, p, `{"method":"select","args":{"number":1}}`); res.Playback != nil {
		t.Fatal("played without a speaker")
	}
	res := command(t, p, `{"method":"select","text":"Сабсоник номер два","args":{"number":1},"player":{"available":true}}`)
	if res.Playback == nil || res.Playback.Title != "Второй" || res.Playback.Duration != 90500 {
		t.Fatalf("wrong selection %+v", res)
	}
	for _, raw := range []string{
		`{"method":"play","args":{"query":"нет"},"player":{"available":true}}`,
		`{"method":"find","args":{"query":"нет"}}`,
		`{"method":"select","args":{"number":1},"player":{"available":true}}`,
		`{"method":"what"}`, `{"method":"queue"}`,
	} {
		if r := command(t, p, raw); r.Playback != nil || r.Status["track"] != "Второй" {
			t.Fatalf("changed active queue %+v", r)
		}
	}
}

func TestQueueOwnershipAndOffsets(t *testing.T) {
	p := testPlayer(t, func(w http.ResponseWriter, r *http.Request) { reply(w, "<randomSongs>"+sampleSongs+"</randomSongs>") })
	run := func(method, action, event string, player string) response {
		return command(t, p, fmt.Sprintf(`{"method":%q,"args":{"action":%q},"event":%q,"player":{"available":true%s}}`, method, action, event, player))
	}
	first := run("random", "", "", "")
	if first.Playback == nil || first.Status["up_next"] != "Второй" {
		t.Fatal("missing queue")
	}
	if r := run("media", "pause", "", `,"offset_ms":1234`); r.Playback.Command != "pause" {
		t.Fatal("pause")
	}
	if r := run("playback.event", "", "finished", ""); r.Playback != nil {
		t.Fatal("advanced while paused")
	}
	if r := run("media", "resume", "", ""); r.Playback.Offset != 1234 || r.Playback.URL == first.Playback.URL {
		t.Fatal("resume position or URL")
	}
	run("media", "pause", "", "")
	if r := run("media", "resume", "", `,"can_resume":true`); r.Playback.Command != "resume" || r.Playback.URL != "" {
		t.Fatal("native resume")
	}
	if r := run("media", "next", "", ""); r.Playback.Title != "Второй" {
		t.Fatal("next")
	}
	if r := run("media", "previous", "", ""); r.Playback.Title != "Первый" {
		t.Fatal("previous")
	}
	if r := run("playback.event", "", "stopped", `,"offset_ms":59990`); r.Playback.Title != "Второй" {
		t.Fatal("missed EOF")
	}
	if r := run("playback.event", "", "finished", ""); r.Status["connected"] != false || r.Playback != nil {
		t.Fatal("queue did not end")
	}
	run("random", "", "", "")
	if r := run("playback.event", "", "failed", ""); r.Playback.Title != "Второй" {
		t.Fatal("did not skip failed track")
	}
	run("random", "", "", "")
	if r := run("playback.event", "", "stopped", ""); r.Status["connected"] != false || r.Playback != nil {
		t.Fatal("advanced after interruption")
	}
	run("random", "", "", "")
	if r := run("playback.event", "", "finished", `,"replaced":true`); r.Status["connected"] != false || r.Playback != nil {
		t.Fatal("advanced after replacement")
	}
}

func TestStdio(t *testing.T) {
	base := server(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/prefix/rest/ping.view":
			reply(w, "")
		case "/prefix/rest/search3.view":
			reply(w, "<searchResult3>"+sampleSongs+"</searchResult3>")
		default:
			t.Error("unexpected request")
		}
	})
	cfg := testConfig(base)
	start, err := json.Marshal(request{Method: "start", Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	in := string(start) + `
{"method":"check"}
{"method":"play","text":"Сабсоник включи тест","player":{"available":true}}
{"method":"control","text":"Сабсоник пауза","player":{"available":true}}
{"method":"media","args":{"action":"stop"},"player":{"available":true}}
{"method":"status"}
{"method":"stop"}
`
	var out bytes.Buffer
	if err = serve(strings.NewReader(in), &out); err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{cfg.User, cfg.Password, base, "?", "/rest/"} {
		if strings.Contains(out.String(), secret) {
			t.Fatal("credential or upstream URL in output")
		}
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 7 {
		t.Fatalf("%d replies", len(lines))
	}
	for i, fragment := range []string{`"state":"running"`, "1.16.0", "http://127.0.0.1:", `"command":"pause"`, `"command":"stop"`, `"state":"running"`, `"state":"stopped"`} {
		if !strings.Contains(lines[i], fragment) {
			t.Errorf("reply %d missing %s", i, fragment)
		}
	}
}

func TestVoiceQueries(t *testing.T) {
	for input, want := range map[string][2]string{
		"Сабсоник включи альбом Сигнал":         {"album", "Сигнал"},
		"Включи в сабсонике исполнителя Тест":   {"artist", "Тест"},
		"Суб соник поставь плейлист Для работы": {"playlist", "Для работы"},
		"Subsonic play track Demo":              {"track", "Demo"},
		"Сабсоник включи 1984":                  {"", "1984"},
	} {
		kind, q := (request{Method: "play", Text: input}).searchTerms("")
		if kind != want[0] || q != want[1] {
			t.Errorf("%s → %s, %s", input, kind, q)
		}
	}
}

func TestNamedMusicService(t *testing.T) {
	const suffixes = "с пример музыки, из пример музыки, на пример музыке, sprimer музыки"
	for _, tc := range []struct{ prefix, text, want string }{
		{"включи песню", "Включи песню Синий рассвет с Пример музыки", "Синий рассвет"},
		{"алиса, включи песню", "Алиса, включи песню «Синий рассвет» с пример музыки!", "Синий рассвет"},
		{"поставь трек", "Поставь трек Тест из ПРИМЕР музыки", "Тест"},
		{"включи песню", "Включи песню Синий рассвет sprimer музыки", "Синий рассвет"},
		{"включи песню", "Включи песню Неsprimer музыки", ""},
		{"найди песню", "Найди песню Тест на пример музыке", "Тест"},
		{"включи песню", "Включи песню на другой музыке", ""},
		{"включи песню", "Включи песню с пример музыки", ""},
		{"включи песню", "Включи песню Тест с пример музыки завтра", ""},
		{"включи песню", "Включи песню Тест", ""},
		{"пример включи", "Пример включи Синий рассвет", "Синий рассвет"},
	} {
		r := request{Method: "play", Text: tc.text}
		r.Context.Prefix = tc.prefix
		if got := r.musicQuery(suffixes); got != tc.want {
			t.Errorf("%q: %q, want %q", tc.text, got, tc.want)
		}
		r.Args.Query = "Тест с пример музыки"
		if got := r.musicQuery(suffixes); got != r.Args.Query {
			t.Error("changed explicit panel query")
		}
	}
}

func TestServiceNameWithoutContext(t *testing.T) {
	cfg := config{ServiceName: "Маяк", ServiceAliases: "Мой маяк, Фонотека"}
	for _, tc := range []struct{ text, query string }{
		{"Маяк включи Синий рассвет", "Синий рассвет"},
		{"Мой маяк найди Синий рассвет", "Синий рассвет"},
		{"Включи в маяке Синий рассвет", "Синий рассвет"},
		{"Фонотека поставь джаз", "джаз"},
		{"Маяк включил песню", "Маяк включил песню"},
	} {
		r := request{Text: tc.text}
		if got := r.namedPrefix(cfg).query(); got != tc.query {
			t.Errorf("%s: %q", tc.text, got)
		}
	}
	if n := (request{Text: "Маяк номер два"}).namedPrefix(cfg).selection(); n != 2 {
		t.Errorf("number=%d", n)
	}
	for _, q := range []string{"Синий рассвет", "песню Синий рассвет", "трек Синий рассвет"} {
		r := request{Method: "play", Text: "Включи " + q + " из Маяка"}
		r.Args.Query = q
		if _, title := r.namedPrefix(cfg).searchTerms(""); title != "Синий рассвет" {
			t.Errorf("title=%q", title)
		}
	}
}
