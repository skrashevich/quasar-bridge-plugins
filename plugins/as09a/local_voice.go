package main

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"
)

// Local commands are opt-in, after Bridge routing and the native grant.
// Match a complete utterance only. Don't infer actions from a substring.
func localIntent(text, offset string, now time.Time) (string, arguments) {
	text = strings.Trim(strings.ToLower(text), " .!,")
	text = strings.TrimPrefix(text, "маруся ")
	switch text {
	case "отмени таймер", "выключи таймер", "отмени будильник", "выключи будильник":
		return "cancel-timer", arguments{}
	case "пауза", "поставь на паузу":
		return "media", arguments{Action: "pause"}
	case "продолжи воспроизведение", "продолжи музыку":
		return "media", arguments{Action: "resume"}
	case "останови музыку", "выключи музыку":
		return "media", arguments{Action: "stop"}
	case "следующий трек":
		return "media", arguments{Action: "next"}
	case "предыдущий трек":
		return "media", arguments{Action: "previous"}
	}
	for _, prefix := range []string{"поставь ", "установи ", "заведи ", "включи "} {
		if strings.HasPrefix(text, prefix) {
			text = strings.TrimPrefix(text, prefix)
			break
		}
	}
	if raw, ok := strings.CutPrefix(text, "таймер на "); ok {
		f := strings.Fields(raw)
		if len(f) == 1 {
			f = []string{"1", f[0]}
		}
		if len(f) == 2 {
			n := number(f[0])
			if n == 0 {
				return "", arguments{}
			}
			switch f[1] {
			case "секунду", "секунды", "секунд":
				return "timer", arguments{Seconds: n}
			case "минуту", "минуты", "минут":
				return "timer", arguments{Seconds: n * 60}
			case "час", "часа", "часов":
				return "timer", arguments{Seconds: n * 3600}
			}
		}
	}
	if raw, ok := strings.CutPrefix(text, "будильник на "); ok && offset != "" {
		z, err := time.Parse("-07:00", offset)
		if err != nil {
			return "", arguments{}
		}
		now = now.In(z.Location())
		t, err := time.Parse("15:04", raw)
		if err != nil {
			f := strings.Fields(raw)
			if len(f) != 2 || f[1] != "утра" && f[1] != "вечера" {
				return "", arguments{}
			}
			h := number(f[0])
			if h < 1 || h > 11 {
				return "", arguments{}
			}
			if f[1] == "вечера" {
				h += 12
			}
			t = time.Date(2000, 1, 1, h, 0, 0, 0, time.UTC)
		}
		at := time.Date(now.Year(), now.Month(), now.Day(), t.Hour(), t.Minute(), 0, 0, now.Location())
		if !at.After(now) {
			at = at.AddDate(0, 0, 1)
		}
		return "alarm", arguments{At: at.Format(time.RFC3339)}
	}
	return "", arguments{}
}
func number(word string) int {
	if i, err := strconv.Atoi(word); err == nil && i > 0 && i <= 86400 {
		return i
	}
	return map[string]int{"одну": 1, "один": 1, "две": 2, "два": 2, "три": 3, "четыре": 4, "пять": 5, "шесть": 6, "семь": 7, "восемь": 8, "девять": 9, "десять": 10, "одиннадцать": 11, "двенадцать": 12, "пятнадцать": 15, "двадцать": 20, "тридцать": 30, "сорок": 40, "пятьдесят": 50}[word]
}
func (s *phrases) localVoice(ctx context.Context, text string) *nativeReply {
	method, args := localIntent(text, s.offset, time.Now())
	reply := &nativeReply{commands: []command{}, controls: []command{}, heard: text, skill: "as09a", status: "refused"}
	if method == "" || ctx.Err() != nil {
		return reply
	}
	var err error
	if method == "media" {
		err = s.device.push(ctx, []command{mediaCommand(args)}, true, nil)
	} else {
		err = s.device.schedule(ctx, method, args)
	}
	switch {
	case err == nil:
		reply.status = "handled"
		reply.commands = []command{animation("speaking")}
	case errors.Is(err, errUnconfirmed):
		reply.status = "unknown"
	case errors.Is(err, errOffline):
		reply.status = "unavailable"
	default:
		reply.commands = []command{animation("error")}
	}
	return reply
}
