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
	player := newMediaPlayer()
	defer player.close()
	if player != nil {
		caps = append(caps, "player")
	}
	if b.stock == nil {
		caps = append(caps, "device.state", "dialogue.listen")
	}
	canForward := b.upstream != nil || b.stock != nil || b.localCommands
	if canForward {
		caps = append(caps, "native.forward")
	}
	if b.recognize != nil {
		caps = append(caps, "route.commit")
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

	b.micGranted = slices.Contains(reg.Result.Capabilities, "input.pcm")
	b.pcmDisabled = reg.Result.Capabilities != nil && !b.micGranted
	if b.recognize != nil {
		b.micGranted = b.micGranted && slices.Contains(hello.Result.Capabilities, "input.pcm") && slices.Contains(hello.Result.Capabilities, "input.text") && slices.Contains(reg.Result.Capabilities, "input.text")
		b.pcmDisabled = !b.micGranted
	}
	nativeAllowed := canForward && slices.Contains(hello.Result.Capabilities, "native.forward") && slices.Contains(reg.Result.Capabilities, "native.forward")
	b.nativeGranted = nativeAllowed
	b.commitGranted = b.micGranted && slices.Contains(hello.Result.Capabilities, "route.commit") && slices.Contains(reg.Result.Capabilities, "route.commit")
	granted := func(cap string) bool {
		return b.stock == nil && slices.Contains(hello.Result.Capabilities, cap) && slices.Contains(reg.Result.Capabilities, cap)
	}
	listenAllowed := b.micGranted && granted("dialogue.listen")
	registered()
	device := reg.Result.DeviceID
	var mediaEvents <-chan mediaEvent
	if player != nil && slices.Contains(hello.Result.Capabilities, "player") && slices.Contains(reg.Result.Capabilities, "player") {
		mediaEvents = player.events
	}
	mediaStatus := func(id, status string, pos int64) bool {
		return v1.Event("player.event", v1.Params{DeviceID: device, OutputID: id, Status: status, Media: &v1.Media{OffsetMS: pos}}).Write(conn) == nil
	}
	var active *phrase
	var fetched, played <-chan struct{}
	var timeout <-chan time.Time
	var canListen, muted bool
	syncMute := func() bool {
		on, known := b.device.microphone()
		if !known || muted == !on {
			return true
		}
		muted = !on
		return v1.Event("device.mute", v1.Params{DeviceID: device, Muted: new(muted)}).Write(conn) == nil
	}
	var turn, output v1.Params
	var in, out, original []byte
	var recognized <-chan recognition
	var proposals <-chan routeProposal
	var pending routeProposal
	var localID string
	var continuing bool
	var stopRecognition context.CancelFunc
	endRecognition := func() {
		if stopRecognition != nil {
			stopRecognition()
			stopRecognition = nil
		}
		recognized = nil
		proposals = nil
		pending = routeProposal{}
	}
	var native <-chan *nativeReply
	var stopForward context.CancelFunc
	var cancelled <-chan struct{}
	var expires <-chan time.Time
	var seq, received uint32
	var credits int
	var inputID uint64 = v1.AdapterStream
	var published bool
	reset := func() {
		endRecognition()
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
		played, timeout, canListen = nil, nil, false
		fetched = nil
		in, out = nil, nil
		turn, output = v1.Params{}, v1.Params{}
		published = false
		localID = ""
		continuing = false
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
		case <-b.device.muteChanged:
			if !syncMute() {
				return
			}
			if muted && recognized != nil {
				endRecognition()
				active.cancel()
			}
		case p := <-jobs:
			if !syncMute() {
				return
			}
			active = p
			if !p.live() || muted {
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
			if len(pcm) == 0 || len(pcm) > maxInput {
				reset()
				continue
			}
			in = pcm
			if nativeAllowed && b.upstream != nil && b.upstream.mode == "audio" {
				original = pcm
			}
			if b.recognize != nil {
				if !b.commitGranted {
					reset()
					continue
				}
				if !send("input.begin", v1.Params{DeviceID: device, Source: "text"}) {
					return
				}
				continue
			}
			inputID++
			if !send("input.begin", v1.Params{DeviceID: device, Source: "pcm", Format: v1.Mono16K(), StreamID: inputID}) {
				return
			}
		case proposal := <-proposals:
			proposals = nil
			if !syncMute() {
				return
			}
			if muted || !active.live() {
				active.cancel()
				continue
			}
			pending = proposal
			args := turn
			args.Text = proposal.text
			if v1.Event("input.propose", args).Write(conn) != nil {
				return
			}
		case asr := <-recognized:
			text := pending.text
			endRecognition()
			if !syncMute() {
				return
			}
			if muted || !active.live() {
				active.cancel()
				continue
			}
			if asr.status != "" {
				b.recognitionStatus.Store(asr.status)
			}
			if asr.native != nil {
				active.native = asr.native
				published = true
				close(active.ready)
				cancelled, expires = nil, nil
			}
			switch {
			case localID != "":
				// Grant the host only after a clean, matching finish.abort.
				// A concurrent finish.result wins and is delivered to Xiaomi.
				ok := asr.native == nil && text != "" && asr.text == text
				if v1.Response(localID, v1.Result{Accepted: ok}).Write(conn) != nil {
					return
				}
				localID = ""
				if !ok && !published {
					// The negative RPC reply already terminates the host turn.
					cancelled, expires = nil, nil
					active.cancel()
				}
			case continuing:
				status := "unknown"
				if asr.native != nil {
					status = asr.native.status
				} else {
					cancelled, expires = nil, nil
					active.cancel()
				}
				if v1.Event("native.result", v1.Params{DeviceID: device, TurnID: turn.TurnID, Status: status}).Write(conn) != nil {
					return
				}
			case published:
				// The server completed without a route, e.g. no transcript.
				if v1.Event("input.cancel", turn).Write(conn) != nil {
					return
				}
			default:
				active.cancel()
			}
		case <-cancelled:
			endRecognition()
			played, timeout, canListen = nil, nil, false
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
			if active.confirm {
				played = active.played
				timeout = time.After(pcmDuration(active.result) + 4*time.Second)
				continue
			}
			output.Status = "unconfirmed"
			if v1.Event("output.finished", output).Write(conn) != nil {
				return
			}
		case <-played:
			played, timeout = nil, nil
			if !active.live() {
				continue
			}
			output.Status = "played"
			canListen = listenAllowed
			if !syncMute() || v1.Event("output.finished", output).Write(conn) != nil {
				return
			}
		case <-timeout:
			played, timeout = nil, nil
			output.Status = "unconfirmed"
			if v1.Event("output.finished", output).Write(conn) != nil {
				return
			}
		case e := <-mediaEvents:
			if e.stream != player.current {
				continue
			}
			if e.status == "failed" || e.status == "finished" {
				player.close()
			}
			if !mediaStatus(e.stream.id, e.status, e.position) {
				return
			}
		case f, ok := <-frames:
			if !ok {
				return
			}
			p := f.Params
			switch {
			case f.Kind == "request" && f.Method == "player.command":
				var ok bool
				var status string
				var pos int64
				if mediaEvents != nil && p != nil && p.DeviceID == device {
					if player.current != nil {
						pos = player.current.position.Load()
					}
					ok, status = player.command(p)
				}
				if v1.Response(f.ID, v1.Result{Accepted: ok}).Write(conn) != nil {
					return
				}
				if status != "" && !mediaStatus(p.OutputID, status, pos) {
					return
				}
			case f.Method == "ping":
				if v1.Response(f.ID, v1.Result{Accepted: true}).Write(conn) != nil {
					return
				}
			case f.Method == "device.state":
				if granted("device.state") && p != nil && active != nil && p.DeviceID == device && p.TurnID == turn.TurnID {
					b.device.indicate(p.State, active.confirm)
				}
			case f.Method == "dialogue.listen":
				accept := canListen && active.live() && p != nil && p.DeviceID == device && p.TurnID == turn.TurnID && b.lookup() == active
				if accept {
					canListen = false
					accept = b.device.listen()
				}
				if v1.Response(f.ID, v1.Result{Accepted: accept}).Write(conn) != nil {
					return
				}
			case f.Method == "output.stop":
				if active != nil && p != nil && p.DeviceID == device && p.TurnID == turn.TurnID && p.OutputID == output.OutputID {
					active.stopped.Store(true)
					played, timeout, canListen = nil, nil, false
				}
				if v1.Response(f.ID, v1.Result{Accepted: true}).Write(conn) != nil {
					return
				}
			case f.Method == "route.local" || (f.Method == "native.forward" && b.recognize != nil && active != nil && active.text == ""):
				// A speech turn must never fall through to the HTTP uploader,
				// even for late or duplicated native.forward requests.
				accept := f.Kind == "request" && nativeAllowed && b.commitGranted &&
					active.live() && !muted && recognized != nil && pending.decision != nil &&
					p != nil && p.DeviceID == device && p.TurnID != "" && p.TurnID == turn.TurnID && p.Text == pending.text
				if accept && f.Method == "route.local" {
					localID = f.ID
				} else if v1.Response(f.ID, v1.Result{Accepted: accept}).Write(conn) != nil {
					return
				}
				if accept {
					continuing = f.Method == "native.forward"
					if continuing && b.stock != nil {
						b.stock.stats.sent.Add(1)
					}
					pending.decision <- f.Method
					pending.decision = nil
				}
			case f.Method == "native.forward":
				accept := nativeAllowed && recognized == nil && active.live() && (!b.localCommands || active.confirm) && (b.stock == nil || active.wire != nil) && p != nil && p.DeviceID == device && p.TurnID != "" && p.TurnID == turn.TurnID && p.Text != "" && !published && stopForward == nil && output.OutputID == ""
				if v1.Response(f.ID, v1.Result{Accepted: accept}).Write(conn) != nil {
					return
				}
				if accept {
					timeout := 15 * time.Second
					if b.stock != nil {
						timeout = 20 * time.Second
					}
					ctx, cancel := context.WithTimeout(context.Background(), timeout)
					stopForward = cancel
					result := make(chan *nativeReply, 1)
					native = result
					if b.stock != nil {
						go func(a *phrase) { result <- b.stock.forward(ctx, a) }(active)
					} else if b.localCommands {
						go func() { result <- b.localVoice(ctx, p.Text) }()
					} else {
						go func(pcm []byte) { result <- b.upstream.forward(ctx, p.Text, pcm) }(original)
					}
				}
			case active == nil:
				continue
			case f.Kind == "response":
				if turn.TurnID != "" {
					continue
				}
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
				} else if b.recognize != nil {
					if !syncMute() {
						return
					}
					if muted {
						active.cancel()
						continue
					}
					// Reserve a text turn first. The host can reject it without disclosing audio.
					ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
					stopRecognition = cancel
					result := make(chan recognition, 1)
					recognized = result
					offers := make(chan routeProposal)
					proposals = offers
					go func(a *phrase, pcm []byte) {
						res := b.recognize(ctx, a, pcm, offers)
						if ctx.Err() != nil {
							res = recognition{status: "Маруся · время ожидания истекло"}
						}
						result <- res
					}(active, in)
					in = nil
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
				if recognized != nil || continuing || !active.live() || stopForward != nil || published || output.OutputID != "" {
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
				if granted("device.state") {
					b.device.indicate("idle", false)
				}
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
