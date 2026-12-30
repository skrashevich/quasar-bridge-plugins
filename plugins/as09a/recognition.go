package main

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/skrashevich/quasar-bridge-plugins/plugins/as09a/speech"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
)

// Only the authenticated stock client can start a vendor speech turn.
// A server result already belongs to that turn and must not enter routing again.
type recognition struct {
	text   string
	native *nativeReply
	status string
}

// The stream owns its send side. The IPC loop can select a route once,
// while Recv continues to observe changes and a possible early result.
type routeProposal struct {
	text     string
	decision chan string
}
type recognizer func(context.Context, *phrase, []byte, chan<- routeProposal) recognition

var errSpeech = errors.New("invalid or incomplete speech stream")

type voiceFront struct {
	serial string // factory serial of this speaker, only if missing from Xiaomi HTTP
	probe  speech.ClientProbeClient
	phrase speech.PhraseClient
}

func openVoiceFront(cfg *tls.Config) (*grpc.ClientConn, error) {
	// Same trust store and production origin as the HTTPS client. No resolver
	// override, agent CA, plaintext fallback or application retries.
	tc := cfg.Clone()
	tc.ServerName = productionHost
	return grpc.NewClient("passthrough:///"+productionHost+":443",
		grpc.WithTransportCredentials(credentials.NewTLS(tc)), grpc.WithNoProxy(),
		grpc.WithDisableRetry(), grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(256<<10)))
}

func newVoiceFront(c grpc.ClientConnInterface) *voiceFront {
	return &voiceFront{probe: speech.NewClientProbeClient(c), phrase: speech.NewPhraseClient(c)}
}

type voiceCall struct {
	device, version, serial, session, authorization string
	init                                            *speech.SpeechRequestInit
}

// Use the current request only. Nothing here opens session.json, enrolls
// a device, sends an attach, or copies account metadata between utterances.
func callFor(t *wireTurn, r wireResult) (voiceCall, error) {
	a, e := url.ParseQuery(t.start.query)
	if e != nil {
		return voiceCall{}, errSpeech
	}
	b, e := url.ParseQuery(r.part.query)
	if e != nil {
		return voiceCall{}, errSpeech
	}
	for _, k := range []string{"device_id", "device_ver", "session_id", "serial", "sn", "device_sn", "capabilities_hex"} {
		if len(a[k]) > 1 || len(b[k]) > 1 || a.Get(k) != "" && b.Get(k) != "" && a.Get(k) != b.Get(k) {
			return voiceCall{}, errSpeech
		}
	}
	if len(r.headers.Values("Authorization")) != 1 || len(r.headers.Values("X-Device-Sn")) > 1 {
		return voiceCall{}, errSpeech
	}
	call := voiceCall{
		device:        firstOf(b.Get("device_id"), a.Get("device_id")),
		version:       firstOf(b.Get("device_ver"), a.Get("device_ver")),
		session:       firstOf(b.Get("session_id"), a.Get("session_id")),
		authorization: r.headers.Get("Authorization"),
	}
	for _, sn := range []string{a.Get("sn"), b.Get("sn"), a.Get("serial"), b.Get("serial"), a.Get("device_sn"), b.Get("device_sn"), r.headers.Get("X-Device-Sn")} {
		if sn == "" {
			continue
		}
		if call.serial != "" && call.serial != sn {
			return voiceCall{}, errSpeech
		}
		call.serial = sn
	}
	if call.device == "" || call.version == "" || call.session == "" || !strings.HasPrefix(call.authorization, "Bearer ") || len(call.authorization) <= 7 {
		return voiceCall{}, errSpeech
	}
	for _, value := range []string{call.device, call.version, call.serial, call.session, call.authorization} {
		if len(value) > 4096 || strings.IndexFunc(value, func(r rune) bool { return r < 32 || r > 126 }) >= 0 {
			return voiceCall{}, errSpeech
		}
	}
	client := &speech.Client{DeviceInfo: &speech.Device{Serial: call.serial, Version: call.version}, ActivationType: a.Get("activation_type"),
		State: &speech.State{State: &speech.Platform{CapsulaState: &speech.Speaker{MicOn: true}}}}
	if caps := firstOf(a.Get("capabilities_hex"), b.Get("capabilities_hex")); caps != "" {
		if len(caps) > 1024 || strings.Trim(caps, "0123456789abcdefABCDEF") != "" {
			return voiceCall{}, errSpeech
		}
		data, _ := json.Marshal(map[string]string{"capabilities_hex": caps})
		client.Capabilities = &speech.Capabilities{Json: data}
	}
	if mode := a.Get("safe_mode"); mode != "" {
		if m, err := strconv.ParseInt(mode, 10, 32); err == nil {
			client.SafeModes = int32(m)
		}
	}
	// Xiaomi has already confirmed activation. The PCM does not include
	// the keyword buffer, so it must not be checked against a second KWS.
	call.init = &speech.SpeechRequestInit{
		AudioOptions:   &speech.AudioOptions{Format: speech.AudioOptions_WAVE},
		QosOptions:     &speech.QoS{StatusIntervalMs: 1000},
		KeywordOptions: &speech.Keyword{NoKw: &speech.Empty{}},
		ClientOptions:  client, Mode: speech.SpeechRequestInit_GENERAL,
	}
	return call, nil
}

func firstOf(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func (c voiceCall) rpc(ctx context.Context) context.Context {
	var id [16]byte
	rand.Read(id[:])
	id[6] = id[6]&15 | 64
	id[8] = id[8]&63 | 128
	request := fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
	return metadata.NewOutgoingContext(ctx, metadata.Pairs("x-session-id", c.session, "authorization", c.authorization, "x-device-sn", c.serial, "x-device-id", c.device, "x-device-ver", c.version, "x-client-request-id", request))
}

func (s *stockRoute) recognize(ctx context.Context, p *phrase, pcm []byte, proposals chan<- routeProposal) recognition {
	if s.front == nil || p.wire == nil || !p.live() {
		return recognition{}
	}
	var r wireResult
	select {
	case r = <-p.wire.speech:
	case <-ctx.Done():
		return recognition{}
	case <-p.cancelled:
		return recognition{}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(r.ctx, cancel)
	defer stop()
	call, err := callFor(p.wire, r)
	if err != nil {
		return recognition{status: "Нет данных сессии Xiaomi"}
	}
	if call.serial == "" {
		call.serial = s.front.serial
		call.init.ClientOptions.DeviceInfo.Serial = call.serial
	}
	if _, err = s.front.probe.AuthReady(call.rpc(ctx), &speech.AuthReadyRequest{}); err != nil {
		if call.serial == "" {
			return recognition{status: "AuthReady не подтверждён · серийный номер недоступен"}
		}
		return recognition{status: "AuthReady не подтверждён"}
	}
	outcome, err := s.front.run(ctx, call, pcm, proposals)
	if err != nil || !p.live() || ctx.Err() != nil {
		return recognition{status: "Нет подтверждения Speech"}
	}
	if outcome.id == "" {
		return recognition{text: outcome.text, status: "Маруся · отмена подтверждена"}
	}
	// The server already completed the phrase (with or without a hypothesis).
	// Only retrieve that exact result. Never re-send audio or run a local action.
	p.wire.remote.Store(&outcome.id)
	reply, err := s.exchange(ctx, r.headers, r.method, r.part, outcome.id)
	if err != nil {
		return recognition{status: "Не удалось получить ответ Маруси"}
	}
	return recognition{native: reply.outcome(), status: "Маруся · штатный ответ"}
}

type speechOutcome struct{ text, id string }

func (f *voiceFront) run(parent context.Context, call voiceCall, pcm []byte, proposals chan<- routeProposal) (speechOutcome, error) {
	fail := speechOutcome{}
	if len(pcm) == 0 || len(pcm)%2 != 0 || len(pcm) > maxInput {
		return fail, errSpeech
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	stream, err := f.phrase.Speech(call.rpc(ctx))
	if err != nil {
		return fail, errSpeech
	}
	if stream.Send(&speech.SpeechRequest{Kind: &speech.SpeechRequest_Init{Init: call.init}}) != nil {
		return fail, errSpeech
	}
	hello, err := stream.Recv()
	id := hello.GetInit().GetPhraseId()
	if err != nil || id == "" || len(id) > 1024 || strings.HasPrefix(id, localPrefix) {
		return fail, errSpeech
	}
	frame := int(hello.GetInit().GetQos().GetChunkLengthMsHint())
	if frame == 0 {
		frame = 80
	}
	if frame < 10 || frame > 500 {
		return fail, errSpeech
	}
	responses := make(chan *speech.SpeechResponse)
	go func() {
		defer close(responses)
		for {
			res, err := stream.Recv()
			if err != nil {
				if err == io.EOF {
					select {
					case responses <- nil:
					case <-ctx.Done():
					}
				}
				return
			}
			select {
			case responses <- res:
			case <-ctx.Done():
				return
			}
		}
	}()
	// The sender and receiver must make progress independently. Do not send
	// CloseSend after EOS. The service finishes the stream on its own.
	uploaded := make(chan error, 1)
	go func() {
		for n := int32(0); len(pcm) > 0; n++ {
			size := min(len(pcm), frame*32)
			wav := append(wavHeader(size), pcm[:size]...)
			pcm = pcm[size:]
			req := &speech.SpeechRequest{Kind: &speech.SpeechRequest_Chunk{Chunk: &speech.SpeechRequestChunk{ChunkNum: n, Data: wav}}}
			if err := stream.Send(req); err != nil {
				uploaded <- err
				return
			}
		}
		uploaded <- nil
	}()
	// EOS from the server may precede the transcript. A TextSoFar is a
	// replaceable hypothesis, never an input.final by itself.
	var text string
	var decision <-chan string
	var ended, commands, aborting, sendDone, changed bool
	var flush <-chan time.Time
	var settle <-chan time.Time
	sendEOS := func() error {
		return stream.Send(&speech.SpeechRequest{Kind: &speech.SpeechRequest_Eos{Eos: &speech.Empty{}}})
	}
	const reason = "client_cancel"
	for range 1024 {
		select {
		case <-ctx.Done():
			return fail, errSpeech
		case err := <-uploaded:
			uploaded = nil
			// Send may return EOF while a terminal result is still queued
			// on the receive side. Only Recv carries the final RPC status.
			if err == io.EOF {
				sendDone = true
				continue
			}
			if err != nil {
				return fail, errSpeech
			}
			flush = time.After(700 * time.Millisecond)
			if ended && text != "" && !commands {
				settle = time.After(100 * time.Millisecond)
			}
		case <-settle:
			settle = nil
			if commands || text == "" || !ended || sendDone {
				continue
			}
			flush = nil
			choice := make(chan string, 1)
			select {
			case proposals <- routeProposal{text: text, decision: choice}:
				decision = choice
			case <-ctx.Done():
				return fail, errSpeech
			}
		case route := <-decision:
			decision = nil
			if route == "native.forward" {
				// Commit the original request by sending EOS on this stream.
				sendDone = true
				if err := sendEOS(); err != nil && err != io.EOF {
					return fail, errSpeech
				}
				continue
			}
			if commands {
				// A cloud command outran routing. Wait for its result without
				// attempting to revoke an action that may already be running.
				sendDone = true
				continue
			}
			if route != "route.local" || changed {
				return fail, errSpeech
			}
			sendDone = true
			abort := &speech.SpeechRequestAbort{Reason: reason}
			err := stream.Send(&speech.SpeechRequest{Kind: &speech.SpeechRequest_Abort{Abort: abort}})
			aborting = err == nil
			if err != nil && err != io.EOF {
				return fail, errSpeech
			}
		case <-flush:
			flush = nil
			sendDone = true
			if err := sendEOS(); err != nil && err != io.EOF {
				return fail, errSpeech
			}
		case res, ok := <-responses:
			if !ok || res == nil {
				return fail, errSpeech
			}
			switch {
			case res.GetStatus() != nil, res.GetKeywordConfirmed() != nil:
				continue
			case res.GetCommands() != nil:
				commands = true
				settle = nil
			case res.GetEos() != nil:
				ended = true
			case res.GetTextSoFar() != nil:
				next := strings.TrimSpace(res.GetTextSoFar().Text)
				if len(next) > 16000 || strings.ContainsRune(next, 0) || !utf8.ValidString(next) {
					return fail, errSpeech
				}
				if (aborting || decision != nil) && next != text {
					changed = true
				}
				text = next
			case res.GetFinish() != nil:
				finish := res.GetFinish()
				select {
				case <-ctx.Done():
					return fail, errSpeech
				case last, ok := <-responses:
					if !ok || last != nil {
						return fail, errSpeech
					}
				}
				if finish.GetResult() != nil {
					return speechOutcome{id: id}, nil
				}
				if aborting && !changed && !commands && text != "" && finish.GetAbort() != nil && (finish.GetAbort().Reason == reason || finish.GetAbort().Reason == "") {
					return speechOutcome{text: text}, nil
				}
				return fail, errSpeech
			default:
				return fail, errSpeech
			}
			if uploaded == nil && ended && text != "" && !commands && !sendDone && decision == nil {
				settle = time.After(100 * time.Millisecond)
			}
		}
	}
	return fail, errSpeech
}
