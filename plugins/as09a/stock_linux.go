package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// Only this child's getaddrinfo() resolves the production host to the local
// TCP bridge. All other names, system DNS, CA bundle and account remain intact.
func runProduction(in *bufio.Reader) error {
	if err := checkTrustDir(trustDir); err != nil {
		return err
	}
	hosts, e := os.ReadFile("/etc/hosts")
	if e != nil {
		return e
	}
	for _, line := range strings.Split(string(hosts), "\n") {
		row, _, _ := strings.Cut(line, "#")
		for _, name := range strings.Fields(row) {
			if strings.EqualFold(strings.TrimSuffix(name, "."), productionHost) {
				return errors.New("host already mapped")
			}
		}
	}
	nss, e := os.ReadFile("/etc/nsswitch.conf")
	if e != nil {
		return e
	}
	localFirst := false
	for _, row := range strings.Split(string(nss), "\n") {
		f := strings.Fields(row)
		if len(f) >= 2 && f[0] == "hosts:" && f[1] == "files" {
			localFirst = true
		}
	}
	if !localFirst {
		return errors.New("hosts must be local-first")
	}
	tmp, e := os.CreateTemp("/tmp", ".as09a-hosts-")
	if e != nil {
		return e
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	if _, e = fmt.Fprintf(tmp, "127.0.0.1 %s\n%s\n", productionHost, hosts); e != nil {
		return e
	}
	if e = syscall.Mount(tmp.Name(), "/etc/hosts", "", syscall.MS_BIND, ""); e != nil {
		return e
	}
	if e = os.Remove(tmp.Name()); e != nil {
		return e
	}
	tmp.Close()
	fmt.Println("OK")
	line, e := in.ReadString('\n')
	if e != nil || line != "start\n" {
		return errors.New("cancelled")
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
	return syscall.Exec(agentWrapper, []string{agentWrapper, "-logtostderr", "-watchdog", "/dev/watchdog", "-capath=" + agentCA}, agentEnv)
}

func init() {
	loadIdentity = productionIdentity
	firmwarePeer = ownsConnection
	hardwareSerial = readSerial
}

// S23hostname.sh uses devinfo --serial on AS09A. Accept a single literal
// assignment, never evaluate shell output or derive an ID from the hostname.
func readSerial(ctx context.Context) string {
	const path = "/usr/bin/devinfo"
	if checkFirmwareProgram(path, "f975778c3ceabab88f536792acf599733186dd791e4657c710debf6ad288c623") != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--serial")
	cmd.Env = agentEnv
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return parseSerial(string(out))
}

func parseSerial(line string) string {
	s, ok := strings.CutPrefix(strings.TrimSpace(line), "SERIAL=")
	if !ok {
		return ""
	}
	if len(s) >= 2 && (s[0] == '"' || s[0] == '\'') && s[0] == s[len(s)-1] {
		s = s[1 : len(s)-1]
	}
	if len(s) > 128 || strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_.:/") != "" {
		return ""
	}
	return s
}

func checkTrustDir(dir string) error {
	for _, path := range []string{dir, dir + "/agent-ca.pem", dir + "/server.pem", dir + "/server.key"} {
		st, e := os.Lstat(path)
		switch {
		case errors.Is(e, os.ErrNotExist):
			return fmt.Errorf("TLS не настроен. Отсутствует %s. Штатный клиент сохранён.", path)
		case e != nil:
			return fmt.Errorf("Не удалось проверить %s для TLS.", path)
		case path == dir && !st.IsDir(), path != dir && !st.Mode().IsRegular():
			return fmt.Errorf("Недопустимый тип файла TLS %s.", path)
		case st.Sys().(*syscall.Stat_t).Uid != 0 || st.Mode().Perm()&0022 != 0:
			return fmt.Errorf("Для %s нужен владелец root без прав записи для группы и остальных.", path)
		case path == dir+"/server.key" && st.Mode().Perm()&0077 != 0:
			return errors.New("Доступ к server.key должен быть только у root.")
		case path != dir && (st.Size() == 0 || st.Size() > 2<<20):
			return fmt.Errorf("Файл TLS %s пуст или превышает 2 МиБ.", path)
		}
	}
	return nil
}

func productionIdentity() (tls.Certificate, error) {
	if e := checkTrustDir(trustDir); e != nil {
		return tls.Certificate{}, e
	}
	ca, e := os.ReadFile(agentCA)
	if e != nil {
		return tls.Certificate{}, e
	}
	base, e := os.ReadFile(factoryCA)
	if e != nil || len(bytes.TrimSpace(base)) == 0 || !bytes.Contains(ca, bytes.TrimSpace(base)) {
		return tls.Certificate{}, errors.New("Набор CA клиента должен сохранять штатные CA прошивки.")
	}
	chain, e := os.ReadFile(trustDir + "/server.pem")
	if e != nil {
		return tls.Certificate{}, e
	}
	key, e := os.ReadFile(trustDir + "/server.key")
	if e != nil {
		return tls.Certificate{}, e
	}
	defer clear(key)
	return serverIdentity(chain, key, ca, productionHost)
}

// Loopback alone is not authentication. Bind each new TLS connection to
// the one managed firmware process, before permitting any platform input.
func ownsConnection(peer net.Addr) bool {
	addr, ok := peer.(*net.TCPAddr)
	if !ok || !addr.IP.IsLoopback() {
		return false
	}
	pid, err := current()
	if err != nil || pid == 0 || sameMount(pid) {
		return false
	}
	dir := fmt.Sprintf("/proc/%d/fd", pid)
	entries, e := os.ReadDir(dir)
	if e != nil {
		return false
	}
	sockets := make(map[string]bool)
	for _, entry := range entries {
		t, _ := os.Readlink(dir + "/" + entry.Name())
		if strings.HasPrefix(t, "socket:[") {
			sockets[t] = true
		}
	}
	for _, item := range []struct{ file, ip string }{{"tcp", "0100007F"}, {"tcp6", "0000000000000000FFFF00000100007F"}} {
		f, e := os.Open("/proc/net/" + item.file)
		if e != nil {
			continue
		}
		match := hasSocket(f, fmt.Sprintf("%s:%04X", item.ip, addr.Port), item.ip+":01BB", sockets)
		f.Close()
		if match {
			return true
		}
	}
	return false
}
func hasSocket(f io.Reader, src, dst string, sockets map[string]bool) bool {
	s := bufio.NewScanner(f)
	for s.Scan() {
		fields := strings.Fields(s.Text())
		if len(fields) > 9 && fields[1] == src && fields[2] == dst && fields[3] == "01" && sockets["socket:["+fields[9]+"]"] {
			return true
		}
	}
	return false
}
