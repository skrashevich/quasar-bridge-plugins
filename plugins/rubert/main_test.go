package main

import (
	"bytes"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
)

func TestWordPiece(t *testing.T) {
	m := encoder{vocab: map[string]int{"[CLS]": 2, "[SEP]": 3, "[UNK]": 1, "свет": 100, "##а": 101, "?": 102}}
	if ids := m.tokenize("света? светило"); !slices.Equal(ids, []int{2, 100, 101, 102, 1, 3}) {
		t.Fatal(ids)
	}
	if m.tokenize(" ") != nil || m.tokenize(strings.Repeat("свет ", maxTokens)) != nil {
		t.Fatal("truncation")
	}
}
func TestMissingFiles(t *testing.T) {
	var out bytes.Buffer
	if err := serve(strings.NewReader("{\"method\":\"start\"}\n"), &out, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	var res response
	if json.Unmarshal(out.Bytes(), &res) != nil || res.Error == "" || res.Status["state"] != "stopped" {
		t.Fatal(out.String())
	}
}

// Also run by prepare.py against every newly generated bundle.
func TestPackagedClassifier(t *testing.T) {
	root := os.Getenv("RUBERT_TEST_MODEL")
	if root == "" {
		t.Skip("requires prepared model")
	}
	var in, out bytes.Buffer
	enc := json.NewEncoder(&in)
	enc.Encode(request{Method: "start"})
	cases := []struct {
		text, route string
		commands    map[string]string
	}{
		{"Сочини короткую сказку о роботе", "llm", nil},
		{"Включи свет в кабинете", "home", nil},
		{"Привет", "yandex", nil},
		{"Включи саундклауд", "command", map[string]string{"music": "включи саундклауд"}},
		{"Включи саундклауд", "unknown", map[string]string{"music": "включи саундклауд", "other": "включи саундклауд"}},
		{"", "unknown", nil},
	}
	for _, tc := range cases {
		enc.Encode(request{Method: "classifier.classify", Text: tc.text, Commands: tc.commands})
	}
	enc.Encode(request{Method: "stop"})
	if err := serve(&in, &out, root); err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(&out)
	var start, stop response
	if dec.Decode(&start) != nil || start.Status["state"] != "running" {
		t.Fatal(start)
	}
	for _, tc := range cases {
		var res response
		if dec.Decode(&res) != nil || res.Classification == nil {
			t.Fatal(tc.text, res)
		}
		d := res.Classification
		if d.Route != tc.route || d.Confidence < 0 || d.Confidence > 1 || tc.route == "command" && d.Command != "music" {
			t.Fatal(tc.text, d)
		}
	}
	if dec.Decode(&stop) != nil || stop.Status["state"] != "stopped" {
		t.Fatal(stop)
	}
}
