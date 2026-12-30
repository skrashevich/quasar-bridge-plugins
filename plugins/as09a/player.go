package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	v1 "github.com/skrashevich/quasar-bridge/pkg/platform/v1"
)

// The session goroutine owns all changes of focus. Playback has its own
// lifetime, independent of recognition, TTS delivery and the Xiaomi session.
type mediaPlayer struct {
	decoder, sink string
	current       *mediaStream
	events        chan mediaEvent
}
type mediaStream struct {
	id       string
	media    v1.Media
	ctx      context.Context
	cancel   context.CancelFunc
	paused   atomic.Bool
	position atomic.Int64
}
type mediaEvent struct {
	stream   *mediaStream
	status   string
	position int64
}

func newMediaPlayer() *mediaPlayer {
	root := os.Getenv("QUASAR_PLUGIN_ROOT")
	if !filepath.IsAbs(root) {
		return nil
	}
	p := &mediaPlayer{decoder: filepath.Join(root, "bin", "ffmpeg"), sink: "/usr/bin/pacat", events: make(chan mediaEvent, 16)}
	for _, path := range []string{p.decoder, p.sink} {
		if fi, err := os.Stat(path); err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm()&0111 == 0 {
			return nil
		}
	}
	return p
}

func (p *mediaPlayer) close() {
	if p != nil && p.current != nil {
		p.current.cancel()
		p.current = nil
	}
}

// Only opaque URLs minted by local media relays are accepted. No proxy,
// arbitrary port on the LAN, filesystem protocol or HTTP redirect.
var mediaPath = regexp.MustCompile(`^/(audio|soundcloud)/[a-zA-Z0-9_-]{16,128}(\.m3u8)?$`)

func mediaSource(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Hostname() != "127.0.0.1" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawPath != "" || !mediaPath.MatchString(u.Path) {
		return false
	}
	port, err := strconv.Atoi(u.Port())
	return err == nil && port >= 1024 && port <= 65535 && u.Host == "127.0.0.1:"+strconv.Itoa(port)
}
func validMedia(m *v1.Media) bool {
	if m == nil || !mediaSource(m.URL) || m.OffsetMS < 0 || m.DurationMS < 0 || m.DurationMS > 86400000 || m.OffsetMS > 0 && (m.Live || m.OffsetMS >= m.DurationMS) {
		return false
	}
	if f := m.Format; f != nil {
		return f.Codec == "pcm_s16le" && (f.Channels == 1 || f.Channels == 2) && (f.Rate == 16000 || f.Rate == 44100 || f.Rate == 48000) && m.OffsetMS == 0 && !strings.HasSuffix(m.URL, ".m3u8")
	}
	return true
}

func (p *mediaPlayer) command(a *v1.Params) (bool, string) {
	if p == nil || a == nil || a.TurnID != "" || a.OutputID == "" || len(a.OutputID) > 128 {
		return false, ""
	}
	c := p.current
	if a.Mode != "play" && (c == nil || c.id != a.OutputID) {
		return false, ""
	}
	var m v1.Media
	switch a.Mode {
	case "play":
		if !validMedia(a.Media) || c != nil && c.id == a.OutputID {
			return false, ""
		}
		m = *a.Media
	case "seek":
		if a.Media == nil || c.media.Live || c.media.Format != nil {
			return false, ""
		}
		m = c.media
		m.OffsetMS = a.Media.OffsetMS
		if !validMedia(&m) {
			return false, ""
		}
	case "pause":
		c.paused.Store(true)
		return true, "paused"
	case "resume":
		c.paused.Store(false)
		return true, "resumed"
	case "stop":
		p.close()
		return true, "stopped"
	default:
		return false, ""
	}
	p.close()
	ctx, cancel := context.WithCancel(context.Background())
	s := &mediaStream{id: a.OutputID, media: m, ctx: ctx, cancel: cancel}
	p.current = s
	s.position.Store(m.OffsetMS)
	go func() {
		status := "finished"
		if p.play(s) != nil {
			status = "failed"
		}
		p.event(s, status)
	}()
	return true, ""
}

func (p *mediaPlayer) event(s *mediaStream, status string) {
	select {
	case p.events <- mediaEvent{s, status, s.position.Load()}:
	case <-s.ctx.Done():
	}
}

func (p *mediaPlayer) play(s *mediaStream) error {
	ctx, cancel := context.WithCancel(s.ctx)
	defer cancel()
	f := s.media.Format
	rate, channels := 44100, 2
	if f != nil {
		rate, channels = f.Rate, f.Channels
	}
	input, writer := io.Pipe()
	defer input.Close()
	go func() { _ = writer.CloseWithError(streamMedia(ctx, s.media.URL, writer)) }()
	var reader io.Reader = input
	var decoder *exec.Cmd
	if f == nil {
		args := []string{"-nostdin", "-v", "error", "-protocol_whitelist", "pipe", "-probesize", "65536", "-analyzeduration", "250000", "-i", "pipe:0", "-vn"}
		if s.media.OffsetMS > 0 {
			args = append(args, "-ss", strconv.FormatFloat(float64(s.media.OffsetMS)/1000, 'f', 3, 64))
		}
		args = append(args, "-ar", strconv.Itoa(rate), "-ac", strconv.Itoa(channels), "-f", "s16le", "pipe:1")
		decoder = exec.CommandContext(ctx, p.decoder, args...)
		decoder.Stdin = input
		out, err := decoder.StdoutPipe()
		if err != nil {
			return err
		}
		if err = decoder.Start(); err != nil {
			return err
		}
		defer func() {
			if decoder.ProcessState == nil {
				cancel()
				input.Close()
				_ = decoder.Wait()
			}
		}()
		reader = out
	}
	sink := exec.CommandContext(ctx, p.sink, "-p", "--raw", "--format=s16le", "--rate="+strconv.Itoa(rate), "--channels="+strconv.Itoa(channels), "--latency-msec=80", "--client-name=Quasar Bridge")
	pipe, err := sink.StdinPipe()
	if err != nil {
		return err
	}
	if err = sink.Start(); err != nil {
		return err
	}
	defer func() {
		if sink.ProcessState == nil {
			cancel()
			pipe.Close()
			_ = sink.Wait()
		}
	}()
	var total, last int64
	buf := make([]byte, 4096)
	for {
		n, e := reader.Read(buf)
		for s.paused.Load() {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(25 * time.Millisecond):
			}
		}
		if n > 0 {
			if _, err = pipe.Write(buf[:n]); err != nil {
				return err
			}
			if total == 0 {
				p.event(s, "started")
			}
			total += int64(n)
			pos := total * 1000 / int64(rate*channels*2)
			s.position.Store(s.media.OffsetMS + pos)
			if pos-last >= 500 {
				p.event(s, "position")
				last = pos
			}
		}
		if e == io.EOF {
			break
		}
		if e != nil {
			return e
		}
	}
	pipe.Close()
	if decoder != nil {
		input.Close()
		if err = decoder.Wait(); err != nil {
			return err
		}
	}
	if total == 0 {
		return errors.New("empty media")
	}
	return sink.Wait()
}

var mediaTransport = &http.Transport{DisableCompression: true, ResponseHeaderTimeout: 10 * time.Second, IdleConnTimeout: 10 * time.Second}

func fetchMedia(ctx context.Context, raw string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", raw, nil)
	if err != nil {
		return nil, err
	}
	resp, err := mediaTransport.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != 200 {
		resp.Body.Close()
		return nil, errors.New("media relay unavailable")
	}
	return resp.Body, nil
}

// The SoundCloud relay rewrites HLS references into single-origin tokens.
// Never hand an untrusted playlist or a network protocol to the decoder.
func streamMedia(ctx context.Context, raw string, w io.Writer) error {
	origin, _ := url.Parse(raw)
	invalid := errors.New("unsupported media playlist")
	var copyURL func(string, int) error
	copyURL = func(raw string, depth int) error {
		if depth > 3 || !mediaSource(raw) {
			return invalid
		}
		u, _ := url.Parse(raw)
		if u.Host != origin.Host {
			return invalid
		}
		body, err := fetchMedia(ctx, raw)
		if err != nil {
			return err
		}
		defer body.Close()
		if !strings.HasSuffix(u.Path, ".m3u8") {
			_, err = io.Copy(w, body)
			return err
		}
		data, err := io.ReadAll(io.LimitReader(body, (1<<20)+1))
		if err != nil || len(data) > 1<<20 || !strings.HasPrefix(string(data), "#EXTM3U") {
			return invalid
		}
		var segments []string
		for line := range strings.SplitSeq(string(data), "\n") {
			line = strings.TrimSpace(line)
			switch {
			case strings.HasPrefix(line, "#EXT-X-KEY:") && line != "#EXT-X-KEY:METHOD=NONE", strings.HasPrefix(line, "#EXT-X-BYTERANGE:"):
				return invalid
			case strings.HasPrefix(line, "#EXT-X-MAP:URI=\"") && strings.HasSuffix(line, "\""):
				line = strings.TrimSuffix(strings.TrimPrefix(line, "#EXT-X-MAP:URI=\""), "\"")
			case line == "" || strings.HasPrefix(line, "#"):
				continue
			}
			if !mediaSource(line) || !strings.HasPrefix(line, "http://"+origin.Host+"/soundcloud/") {
				return invalid
			}
			if strings.HasSuffix(line, ".m3u8") {
				return copyURL(line, depth+1)
			}
			segments = append(segments, line)
		}
		if len(segments) == 0 || len(segments) > 4096 {
			return invalid
		}
		for _, segment := range segments {
			if err = copyURL(segment, depth+1); err != nil {
				return err
			}
		}
		return nil
	}
	return copyURL(raw, 0)
}
