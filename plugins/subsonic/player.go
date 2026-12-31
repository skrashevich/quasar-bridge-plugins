package main

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// Queue state is owned by the stdio loop. HTTP handlers only see the
// immutable copy of the current song registered with the relay.
type player struct {
	relay          *relay
	queue, results []song
	index          int
	state          string
	offset         int64
	since          time.Time
}

func (p *player) position() int64 {
	if len(p.queue) == 0 {
		return 0
	}
	ms := p.offset
	if p.state == "playing" {
		ms += time.Since(p.since).Milliseconds()
	}
	return min(max(0, ms), p.queue[p.index].duration()-1)
}

func names(songs []song, start int) []string {
	var list []string
	for i := start; i < min(start+5, len(songs)); i++ {
		list = append(list, fmt.Sprintf("%d. %s", i+1, songs[i].name()))
	}
	return list
}

func clock(ms int64) string { return fmt.Sprintf("%d:%02d", ms/60000, ms/1000%60) }

func (p *player) status() map[string]any {
	st := map[string]any{"state": "running", "connected": len(p.queue) > 0, "playback_state": p.state,
		"capabilities": []string{"pause", "resume", "previous", "next", "restart", "stop"}}
	if len(p.queue) > 0 {
		s := p.queue[p.index]
		st["track"] = s.name()
		st["position"] = fmt.Sprintf("%d из %d", p.index+1, len(p.queue))
		st["time"] = clock(p.position()) + " / " + clock(s.duration())
		if p.index+1 < len(p.queue) {
			st["up_next"] = p.queue[p.index+1].name()
		}
	}
	if len(p.results) > 0 {
		st["results"] = strings.Join(names(p.results, 0), " · ")
	}
	return st
}

func (p *player) stop() {
	p.relay.reset()
	p.queue = nil
	p.state = "stopped"
	p.index, p.offset = 0, 0
}

func (p *player) play(i int, offset int64) response {
	s := p.queue[i]
	audio, cover := p.relay.register(s)
	p.index, p.offset, p.since, p.state = i, offset, time.Now(), "playing"
	return response{Message: "Включаю " + s.name() + ".", Playback: &playback{
		URL: audio, Artwork: cover, Title: s.Title, Subtitle: s.Artist, Duration: s.duration(), Offset: offset,
	}}
}

func (p *player) handle(ctx context.Context, r request) response {
	if r.Player.Replaced {
		p.stop()
	}
	if r.Player.Offset != nil && len(p.queue) > 0 {
		p.offset, p.since = *r.Player.Offset, time.Now()
	}
	res := p.execute(ctx, r)
	res.Status = p.status()
	return res
}

func (p *player) execute(ctx context.Context, r request) response {
	c := p.relay.client
	r = r.namedPrefix(c.cfg)
	switch r.Method {
	case "status":
		return response{}
	case "playback.event":
		return p.event(r)
	case "check":
		data, err := c.call(ctx, "ping", nil)
		if err != nil {
			return response{Message: err.Error()}
		}
		return response{Message: "Соединение установлено. Subsonic API " + clean(data.Version) + "."}
	case "library":
		data, err := c.call(ctx, "getPlaylists", nil)
		if err != nil {
			return response{Message: err.Error()}
		}
		var titles []string
		for _, list := range data.Playlists {
			if title := clean(list.Name); title != "" {
				titles = append(titles, title)
			}
			if len(titles) == 10 {
				break
			}
		}
		if len(titles) == 0 {
			return response{Message: "В Subsonic нет плейлистов."}
		}
		return response{Message: "Плейлисты Subsonic. " + strings.Join(titles, ", ") + ".", Result: titles}
	case "what", "queue":
		if len(p.queue) == 0 {
			return response{Message: "Сейчас Subsonic ничего не воспроизводит."}
		}
		if r.Method == "what" {
			return response{Message: p.queue[p.index].name() + ". Subsonic."}
		}
		list := names(p.queue, p.index)
		return response{Message: "Очередь Subsonic. " + strings.Join(list, ". ") + ".", Result: list}
	}
	if r.Method != "find" && !r.Player.Available {
		return response{Message: "Для воспроизведения нужна одна подключённая колонка с поддержкой плеера."}
	}
	switch r.Method {
	case "play", "find", "starred", "random":
		limit := c.cfg.Limit
		if r.Method == "find" {
			p.results = nil
			limit = min(limit, 5)
		}
		kind, q := r.searchTerms(c.cfg.QuerySuffixes)
		songs, err := c.tracks(ctx, kind, q, limit)
		if err != nil {
			return response{Message: err.Error()}
		}
		if len(songs) == 0 {
			return response{Message: errEmpty.Error()}
		}
		if r.Method == "find" {
			p.results = songs
			list := names(songs, 0)
			return response{Message: "Нашёл в Subsonic. " + strings.Join(list, ". ") + ". Назовите номер трека.", Result: list}
		}
		p.queue = songs
		return p.play(0, 0)
	case "select":
		n := r.selection()
		if n < 1 || n > len(p.results) {
			return response{Message: "Сначала найдите треки и укажите номер из результатов."}
		}
		p.queue = p.results
		return p.play(n-1, 0)
	case "media", "control":
		return p.control(r)
	}
	return response{Message: "Неизвестная команда Subsonic."}
}

func (p *player) control(r request) response {
	if len(p.queue) == 0 {
		return response{Message: "Сейчас Subsonic ничего не воспроизводит."}
	}
	switch r.control() {
	case "stop":
		p.stop()
		return response{Message: "Остановлено.", Playback: &playback{Command: "stop"}}
	case "pause":
		if p.state == "paused" {
			return response{Message: "Уже на паузе."}
		}
		p.offset, p.state = p.position(), "paused"
		return response{Message: "На паузе.", Playback: &playback{Command: "pause"}}
	case "resume":
		if p.state != "paused" {
			return response{Message: "Воспроизведение уже идёт."}
		}
		if r.Player.CanResume {
			p.offset, p.since, p.state = p.position(), time.Now(), "playing"
			return response{Message: "Продолжаю.", Playback: &playback{Command: "resume"}}
		}
		return p.play(p.index, p.position())
	case "restart":
		return p.play(p.index, 0)
	case "next":
		if p.index+1 < len(p.queue) {
			return p.play(p.index+1, 0)
		}
		return response{Message: "Это последний трек очереди."}
	case "previous":
		if p.index > 0 {
			return p.play(p.index-1, 0)
		}
		return response{Message: "Это первый трек очереди."}
	}
	return response{Message: "Уточните команду плеера Subsonic."}
}

func (p *player) event(r request) response {
	if p.state != "playing" || !r.Player.Available || r.Player.Replaced {
		return response{}
	}
	switch r.Event {
	case "started":
		p.since = time.Now()
		return response{}
	case "stopped":
		// Some players report EOF as stopped. Wall time alone is not proof.
		end := p.queue[p.index].duration()
		if r.Player.Offset == nil || *r.Player.Offset < end-min(1000, end/10) || *r.Player.Offset > end+1000 {
			p.stop()
			return response{}
		}
	case "finished", "failed":
	default:
		return response{}
	}
	if p.index+1 < len(p.queue) {
		return p.play(p.index+1, 0)
	}
	p.stop()
	return response{}
}
