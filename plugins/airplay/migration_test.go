package main

import (
	"bytes"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMigrateSettings(t *testing.T) {
	old := t.TempDir()
	t.Chdir(t.TempDir())
	if err := os.WriteFile(filepath.Join(old, "identity.json"), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Name: "Office", Interface: "eth0", ListenAddress: ":7000", Device: "hw:0", DataDir: old, Aplay: "/bin/custom", OutputDelayMS: new(0), InitialVolumeDB: new(-18.25)}
	raw, err := json.Marshal(Request{Method: "migrate", Config: &cfg})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := serve(t.Context(), bytes.NewReader(raw), &out); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), old) || strings.Contains(out.String(), cfg.Aplay) {
		t.Fatal("private path in settings")
	}
	var res struct {
		Status struct {
			Settings Config `json:"settings"`
			State    string `json:"state"`
		} `json:"status"`
	}
	if err := json.Unmarshal(out.Bytes(), &res); err != nil || res.Status.State != "stopped" {
		t.Fatalf("%v %s", err, out.Bytes())
	}
	got, err := receiverConfig(res.Status.Settings)
	if err != nil || got.Name != cfg.Name || got.ListenAddress != cfg.ListenAddress || got.Interface != "eth0" || got.Device != cfg.Device || got.DataDir != old || got.Aplay != cfg.Aplay || got.OutputDelayMS == nil || *got.OutputDelayMS != 0 || got.InitialVolumeDB == nil || *got.InitialVolumeDB != -18.25 {
		t.Fatal(got, err)
	}
	info, err := os.Stat(legacyFile)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal(info, err)
	}
	if b, err := os.ReadFile(filepath.Join(old, "identity.json")); err != nil || string(b) != "keep" {
		t.Fatal("changed pairing identity")
	}
	got, err = receiverConfig(Config{Name: "Changed"})
	if err != nil || got.Name != "Changed" || got.DataDir != old || got.InitialVolumeDB != nil || got.OutputDelayMS != nil {
		t.Fatal("old settings override", got, err)
	}
}

func TestReceiverSettings(t *testing.T) {
	t.Chdir(t.TempDir())
	c, err := receiverConfig(Config{})
	if err != nil || !filepath.IsAbs(c.DataDir) || c.OutputDelayMS != nil || c.InitialVolumeDB != nil {
		t.Fatal(c, err)
	}
	for _, cfg := range []Config{{Volume: "NaN"}, {Volume: "1"}, {Delay: "-1"}, {Delay: "5001"}, {ListenAddress: "missing-port"}, {Name: " "}} {
		if _, err := receiverConfig(cfg); err == nil {
			t.Fatal(cfg)
		}
	}
}

func TestVoiceNameDoesNotRenameReceiver(t *testing.T) {
	t.Chdir(t.TempDir())
	var req Request
	if err := json.Unmarshal([]byte(`{"method":"start","config":{"name":"Speaker","service_name":"Приёмник","service_aliases":"аудио, плеер"}}`), &req, json.RejectUnknownMembers(true)); err != nil {
		t.Fatal(err)
	}
	cfg, err := receiverConfig(*req.Config)
	if err != nil || cfg.Name != "Speaker" {
		t.Fatalf("network name %q, error %v", cfg.Name, err)
	}
}
