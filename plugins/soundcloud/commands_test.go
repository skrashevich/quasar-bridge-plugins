package main

import "testing"

func TestProviderCommandDetails(t *testing.T) {
	for _, tc := range []struct {
		text, action, query string
		kind                Kind
	}{
		{"включи https://soundcloud.com/artist/song", "resolve", "https://soundcloud.com/artist/song", TrackKind},
		{"ВКЛЮЧИ https://on.soundcloud.com/AbCdE?Token=MiXeD&Other=Aa", "resolve", "https://on.soundcloud.com/AbCdE?Token=MiXeD&Other=Aa", TrackKind},
		{"PLAY HTTPS://ON.SOUNDCLOUD.COM/AbCdE?Token=MiXeD", "resolve", "https://on.soundcloud.com/AbCdE?Token=MiXeD", TrackKind},
		{"включи артиста First на саундклауде", "search", "first", ArtistKind},
		{"найди песню First SoundCloud", "search", "first", TrackKind},
		{"включи плейлист Collection SoundCloud", "search", "collection", PlaylistKind},
		{"включи альбом Collection SoundCloud", "search", "collection", AlbumKind},
		{"включи избранное SoundCloud", "likes", "", TrackKind},
	} {
		t.Run(tc.text, func(t *testing.T) {
			c := parseProviderCommand(tc.text)
			if c.action != tc.action || c.query != tc.query || c.kind != tc.kind {
				t.Fatalf("got %+v", c)
			}
		})
	}
}

func TestVoiceOverridesStaticArguments(t *testing.T) {
	r := request{Method: "select", Text: "Саундклауд номер два"}
	r.Args.Number = 1
	if c := r.command(); c.action != "select" || c.number != 2 {
		t.Fatal(c)
	}
	r.Context.Prefix = "саундклауд номер"
	r.Text = "Саундклауд номер 4"
	if c := r.command(); c.number != 4 {
		t.Fatal(c)
	}
	r.Text = "Саундклауд номер"
	if c := r.command(); c.action != "" {
		t.Fatal(c)
	}
	r = request{Method: "favorite", Text: "Саундклауд убери лайк"}
	r.Args.Action = "like"
	if c := r.command(); c.action != "unlike" {
		t.Fatal(c)
	}
	r.Text = ""
	if c := r.command(); c.action != "like" {
		t.Fatal(c)
	}
}

func TestNamedVoiceBindings(t *testing.T) {
	cfg := Config{ServiceName: "Облако", ServiceAliases: "Облако звука, Радио"}
	for _, tc := range []struct{ method, phrase, query, action, want string }{
		{"play", "Облако включи Синий рассвет", "", "search", "синий рассвет"},
		{"play", "Облако звука поставь трек Синий рассвет", "", "search", "синий рассвет"},
		{"play", "Включи Синий рассвет из Облака", "Синий рассвет", "search", "синий рассвет"},
		{"find", "Найди в радио Синий рассвет", "", "search", "синий рассвет"},
		{"find", "Найди песню Синий рассвет на Облаке", "Синий рассвет", "search", "синий рассвет"},
		{"select", "Облако номер два", "", "select", ""},
		{"favorite", "Радио убери лайк", "", "unlike", ""},
		{"control", "Алиса, Облако звука пауза", "", "pause", ""},
		{"control", "Облако дальше", "", "next", ""},
		{"control", "Облако перемотай назад 4 секунды", "", "seek", ""},
		{"control", "Облако лайк", "", "", ""},
		{"find", "Облако найди мои лайки", "мои лайки", "", ""},
		{"play", "", "Синее облако", "search", "синее облако"},
	} {
		r := request{Method: tc.method, Text: tc.phrase}
		r.Args.Query = tc.query
		c := r.withServiceName(cfg).command()
		if c.action != tc.action || c.query != tc.want || tc.method == "find" && c.action != "" && !c.find || c.action == "select" && c.number != 2 {
			t.Errorf("%q: %+v", tc.phrase, c)
		}
	}
	r := request{Method: "play", Text: "Облако запусти микс Свет"}
	r.Context.Prefix = "облако запусти микс"
	if c := r.withServiceName(cfg).command(); c.query != "свет" {
		t.Fatal(c)
	}
}
