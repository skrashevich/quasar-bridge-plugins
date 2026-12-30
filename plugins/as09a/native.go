package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// Use an explicitly configured local backend. Never forward the client's
// credentials, headers, URLs or query parameters. The upstream has its own
// identity and credentials and cannot redirect requests to other hosts.
type nativeClient struct {
	base, token, mode string
	client            http.Client
}

func newNative(port int, token, mode string) *nativeClient {
	return &nativeClient{
		base: "http://127.0.0.1:" + strconv.Itoa(port), token: token, mode: mode,
		client: http.Client{
			Transport:     &http.Transport{DisableKeepAlives: true, MaxResponseHeaderBytes: 32 << 10},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

type nativeReply struct {
	cloud              *wireResponse
	status             string
	heard, skill, last string
	commands, controls []map[string]any
	streams            map[string][]byte
}

type nativePage struct {
	ID       string           `json:"phrase_id"`
	Status   int              `json:"status"`
	Token    string           `json:"page_token"`
	Heard    string           `json:"asr_text"`
	Skill    string           `json:"skill"`
	Commands []map[string]any `json:"commands"`
	Controls []map[string]any `json:"controls"`
	Nested   *nativePage      `json:"phrase_result"`
}

var errRefused = errors.New("native refused")
var errInvalid = errors.New("invalid native response")

func (n *nativeClient) request(ctx context.Context, method, path string, q url.Values, body []byte, limit int64) ([]byte, error) {
	q.Set("device_id", "as09a-speaker")
	r, err := http.NewRequestWithContext(ctx, method, n.base+path+"?"+q.Encode(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if n.token != "" {
		r.Header.Set("Authorization", "Bearer "+n.token)
	}
	if path == "/phrase/add" {
		r.Header.Set("Content-Type", "audio/wav")
	} else {
		r.Header.Set("Content-Type", "application/json")
	}
	res, err := n.client.Do(r)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusUnprocessableEntity:
		return nil, errRefused
	default:
		return nil, errInvalid
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || len(data) == 0 || int64(len(data)) > limit {
		return nil, errInvalid
	}
	return data, nil
}

func (n *nativeClient) page(ctx context.Context, method, path string, q url.Values, body []byte) (*nativePage, error) {
	data, err := n.request(ctx, method, path, q, body, 128<<10)
	if err != nil {
		return nil, err
	}
	var env struct {
		Result *nativePage `json:"result"`
	}
	if json.Unmarshal(data, &env) != nil || env.Result == nil {
		return nil, errInvalid
	}
	p := env.Result
	if p.Nested != nil {
		if p.Nested.Token == "" {
			p.Nested.Token = p.Token
		}
		p = p.Nested
	}
	if len(p.Token) > 4096 || len(p.ID) > 256 {
		return nil, errInvalid
	}
	return p, nil
}

func (n *nativeClient) sendAudio(ctx context.Context, id string, pcm []byte) error {
	// Each chunk is a self-contained WAV. Bound both transfer size and the
	// number of round trips for a buffered phrase, including slow loopback VMs.
	size := max(16000, 2*((len(pcm)/2+9)/10))
	for i := 0; len(pcm) > 0; i++ {
		part := pcm[:min(len(pcm), size)]
		pcm = pcm[len(part):]
		q := url.Values{"phrase_id": {id}, "chunk_num": {strconv.Itoa(i)}}
		if len(pcm) == 0 {
			q.Set("last", "1")
		}
		ack, err := n.page(ctx, "POST", "/phrase/add", q, append(wavHeader(len(part)), part...))
		if err != nil {
			return err
		}
		switch ack.Status {
		case 1, 2:
		case 4, 6:
			return nil
		default:
			return errRefused
		}
	}
	return nil
}

// A native request has exactly one outcome. Never retry a possibly executed
// command via another transport or another assistant.
func (n *nativeClient) forward(ctx context.Context, text string, pcm []byte) *nativeReply {
	reply := &nativeReply{commands: []map[string]any{}, controls: []map[string]any{}, streams: map[string][]byte{}, status: "unavailable"}
	err := n.exchange(ctx, text, pcm, reply)
	if err != nil {
		if errors.Is(err, errRefused) {
			reply.status = "refused"
		}
		return &nativeReply{status: reply.status}
	}
	if len(reply.commands)+len(reply.controls) == 0 {
		reply.status = "refused"
	} else {
		reply.status = "handled"
	}
	return reply
}

func (n *nativeClient) exchange(ctx context.Context, text string, pcm []byte, reply *nativeReply) error {
	path := "/phrase/create"
	var data []byte
	if n.mode == "text" || len(pcm) == 0 {
		path += "/text"
		data, _ = json.Marshal(map[string]string{"text": text})
		reply.status = "unknown"
	}
	p, err := n.page(ctx, "POST", path, url.Values{}, data)
	if err != nil {
		return err
	}
	if p.ID == "" && p.Commands == nil && p.Token == "" && p.Controls == nil {
		return errInvalid
	}
	if len(pcm) > 0 && n.mode == "audio" {
		if p.ID == "" {
			return errInvalid
		}
		reply.status = "unknown"
		if err := n.sendAudio(ctx, p.ID, pcm); err != nil {
			return err
		}
	}
	if p.Token == "" && len(p.Commands)+len(p.Controls) == 0 && p.ID != "" {
		reply.status = "unknown"
		p, err = n.page(ctx, "GET", "/phrase/result", url.Values{"phrase_id": {p.ID}}, nil)
		if err != nil {
			return err
		}
	}
	reply.status = "unknown"
	total := 0
	for page := 0; page < 48; page++ {
		if p.Heard != "" {
			reply.heard = p.Heard
		}
		if p.Skill != "" {
			reply.skill = p.Skill
		}
		if len(p.Commands)+len(p.Controls)+len(reply.commands)+len(reply.controls) > 32 {
			return errInvalid
		}
		for _, cmd := range p.Commands {
			kind, _ := cmd["type"].(string)
			switch kind {
			case "tts":
				id, _ := cmd["stream_id"].(string)
				if id == "" || len(id) > 512 || len(reply.streams) >= 8 {
					return errInvalid
				}
				data, err := n.request(ctx, "GET", "/stream", url.Values{"stream_id": {id}}, nil, 2<<20)
				if err != nil {
					return err
				}
				pcm, err := decode(data)
				if err != nil || len(pcm) == 0 || total+len(pcm) > 60*32000 {
					return errInvalid
				}
				total += len(pcm)
				local := rand.Text()
				reply.streams[local] = pcm
				reply.last = local
				speech, _ := cmd["text"].(string)
				reply.commands = append(reply.commands, map[string]any{"type": "tts", "blocking": true, "text": speech, "stream_id": local})
			case "text", "volume_control", "pause_control", "resume_control", "stop_control", "next_control", "previous_control", "rewind_control":
				reply.commands = append(reply.commands, cmd)
				// Only a host-approved dialogue.listen may start a follow-up. Never do so
				// via listen or relay arbitrary URLs and device-management commands.
			}
		}
		for _, control := range p.Controls {
			switch control["type"] {
			case "volume_control", "pause_control", "resume_control", "stop_control", "next_control", "previous_control", "rewind_control":
				reply.controls = append(reply.controls, control)
			}
		}
		if p.Token == "" {
			if p.Commands == nil && p.Controls == nil {
				return errInvalid
			}
			return nil
		}
		if page > 0 && len(p.Commands)+len(p.Controls) == 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(150 * time.Millisecond):
			}
		}
		body, _ := json.Marshal(map[string]string{"page_token": p.Token})
		p, err = n.page(ctx, "POST", "/phrase/commands", url.Values{}, body)
		if err != nil {
			return err
		}
	}
	return errInvalid
}
