// Subsonic is a standalone Quasar Bridge stdio media service.
package main

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"time"
)

type request struct {
	Method string `json:"method"`
	Config config `json:"config"`
	Text   string `json:"text"`
	Event  string `json:"event"`
	Args   struct {
		Query  string `json:"query"`
		Number int    `json:"number"`
		Action string `json:"action"`
	} `json:"args"`
	Player struct {
		Available bool   `json:"available"`
		CanResume bool   `json:"can_resume"`
		Replaced  bool   `json:"replaced"`
		Offset    *int64 `json:"offset_ms"`
	} `json:"player"`
	Context struct {
		Prefix string `json:"prefix"`
	} `json:"context"`
}

type response struct {
	Status   map[string]any `json:"status"`
	Message  string         `json:"message,omitempty"`
	Error    string         `json:"error,omitempty"`
	Result   []string       `json:"result,omitempty"`
	Playback *playback      `json:"playback,omitzero"`
}

type playback struct {
	Command  string `json:"command,omitempty"`
	URL      string `json:"url,omitempty"`
	Artwork  string `json:"artwork_url,omitempty"`
	Title    string `json:"title,omitempty"`
	Subtitle string `json:"subtitle,omitempty"`
	Duration int64  `json:"duration_ms,omitzero"`
	Offset   int64  `json:"offset_ms,omitzero"`
}

func main() {
	if serve(os.Stdin, os.Stdout) != nil {
		os.Exit(1)
	}
}

func start(cfg config) (*player, func(), error) {
	c, err := newClient(cfg)
	if err != nil {
		return nil, nil, err
	}
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, nil, errors.New("Не удалось открыть локальный порт Subsonic.")
	}
	r := &relay{client: c, base: "http://" + l.Addr().String()}
	srv := &http.Server{Handler: r, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10}
	go srv.Serve(l)
	return &player{relay: r, state: "stopped"}, func() {
		r.reset()
		srv.Close()
		c.http.CloseIdleConnections()
	}, nil
}

func serve(in io.Reader, out io.Writer) error {
	var p *player
	sc := bufio.NewScanner(in)
	for sc.Scan() {
		req := request{Config: config{Limit: 25}}
		if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
			return err
		}
		res := response{Status: map[string]any{"state": "stopped"}}
		switch req.Method {
		case "start":
			if p == nil {
				next, closePlayer, err := start(req.Config)
				if err != nil {
					res.Error = err.Error()
					break
				}
				defer closePlayer()
				p = next
			}
			res.Status = p.status()
			res.Message = "Служба Subsonic запущена."
		case "stop":
			res.Message = "Служба Subsonic остановлена."
		default:
			if p == nil {
				return errors.New("start required")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			res = p.handle(ctx, req)
			cancel()
		}
		raw, err := json.Marshal(res)
		if err != nil {
			return err
		}
		if _, err = out.Write(append(raw, '\n')); err != nil {
			return err
		}
		if res.Status["state"] == "stopped" {
			return nil
		}
	}
	return sc.Err()
}
