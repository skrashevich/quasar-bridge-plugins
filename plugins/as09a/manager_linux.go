package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	guardArg = "--as09a-guard"
	localArg = "--as09a-client"
)

func init() {
	manageClient = runManager
	if len(os.Args) != 2 || (os.Args[1] != guardArg && os.Args[1] != localArg) {
		return
	}
	// Private pipe protocol, no standalone commands or config passed in argv.
	me, err := os.Stat("/proc/self/exe")
	parent, e := os.Stat(fmt.Sprintf("/proc/%d/exe", os.Getppid()))
	if err != nil || e != nil || !os.SameFile(me, parent) || os.Geteuid() != 0 || runtime.GOARCH != "arm64" {
		os.Exit(1)
	}
	if os.Args[1] == localArg {
		if isolatedAgent() != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	if err = guard(); err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	os.Exit(0)
}

func runManager(ctx context.Context, key string, online *atomic.Int32, route *routeState) error {
	if os.Geteuid() != 0 || runtime.GOARCH != "arm64" {
		return errors.New("Нужны Linux ARM64 и права root на AS09A.")
	}
	route.set("Ожидание штатного клиента")
	cmd := exec.Command("/proc/self/exe", guardArg)
	cmd.Env = agentEnv
	cmd.Dir = "/"
	// Bridge can SIGKILL its entire service group. This copy of the same
	// plugin lives only until the control pipe closes and rollback completes.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	control, e := cmd.StdinPipe()
	if e != nil {
		return e
	}
	defer control.Close()
	out, e := cmd.StdoutPipe()
	if e != nil {
		return e
	}
	if e = cmd.Start(); e != nil {
		return e
	}
	defer cmd.Wait()
	if _, e = fmt.Fprintln(control, key); e != nil {
		control.Close()
		return e
	}
	lines := make(chan string, 4)
	go func() {
		defer close(lines)
		s := bufio.NewScanner(out)
		for s.Scan() {
			lines <- s.Text()
		}
	}()
	poll := time.NewTicker(250 * time.Millisecond)
	defer poll.Stop()
	connected := false
	var timer <-chan time.Time
	stopped := ctx.Done()
	var reason error
	for {
		select {
		case <-stopped:
			control.Close()
			stopped = nil
			timer = nil
		case line, ok := <-lines:
			if !ok {
				if reason != nil {
					return reason
				}
				if ctx.Err() == nil {
					return errors.New("Завершилось управление клиентом. Проверьте штатную Марусю.")
				}
				return nil
			}
			switch line {
			case "switching":
				route.set("Подключение voice-agent")
				if stopped != nil {
					timer = time.After(20 * time.Second)
				}
			case "stock":
				route.set("Штатная Маруся")
			default:
				reason = errors.New(line)
			}
		case <-timer:
			reason = errors.New("Нет /connect от Xiaomi. Возврат к штатному запуску.")
			control.Close()
			stopped = nil
			timer = nil
		case <-poll.C:
			if stopped == nil {
				continue
			}
			if online.Load() > 0 && !connected {
				timer = nil
				connected = true
				if key == stockMode {
					route.set("Bridge · Маруся prod · WebSocket подключён")
				} else {
					route.set("Quasar Bridge · Xiaomi подключена")
				}
			} else if online.Load() == 0 && connected {
				connected = false
				route.set("Ожидание повторного подключения")
				timer = time.After(20 * time.Second)
			}
		}
	}
}

// Only the guard signals the stock PID. It never forgets ownership on EOF,
// including during startup or a hard kill of the stdio process.
func guard() error {
	runtime.LockOSThread() // Linux Pdeathsig is tied to the creating thread.
	defer runtime.UnlockOSThread()
	signal.Ignore(syscall.SIGPIPE)
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGHUP, os.Interrupt)
	defer cancel()
	input := bufio.NewReader(os.Stdin)
	key, e := input.ReadString('\n')
	if e != nil || (key != stockMode+"\n" && len(key) < 25) {
		return errors.New("Нет локальной сессии.")
	}
	go func() { io.Copy(io.Discard, input); cancel() }()
	f, e := os.Open(initScript)
	if e != nil {
		return e
	}
	defer f.Close()
	// Serialize with a previous generation still bringing the stock agent back.
	for i := 0; ; i++ {
		e = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if e == nil {
			break
		}
		if e != syscall.EWOULDBLOCK || i >= 60 {
			return errors.New("Другая сессия Xiaomi ещё активна.")
		}
		if !pause(ctx, 200*time.Millisecond) {
			return nil
		}
	}
	old, e := waitStock(ctx, 90*time.Second)
	if e != nil || ctx.Err() != nil {
		return e
	}
	if e = checkFiles(); e != nil {
		return e
	}
	return switchAgent(ctx, old, key)
}
func pause(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

func waitStock(ctx context.Context, maxWait time.Duration) (int, error) {
	deadline := time.Now().Add(maxWait)
	for time.Now().Before(deadline) {
		pid, e := current()
		if e != nil {
			return 0, e
		}
		if pid != 0 {
			if !sameMount(pid) {
				return 0, errors.New("Клиент уже запущен в отдельном окружении.")
			}
			if !pause(ctx, 600*time.Millisecond) {
				return 0, ctx.Err()
			}
			if n, e := current(); e == nil && pid == n && sameMount(n) {
				return n, nil
			}
		}
		if !pause(ctx, 200*time.Millisecond) {
			return 0, ctx.Err()
		}
	}
	return 0, errors.New("Не дождались запуска штатного voice-agent.")
}

func switchAgent(ctx context.Context, old int, key string) (err error) {
	// Prepare the isolated mount tree before touching a running speaker.
	data, e := os.Stat(agentData)
	if e != nil {
		return e
	}
	cmd := exec.Command("/proc/self/exe", localArg)
	cmd.Dir = "/"
	cmd.Env = agentEnv
	cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: syscall.CLONE_NEWNS, Pdeathsig: syscall.SIGTERM}
	input, e := cmd.StdinPipe()
	if e != nil {
		return e
	}
	defer input.Close()
	out, e := cmd.StdoutPipe()
	if e != nil {
		return e
	}
	if e = cmd.Start(); e != nil {
		return fmt.Errorf("Нет отдельного пространства монтирования: %w", e)
	}
	switched := false
	exited := make(chan struct{})
	go func() { cmd.Wait(); close(exited) }()
	defer func() {
		input.Close()
		cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-exited:
		case <-time.After(3 * time.Second):
			cmd.Process.Kill()
			<-exited
		}
		if switched {
			if e := restoreStock(); e != nil {
				err = fmt.Errorf("Проверьте запуск Маруси: %w", e)
			} else {
				fmt.Println("stock")
			}
		}
	}()
	if _, e = io.WriteString(input, key); e != nil {
		return e
	}
	if pipe, ok := out.(*os.File); ok {
		pipe.SetReadDeadline(time.Now().Add(4 * time.Second))
	}
	if line, e := bufio.NewReader(out).ReadString('\n'); e != nil || line != "OK\n" {
		return errors.New("Не удалось изолировать локальную сессию.")
	}
	after, e := os.Stat(agentData)
	if e != nil || !os.SameFile(data, after) || sameMount(cmd.Process.Pid) {
		return errors.New("Изоляция данных не подтверждена.")
	}
	proc, e := os.FindProcess(old)
	if e != nil {
		return e
	}
	defer proc.Release()
	if n, e := current(); e != nil || n != old || !sameMount(n) {
		return errors.New("Изменился штатный процесс.")
	}
	select {
	case <-ctx.Done():
		return nil
	case <-exited:
		return errors.New("Окружение клиента недоступно.")
	default:
	}
	if e = proc.Signal(syscall.SIGTERM); e != nil {
		return e
	}
	switched = true
	for i := 0; ; i++ {
		n, e := current()
		if e != nil {
			return e
		}
		if n == 0 {
			break
		}
		if n != old || i >= 50 {
			return errors.New("Штатный процесс не освободился.")
		}
		time.Sleep(100 * time.Millisecond)
	}
	if ctx.Err() != nil {
		return nil
	}
	fmt.Println("switching")
	if _, e = fmt.Fprintln(input, "start"); e != nil {
		return e
	}
	input.Close()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-exited:
			return errors.New("Клиент Xiaomi завершился. Проверьте штатный запуск.")
		case <-ticker.C:
			if n, e := current(); e != nil || n != cmd.Process.Pid {
				return errors.New("Обнаружена смена процесса Xiaomi.")
			}
		}
	}
}

func restoreStock() error {
	n, e := current()
	if e != nil {
		return e
	}
	if n == 0 {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, initScript, "start")
		cmd.Env = agentEnv
		cmd.Dir = "/"
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if e = cmd.Run(); e != nil {
			return e
		}
	}
	_, e = waitStock(context.Background(), 4*time.Second)
	return e
}
