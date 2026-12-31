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

// The panel can disable context sharing. Keep voice searches and selection
// usable in this mode without rewriting the explicit query supplied by Bridge.
func (r request) namedPrefix(c config) request {
	if r.Context.Prefix != "" || r.Text == "" || r.Args.Query != "" {
		return r
	}
	text := strings.Join(strings.Fields(r.Text), " ")
	for raw := range strings.SplitSeq(c.ServiceName+","+c.ServiceAliases, ",") {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		for _, prefix := range []string{name + " включи", name + " поставь", name + " найди", name + " номер", name + " play", name + " search", "включи " + name, "включи в " + name + "е", "включи на " + name + "е", "найди в " + name + "е"} {
			if strings.HasPrefix(strings.ToLower(text)+" ", strings.ToLower(prefix)+" ") {
				r.Context.Prefix = prefix
				return r
			}
		}
	}
	return r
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

// For a provider at the end of the phrase, Bridge passes the leading
// verb and noun in context.prefix. Require the complete service suffix
// before sending any title from such a generic binding to the server.
func (r request) musicQuery(suffixes string) string {
	q := r.query()
	if r.Args.Query != "" || r.Text == "" || strings.TrimSpace(suffixes) == "" {
		return q
	}
	prefix := strings.ToLower(strings.Join(strings.Fields(r.Context.Prefix), " "))
	prefix = strings.TrimPrefix(strings.TrimPrefix(prefix, "алиса, "), "алиса ")
	switch prefix {
	case "включи песню", "включи трек", "поставь песню", "поставь трек", "найди песню", "найди трек":
		words := strings.Fields(q)
		for raw := range strings.SplitSeq(suffixes, ",") {
			suffix := strings.Fields(raw)
			n := len(words) - len(suffix)
			if len(suffix) > 0 && n >= 0 && strings.EqualFold(strings.Join(words[n:], " "), strings.Join(suffix, " ")) {
				return strings.Trim(strings.Join(words[:n], " "), " «».,")
			}
		}
		return ""
	}
	return q
}

func (r request) searchTerms(suffixes string) (string, string) {
	if r.Method == "random" || r.Method == "starred" {
		return r.Method, ""
	}
	q := r.musicQuery(suffixes)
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
