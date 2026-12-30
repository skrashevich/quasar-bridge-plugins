package main

import (
	"crypto/rand"
	"os"
	"strings"
	"testing"
)

func TestStockTLSPreflight(t *testing.T) {
	dir := t.TempDir() + "/tls"
	check := func(detail string) {
		t.Helper()
		if err := checkTrustDir(dir); err == nil || !strings.Contains(err.Error(), detail) {
			t.Fatalf("expected diagnostic for %q, got %v", detail, err)
		}
	}
	check(dir)
	if err := os.Symlink(t.TempDir(), dir); err != nil {
		t.Fatal(err)
	}
	check("тип файла")
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() != 0 {
		check("владелец root")
		return
	}
	for _, name := range []string{"agent-ca.pem", "server.pem", "server.key"} {
		check(name)
		if err := os.WriteFile(dir+"/"+name, []byte("placeholder"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := checkTrustDir(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir+"/server.key", 0644); err != nil {
		t.Fatal(err)
	}
	check("только у root")
	if err := os.Truncate(dir+"/agent-ca.pem", 0); err != nil {
		t.Fatal(err)
	}
	check("пуст")
}

func TestStockConfiguration(t *testing.T) {
	cfg := settings{Client: "stock", Native: "firmware", Delivery: "direct"}
	if managed, err := cfg.validate(true); !managed || err != nil {
		t.Fatalf("stock rejected: %v", err)
	}
	cfg.Capture = "marusia"
	if managed, err := cfg.validate(true); !managed || err != nil {
		t.Fatalf("stock Voice Front rejected: %v", err)
	}
	if _, err := cfg.validate(false); err == nil {
		t.Fatal("missing firmware")
	}
	for _, bad := range []settings{
		{Client: "http", Native: "firmware", Token: rand.Text(), Port: 18090},
		{Client: "auto", Native: "firmware"},
		{Client: "stock", Native: "audio", NativePort: 18081},
		{Client: "stock", Native: "firmware", NativeToken: rand.Text()},
		{Client: "stock", Native: "firmware", Token: rand.Text(), Port: 18090},
		{Client: "stock", Native: "firmware", Delivery: "paged"},
	} {
		if _, err := bad.validate(true); err == nil {
			t.Fatal("invalid combination accepted")
		}
	}
}

func TestOwnedFirmwareSocket(t *testing.T) {
	const row = "  7: 0100007F:9A95 0100007F:01BB 01 00000000:00000000 00:00000000 00000000 0 0 1742 1\n"
	for _, tc := range []struct {
		peer, inode string
		want        bool
	}{{"0100007F:9A95", "1742", true}, {"0100007F:9A95", "996", false}, {"0100007F:9A94", "1742", false}} {
		if got := hasSocket(strings.NewReader(row), tc.peer, "0100007F:01BB", map[string]bool{"socket:[" + tc.inode + "]": true}); got != tc.want {
			t.Fatal("unexpected loopback admission")
		}
	}
}

func TestSerialOutput(t *testing.T) {
	for line, want := range map[string]string{
		"SERIAL=X-01_3\n":                    "X-01_3",
		"SERIAL='X01'":                       "X01",
		`SERIAL="A01"`:                       "A01",
		"SERIAL=":                            "",
		"SERIAL='unclosed":                   "",
		"SERIAL=X\nOTHER=1":                  "",
		"SERIAL=$(echo example)":             "",
		"OTHER=Y":                            "",
		"SERIAL=" + strings.Repeat("x", 129): "",
	} {
		if parseSerial(line) != want {
			t.Errorf("wrong serial for %q", line)
		}
	}
}
