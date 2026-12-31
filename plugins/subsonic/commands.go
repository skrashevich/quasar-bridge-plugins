package main

import (
	"regexp"
	"strconv"
	"strings"
)

// Voice requests can arrive without context permission, or with a custom
// prefix. The method is always selected by Bridge, never by the song title.
var defaultPrefix = regexp.MustCompile(`(?i)^(?:(?:с[ау]б\s*соник|subsonic) (?:включи|поставь|найди|номер|play|search)|(?:включи|найди) (?:в |на )?(?:с[ау]б\s*сонике?|subsonic))(?: |$)`)

func (r request) query() string {
	if s := strings.TrimSpace(r.Args.Query); s != "" {
		return s
	}
	words := strings.Fields(r.Text)
	if n := len(strings.Fields(r.Context.Prefix)); n > 0 && n <= len(words) {
		words = words[n:]
		return strings.Trim(strings.Join(words, " "), " «»?!.,")
	}
	s := defaultPrefix.ReplaceAllString(strings.Join(words, " "), "")
	return strings.Trim(s, " «»?!.,")
}

func (r request) selection() int {
	if r.Text == "" {
		return r.Args.Number
	}
	q := strings.ToLower(r.query())
	switch q {
	case "один", "первый", "первую":
		return 1
	case "два", "второй", "вторую":
		return 2
	case "три", "третий", "третью":
		return 3
	case "четыре", "четвертый", "четвёртый":
		return 4
	case "пять", "пятый":
		return 5
	}
	n, _ := strconv.Atoi(q)
	return n
}

func (r request) searchTerms() (string, string) {
	if r.Method == "random" || r.Method == "starred" {
		return r.Method, ""
	}
	q := r.query()
	if r.Method == "play" {
		switch strings.ToLower(q) {
		case "избранное", "мои лайки":
			return "starred", ""
		case "случайную музыку", "вперемешку":
			return "random", ""
		}
	}
	first, rest, _ := strings.Cut(q, " ")
	rest = strings.Trim(rest, " «»")
	switch strings.ToLower(first) {
	case "альбом", "album":
		return "album", rest
	case "исполнителя", "исполнитель", "группу", "artist":
		return "artist", rest
	case "плейлист", "playlist":
		return "playlist", rest
	case "трек", "песню", "track":
		return "track", rest
	}
	return "", q
}

func (r request) control() string {
	if r.Method == "media" {
		return r.Args.Action
	}
	words := strings.Fields(strings.ToLower(strings.Trim(r.Text, " .!?,")))
	if len(words) == 0 {
		return ""
	}
	return map[string]string{
		"пауза": "pause", "продолжи": "resume", "стоп": "stop", "дальше": "next", "следующий": "next",
		"назад": "previous", "предыдущий": "previous", "сначала": "restart",
	}[words[len(words)-1]]
}
