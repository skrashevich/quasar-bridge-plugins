package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// VER0201 has one native countdown. Absolute alarms share the same slot.
// Save only the kind and deadline, never audio, tokens or personal text.
type alarmClock struct {
	change  sync.Mutex
	file    string
	current deadline // guarded by speaker.mu
}
type deadline struct {
	Kind string `json:"kind"`
	At   int64  `json:"at"`
}

func (c *alarmClock) load(dir string) {
	if dir == "" {
		return
	}
	c.file = filepath.Join(dir, "as09a-alarm.json")
	data, err := os.ReadFile(c.file)
	var a deadline
	if err == nil && json.Unmarshal(data, &a) == nil && (a.Kind == "timer" || a.Kind == "alarm") && a.At > time.Now().Unix() && a.At <= time.Now().Add(7*24*time.Hour).Unix() {
		c.current = a
	}
}
func (c *alarmClock) save(a deadline) error {
	if c.file == "" {
		return nil
	}
	buf, err := json.Marshal(a)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(c.file), ".alarm-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(buf)
	if e := f.Close(); err != nil {
		return err
	} else if e != nil {
		return e
	}
	return os.Rename(f.Name(), c.file)
}
func (d *speaker) restoreClock(c *websocket.Conn) {
	// Allow the client to finish its start event before restoring the timer.
	time.Sleep(800 * time.Millisecond)
	d.clock.change.Lock()
	defer d.clock.change.Unlock()
	d.mu.Lock()
	a, live := d.clock.current, d.peer == c
	d.mu.Unlock()
	if !live {
		return
	}
	if a.At > time.Now().Unix() {
		// A fresh start event or a pending UI action may be using the socket.
		for range 4 {
			d.mu.Lock()
			same := d.peer == c && a == d.clock.current
			d.mu.Unlock()
			if !same {
				return
			}
			if !errors.Is(d.arm(context.Background(), a), errBusy) {
				break
			}
			time.Sleep(250 * time.Millisecond)
		}
	}
	// Read back current state after the native queue has settled. A timer
	// callback can initially contain the state from before OnUpcomingTimerChanged.
	d.mu.Lock()
	idle := d.peer == c && (d.phase == "" || d.phase == "idle")
	d.mu.Unlock()
	if idle {
		_ = d.push(context.Background(), []command{callbackCommand("qb_state", "snapshot")}, false, nil)
	}
}
func (d *speaker) arm(ctx context.Context, a deadline) error {
	left := a.At - time.Now().Unix()
	if a.At != 0 && left <= 0 {
		return errArgs
	}
	return d.push(ctx, []command{{"type": "timer", "timestamp": a.At, "timestamp_delta": max(int64(0), left), "cancel": a.At == 0}}, true, nil)
}
func (d *speaker) schedule(ctx context.Context, method string, args arguments) error {
	d.clock.change.Lock()
	defer d.clock.change.Unlock()
	now := time.Now().Unix()
	var a deadline
	switch method {
	case "timer":
		if args.Seconds < 2 || args.Seconds > 86400 {
			return errArgs
		}
		a = deadline{method, now + int64(args.Seconds)}
	case "alarm":
		t, err := time.Parse(time.RFC3339, args.At)
		if err != nil || t.Unix() < now+2 || t.Unix() > now+7*86400 {
			return errArgs
		}
		a = deadline{method, t.Unix()}
	case "cancel-timer":
	default:
		return errArgs
	}
	d.mu.Lock()
	prev := d.clock.current
	d.mu.Unlock()
	if a.At != 0 && prev.At > now {
		return errors.New("Уже есть активный таймер или будильник. Сначала отмените его.")
	}
	if err := d.clock.save(a); err != nil {
		return errors.New("Не удалось сохранить время срабатывания.")
	}
	if err := d.arm(ctx, a); err != nil {
		if d.clock.save(prev) != nil {
			return errors.New("Проверьте состояние таймера и сохранённый срок.")
		}
		return err
	}
	d.mu.Lock()
	d.clock.current = a
	d.mu.Unlock()
	return nil
}
