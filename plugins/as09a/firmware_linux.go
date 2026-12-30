package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

const (
	agentWrapper = agentPath + ".sh"
	initScript   = "/etc/init.d/S97voice-agent.sh"
	agentData    = "/data/voice-agent"
)

var agentEnv = []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "HOME=/root", "LANG=C", "XDG_CONFIG_HOME=/var"}

func checkFirmwareProgram(p, hash string) error {
	f, e := os.Open(p)
	if e != nil {
		return e
	}
	h := sha256.New()
	_, e = io.Copy(h, f)
	f.Close()
	if e != nil {
		return e
	}
	if fmt.Sprintf("%x", h.Sum(nil)) != hash {
		return fmt.Errorf("неизвестная версия %s, нужна AS09A VER0201", p)
	}
	if e = syscall.Access(p, 1); e != nil {
		return fmt.Errorf("%s: %w", p, e)
	}
	return nil
}

func checkFiles() error {
	for p, hash := range map[string]string{
		agentPath:    "0fab5c212d7d1e5ab3c5196b118b4e50a1cc1a457b59179b630ade2c1d36fa73",
		agentWrapper: "8a234e5b7354a3981128c827aa5b7d766b3dfdb9e27f9196948b43bd3a36263a",
		initScript:   "7458ef8b1a51f831738efeb3198365657f33ac870c79205c410c9c9fb3cef9c2",
	} {
		if e := checkFirmwareProgram(p, hash); e != nil {
			return e
		}
	}
	for _, p := range []string{"/dev/watchdog", "/bin/sh", "/usr/bin/pgrep", "/dev/null"} {
		if _, e := os.Stat(p); e != nil {
			return e
		}
	}
	for _, p := range []string{agentData, "/etc/hosts", "/etc/nsswitch.conf"} {
		info, e := os.Lstat(p)
		if e != nil {
			return e
		}
		if (p == agentData && !info.IsDir()) || (p != agentData && !info.Mode().IsRegular()) {
			return fmt.Errorf("неожиданный тип %s", p)
		}
	}
	return nil
}

// Returns 0 only if no voice-agent exists. Reject foreign or duplicate processes.
func current() (int, error) {
	self, e := os.Stat(agentPath)
	if e != nil {
		return 0, e
	}
	dirs, e := os.ReadDir("/proc")
	if e != nil {
		return 0, e
	}
	pid := 0
	for _, d := range dirs {
		n, e := strconv.Atoi(d.Name())
		if e != nil {
			continue
		}
		p := "/proc/" + d.Name()
		s, e := os.ReadFile(p + "/comm")
		if e != nil || strings.TrimSpace(string(s)) != "voice-agent" {
			continue
		}
		f, e := os.Stat(p + "/exe")
		if os.IsNotExist(e) {
			continue
		}
		if e != nil || !os.SameFile(self, f) || pid != 0 {
			return 0, errors.New("обнаружен посторонний или второй voice-agent")
		}
		pid = n
	}
	return pid, nil
}
func sameMount(pid int) bool {
	a, e := os.Stat("/proc/self/ns/mnt")
	if e != nil {
		return false
	}
	b, e := os.Stat(fmt.Sprintf("/proc/%d/ns/mnt", pid))
	return e == nil && os.SameFile(a, b)
}

// Only this child sees the mounts. No write to the original data directory.
func isolatedAgent() error {
	if os.Getppid() <= 1 {
		return errors.New("нет отдельного mount namespace")
	}
	my, e := os.Stat("/proc/self/ns/mnt")
	if e != nil {
		return e
	}
	par, e := os.Stat(fmt.Sprintf("/proc/%d/ns/mnt", os.Getppid()))
	if e != nil || os.SameFile(my, par) {
		return errors.New("изоляция не подтверждена")
	}
	if e = syscall.Mount("", "/", "", syscall.MS_PRIVATE|syscall.MS_REC, ""); e != nil {
		return fmt.Errorf("private mount: %w", e)
	}
	in := bufio.NewReader(os.Stdin)
	tok, e := in.ReadString('\n')
	if e != nil {
		return e
	}
	if tok == stockMode+"\n" {
		return runProduction(in)
	}
	secret, raw, _ := strings.Cut(strings.TrimSuffix(tok, "\n"), " ")
	var tuning thresholds
	if raw != "" && json.Unmarshal([]byte(raw), &tuning) != nil {
		return errors.New("параметры активации")
	}
	flags, e := tuning.flags()
	if e != nil {
		return e
	}
	if e = syscall.Mount("tmpfs", agentData, "tmpfs", syscall.MS_NOSUID|syscall.MS_NOEXEC|syscall.MS_NODEV, "size=8m,mode=0700"); e != nil {
		return fmt.Errorf("private tmpfs: %w", e)
	}
	b, e := json.Marshal(map[string]any{"env": "test2", "is_test_account": true, "account_id": "1", "secret": secret, "session": "as09a-qb1"})
	if e != nil {
		return e
	}
	if e = os.WriteFile(agentData+"/session.json", b, 0600); e != nil {
		return e
	}
	nss, e := os.ReadFile("/etc/nsswitch.conf")
	if e != nil {
		return e
	}
	lines := strings.Split(string(nss), "\n")
	found := false
	for i, l := range lines {
		if strings.HasPrefix(strings.TrimSpace(l), "hosts:") {
			lines[i] = "hosts: files"
			found = true
		}
	}
	if !found {
		return errors.New("неизвестный формат nsswitch.conf")
	}
	for path, data := range map[string]string{"/etc/hosts": "127.0.0.1 localhost\n127.0.0.1 " + localHost + "\n", "/etc/nsswitch.conf": strings.Join(lines, "\n")} {
		src := agentData + "/." + filepath.Base(path)
		if e = os.WriteFile(src, []byte(data), 0644); e != nil {
			return e
		}
		if e = syscall.Mount(src, path, "", syscall.MS_BIND, ""); e != nil {
			return fmt.Errorf("bind %s: %w", path, e)
		}
		if x, e := os.ReadFile(path); e != nil || string(x) != data {
			return fmt.Errorf("ошибка проверки %s", path)
		}
	}
	fmt.Println("OK")
	line, e := in.ReadString('\n')
	if e != nil || line != "start\n" {
		return nil
	}
	null, e := os.OpenFile("/dev/null", os.O_RDWR, 0)
	if e != nil {
		return e
	}
	for fd := 0; fd < 3; fd++ {
		if e = syscall.Dup3(int(null.Fd()), fd, 0); e != nil {
			return e
		}
	}
	return syscall.Exec(agentWrapper, append([]string{agentWrapper, "-logtostderr", "-watchdog", "/dev/watchdog", "-noupdate_on_startup"}, flags...), agentEnv)
}
