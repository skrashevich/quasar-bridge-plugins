package main

import (
	"bufio"
	"crypto/rand"
	"encoding/json/v2"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"time"
)

// station-airplay launches its aplay-compatible sink after SETUP. Expose
// only this stream, once, on loopback.
func platformPCM(socket string, args []string, pcm io.Reader) error {
	flags := flag.NewFlagSet("pcm", flag.ContinueOnError)
	flags.Bool("q", false, "quiet")
	flags.String("D", "", "device")
	kind := flags.String("t", "", "type")
	format := flags.String("f", "", "format")
	channels := flags.Int("c", 0, "channels")
	rate := flags.Int("r", 0, "rate")
	if flags.Parse(args) != nil || flags.NArg() != 0 || *kind != "raw" || *format != "S16_LE" || *channels != 2 || *rate != 44100 && *rate != 48000 {
		return fmt.Errorf("unsupported PCM format")
	}
	c, err := net.DialTimeout("unix", socket, time.Second)
	if err != nil {
		return err
	}
	defer c.Close()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	path := "/audio/" + rand.Text()
	var used atomic.Bool
	srv := &http.Server{ReadHeaderTimeout: 3 * time.Second, MaxHeaderBytes: 4096, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.RequestURI() != path || !used.CompareAndSwap(false, true) {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Connection", "close")
		w.(http.Flusher).Flush()
		pumpPCM(w, pcm, *rate)
	})}
	defer srv.Close()
	go srv.Serve(l)
	if _, err = fmt.Fprintf(c, `{"command":"play","url":"http://%s%s","format":{"codec":"pcm_s16le","rate":%d,"channels":2}}`+"\n", l.Addr(), path, *rate); err != nil {
		return err
	}
	scan := bufio.NewScanner(c)
	for scan.Scan() {
		var event struct {
			Event string `json:"event"`
		}
		if json.Unmarshal(scan.Bytes(), &event) != nil {
			break
		}
		if event.Event == "finished" || event.Event == "stopped" {
			return nil
		}
	}
	return fmt.Errorf("PCM output unavailable")
}

// The receiver allows two seconds for Drain after its final write. A
// loopback TCP buffer can absorb a whole song fragment while the PulseAudio
// sink is still playing its first second. Pace the pipe like an audio device
// and keep at most 100 ms queued ahead, even when input arrives in bursts.
func pumpPCM(w io.Writer, pcm io.Reader, rate int) {
	var deadline time.Time
	buf := make([]byte, 4096)
	for {
		n, err := pcm.Read(buf)
		if n > 0 {
			now := time.Now()
			if deadline.Before(now) {
				deadline = now
			}
			deadline = deadline.Add(time.Duration(n) * time.Second / time.Duration(rate*4))
			if wait := deadline.Sub(now) - 100*time.Millisecond; wait > 0 {
				time.Sleep(wait)
			}
			if _, e := w.Write(buf[:n]); e != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}
