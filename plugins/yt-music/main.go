// Adapted from Artem-Babich/quasar-bridge, internal/ytmusic/player.go
// (Apache-2.0, see NOTICE). One service instance talks to the local player.
package main

import (
	"context"
	"errors"
	"os"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

func main() {
	if err := serve(os.Stdin, os.Stdout); err != nil {
		os.Exit(1)
	}
}

func (p *panel) execute(action, text, query string) (string, error) {
	p.last = state{}
	timeout := 8 * time.Second
	cmd := command{Action: action}
	switch action {
	case "play":
		cmd.Query = strings.TrimSpace(query)
		if cmd.Query == "" {
			cmd.Query = searchText(text)
		}
		if cmd.Query == "" {
			return "Скажите «Ютуб включи» и название.", nil
		}
		if utf8.RuneCountInString(cmd.Query) > 500 {
			return "Сократите запрос до 500 символов.", nil
		}
		timeout = 40 * time.Second
	case "likes":
		cmd = command{Action: "play", Query: "мои лайки"}
		timeout = 40 * time.Second
	case "recommendations":
		timeout = 40 * time.Second
	case "restart":
		// The panel uses seek with no position to return to the beginning.
		cmd.Action = "seek"
	case "queue", "what", "pause", "stop", "next", "previous", "resume":
	default:
		return "", errors.New("unknown action")
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	switch action {
	case "queue", "what", "next", "previous", "resume", "restart":
		s, err := p.current(ctx)
		if err != nil {
			return failureText(err), nil
		}
		if action == "queue" {
			return queueText(s), nil
		}
		if action == "resume" {
			if len(s.Queue) == 0 {
				return "Нечего продолжать.", nil
			}
		} else if !s.active() {
			return "Сейчас ничего не играет.", nil
		}
		if action == "what" {
			name := s.trackName()
			if name == "" {
				return "Название неизвестно.", nil
			}
			if s.Status == "paused" {
				return "На паузе — " + name + ".", nil
			}
			return "Сейчас играет " + name + ".", nil
		}
	}
	s, err := p.send(ctx, cmd)
	if err != nil {
		return failureText(err), nil
	}
	if cmd.Action == "play" || cmd.Action == "recommendations" {
		if name := s.trackName(); name != "" {
			return "Включаю " + name + ".", nil
		}
		return "Включаю.", nil
	}
	return "Хорошо.", nil
}

// Bridge supplies the title for a named suffix. A custom prefix may also
// arrive without context if the user chose not to share it.
func (p *panel) spokenQuery(req request) string {
	q := strings.TrimSpace(req.Args.Query)
	if q == "" {
		words := strings.Fields(req.Text)
		if n := len(strings.Fields(req.Context.Prefix)); n > 0 && n <= len(words) {
			q = strings.Trim(strings.Join(words[n:], " "), " «»?!")
		} else {
			q = searchWithNames(words, p.voiceNames)
		}
	}
	if first, rest, ok := strings.Cut(q, " "); ok && (strings.EqualFold(first, "песню") || strings.EqualFold(first, "трек")) {
		return strings.Trim(rest, " «»?!")
	}
	return q
}

func searchText(text string) string {
	return searchWithNames(strings.Fields(text), "ютуб,youtube")
}

func searchWithNames(words []string, names string) string {
	for name := range strings.SplitSeq(names, ",") {
		fields := strings.Fields(name)
		n := len(fields)
		if n == 0 || len(words) < n+2 || !strings.EqualFold(strings.TrimSuffix(strings.Join(words[:n], " "), ","), strings.Join(fields, " ")) {
			continue
		}
		if strings.EqualFold(words[n], "включи") || strings.EqualFold(words[n], "поставь") {
			return strings.Trim(strings.Join(words[n+1:], " "), " «»?!")
		}
	}
	return ""
}

func (s state) trackName() string {
	t, ok := s.current()
	if !ok || strings.TrimSpace(t.Title) == "" {
		return ""
	}
	name := t.Title
	if t.Artists != "" {
		name = t.Artists + " — " + name
	}
	if utf8.RuneCountInString(name) > 300 || strings.ContainsFunc(name, unicode.IsControl) {
		return ""
	}
	return strings.TrimSpace(name)
}

func failureText(err error) string {
	const unavailable = "Плеер YouTube на устройстве с Bridge не отвечает."
	refused, ok := errors.AsType[*panelError](err)
	if !ok {
		return unavailable
	}
	message := strings.ToLower(refused.message)
	switch {
	case refused.status == 429 || strings.Contains(message, "(429)") || strings.Contains(message, "ограничил"):
		return "YouTube временно ограничил запросы. Попробуйте позже."
	case strings.Contains(message, "не найден"):
		return "Такую музыку на YouTube найти не удалось."
	case strings.Contains(message, "край очереди"):
		return "Достигнут край очереди."
	case strings.Contains(message, "подключи youtube") || strings.Contains(message, "вход в youtube"):
		return "Войдите в YouTube через панель плеера."
	case refused.status >= 500:
		return unavailable
	}
	return "Плеер YouTube отклонил команду."
}
