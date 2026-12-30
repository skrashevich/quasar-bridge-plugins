package main

import (
	"context"
	"net"
	"slices"
	"strconv"
	"time"

	v1 "github.com/skrashevich/quasar-bridge/pkg/platform/v1"
)

// One writer owns the descriptor and one utterance. HTTP retries share the
// same job and the exact same audio, even when several clients poll result.
func (b *phrases) run(conn net.Conn, registered func()) {
	defer conn.Close()
	frames := make(chan v1.Frame)
	done := make(chan struct{})
	defer close(done)
	go func() {
		defer close(frames)
		for {
			f, err := v1.Read(conn)
			if err != nil {
				return
			}
			select {
			case frames <- f:
			case <-done:
				return
			}
		}
	}()
	var request uint64
	send := func(method string, p v1.Params) bool {
		request++
		return v1.Request("a:"+strconv.FormatUint(request, 10), method, p).Write(conn) == nil
	}
	caps := []string{"input.pcm", "input.text", "output.pcm", "output.pull", "output.stop"}
	if b.upstream != nil {
		caps = append(caps, "native.forward")
	}
	if !send("hello", v1.Params{Adapter: "as09a", Versions: []int{1}, Capabilities: caps}) {
		return
	}
	hello := <-frames
	if hello.Result == nil || hello.Result.Version != 1 {
		return
	}
	if !send("device.register", v1.Params{Model: "as09a", Endpoint: "speaker", Language: "ru", Muted: new(false)}) {
		return
	}
	reg := <-frames
	if reg.Result == nil || reg.Result.DeviceID == "" {
		return
	}
	// The registered endpoint is a virtual HTTP input. Its software mute is
	// independent of the capture device. The host also enforces its grants.
	b.micGranted = slices.Contains(reg.Result.Capabilities, "input.pcm")
	b.pcmDisabled = reg.Result.Capabilities != nil && !b.micGranted
	nativeAllowed := b.upstream != nil && slices.Contains(hello.Result.Capabilities, "native.forward") && slices.Contains(reg.Result.Capabilities, "native.forward")
	registered()
	device := reg.Result.DeviceID
	var active *phrase
	var fetched <-chan struct{}
	var turn, output v1.Params
	var in, out, original []byte
	var native <-chan *nativeReply
	var stopForward context.CancelFunc
	var cancelled <-chan struct{}
	var expires <-chan time.Time
	var seq, received uint32
	var credits int
	var inputID uint64 = v1.AdapterStream
	var published bool
	reset := func() {
		if active != nil && !published {
			active.stopped.Store(true)
			close(active.ready)
		}
		if stopForward != nil {
			stopForward()
			stopForward = nil
		}
		native = nil
		original = nil
		cancelled = nil
		expires = nil
		active = nil
		fetched = nil
		in, out = nil, nil
		turn, output = v1.Params{}, v1.Params{}
		published = false
		seq, received, credits = 0, 0, 0
	}
	defer reset()
	for {
		// Allow a second phrase to queue while the previous delivery ACK is in
		// flight. Only the host's turn.finished releases the input channel.
		var jobs <-chan *phrase
		if active == nil {
			jobs = b.jobs
		}
		select {
		case p := <-jobs:
			active = p
			if !p.live() {
				reset()
				continue
			}
			if p.text != "" {
				if !send("input.begin", v1.Params{DeviceID: device, Source: "text"}) {
					return
				}
				continue
			}
			pcm := p.raw
			if p.keyword {
				pcm = afterKeyword(pcm)
			}
			if !p.capture {
				var err error
				pcm, err = decode(p.raw)
				if err != nil {
					reset()
					continue
				}
			}
			p.raw = nil
			if len(pcm) == 0 || len(pcm) > maxInput {
				reset()
				continue
			}
			in = pcm
			if nativeAllowed && b.upstream.mode == "audio" {
				original = pcm
			}
			inputID++
			if !send("input.begin", v1.Params{DeviceID: device, Source: "pcm", Format: v1.Mono16K(), StreamID: inputID}) {
				return
			}
		case <-cancelled:
			cancelled = nil
			expires = nil
			native = nil
			fetched = nil
			in = nil
			if stopForward != nil {
				stopForward()
			}
			if v1.Event("input.cancel", turn).Write(conn) != nil {
				return
			}
		case <-expires:
			active.cancel()
		case reply := <-native:
			native = nil
			stopForward()
			if !active.live() {
				continue
			}
			active.native = reply
			published = true
			close(active.ready)
			if v1.Event("native.result", v1.Params{DeviceID: device, TurnID: turn.TurnID, Status: reply.status}).Write(conn) != nil {
				return
			}
		case <-fetched:
			fetched = nil
			output.Stage = "audio_served"
			if v1.Event("output.delivery", output).Write(conn) != nil {
				return
			}
			output.Status = "unconfirmed"
			if v1.Event("output.finished", output).Write(conn) != nil {
				return
			}
		case f, ok := <-frames:
			if !ok {
				return
			}
			p := f.Params
			switch {
			case f.Method == "ping":
				if v1.Response(f.ID, v1.Result{Accepted: true}).Write(conn) != nil {
					return
				}
			case f.Method == "output.stop":
				if active != nil && p != nil && p.DeviceID == device && p.TurnID == turn.TurnID && p.OutputID == output.OutputID {
					active.stopped.Store(true)
				}
				if v1.Response(f.ID, v1.Result{Accepted: true}).Write(conn) != nil {
					return
				}
			case f.Method == "native.forward":
				accept := nativeAllowed && active.live() && p != nil && p.DeviceID == device && p.TurnID != "" && p.TurnID == turn.TurnID && p.Text != "" && !published && stopForward == nil && output.OutputID == ""
				if v1.Response(f.ID, v1.Result{Accepted: accept}).Write(conn) != nil {
					return
				}
				if accept {
					ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
					stopForward = cancel
					result := make(chan *nativeReply, 1)
					native = result
					go func(pcm []byte) { result <- b.upstream.forward(ctx, p.Text, pcm) }(original)
				}
			case active == nil:
				continue
			case f.Kind == "response":
				if f.Result == nil || f.Result.TurnID == "" {
					reset()
					continue
				}
				turn = v1.Params{DeviceID: device, TurnID: f.Result.TurnID}
				cancelled = active.cancelled
				expires = time.After(time.Until(active.expires))
				if !active.live() {
					active.cancel()
					continue
				}
				if active.text != "" {
					final := turn
					final.Text = active.text
					if v1.Event("input.final", final).Write(conn) != nil {
						return
					}
				} else {
					turn.StreamID = inputID
					credits = f.Result.Credits
				}
			case f.PCM != nil:
				if f.StreamID != output.StreamID || f.Seq != received || len(out)+len(f.PCM) > 60*32000 {
					return
				}
				received++
				out = append(out, f.PCM...)
				output.Bytes = len(f.PCM)
				if v1.Event("stream.credit", output).Write(conn) != nil {
					return
				}
			case p == nil || p.DeviceID != device || p.TurnID != turn.TurnID:
				continue
			case f.Method == "stream.credit":
				credits += p.Bytes
			case f.Method == "input.stop":
				in = nil
			case f.Method == "output.speak":
				if stopForward != nil || published || output.OutputID != "" {
					if v1.Response(f.ID, v1.Result{Accepted: false}).Write(conn) != nil {
						return
					}
					continue
				}
				if p.Mode != "pcm" || p.Format != v1.Mono16K() {
					return
				}
				output = v1.Params{DeviceID: device, TurnID: p.TurnID, OutputID: p.OutputID, StreamID: p.StreamID}
				if v1.Response(f.ID, v1.Result{Accepted: true, Credits: 6400}).Write(conn) != nil {
					return
				}
			case f.Method == "output.end":
				if p.LastSeq == nil || *p.LastSeq+1 != received || len(out) == 0 || published {
					return
				}
				active.result = out
				published = true
				close(active.ready)
				fetched = active.fetched
			case f.Method == "turn.finished":
				reset()
			}
		}
		for credits > 0 && len(in) > 0 {
			n := min(credits, len(in), 3200)
			if (v1.Frame{StreamID: inputID, Seq: seq, PCM: in[:n]}).Write(conn) != nil {
				return
			}
			seq++
			in = in[n:]
			credits -= n
			if len(in) == 0 {
				turn.LastSeq = new(seq - 1)
				if v1.Event("input.end", turn).Write(conn) != nil {
					return
				}
			}
		}
	}
}
