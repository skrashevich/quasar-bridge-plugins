package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
)

// Hold original encoded chunks until the routing decision. The recogniser
// works on a separate PCM buffer. Never persist headers or keep a cookie jar.
type wirePart struct {
	path, query, media, encoding string
	data                         []byte
}

func partOf(r *http.Request, data []byte) *wirePart {
	return &wirePart{r.URL.Path, r.URL.RawQuery, r.Header.Get("Content-Type"), r.Header.Get("Content-Encoding"), data}
}
func (p *wirePart) size() int {
	return len(p.data) + len(p.query) + len(p.media) + len(p.encoding) + len(p.path)
}

// The HTTP handler owns its request and body. Hand off a detached copy
// only for as long as the selected transfer is in flight.
type wireResult struct {
	ctx     context.Context
	method  string
	headers http.Header
	part    *wirePart
}
type wireTurn struct {
	start  *wirePart
	chunks []*wirePart
	size   int
	remote atomic.Pointer[string]
	speech chan wireResult
	result chan wireResult
}

func newWireTurn(first *wirePart) *wireTurn {
	return &wireTurn{start: first, size: first.size(), result: make(chan wireResult), speech: make(chan wireResult)}
}
func (t *wireTurn) canAdd(part *wirePart) bool { return t.size+part.size() <= 3<<20 }
func (t *wireTurn) add(part *wirePart)         { t.chunks = append(t.chunks, part); t.size += part.size() }

type wireResponse struct {
	code   int
	header http.Header
	data   []byte
}

func (r *wireResponse) write(w http.ResponseWriter) {
	for key, vs := range r.header {
		w.Header()[key] = append([]string(nil), vs...)
	}
	w.WriteHeader(r.code)
	_, _ = w.Write(r.data)
}

// Preserve ordering, escaping and unrelated duplicate query fields.
func replaceID(raw, id string) string {
	pairs := strings.Split(raw, "&")
	for i, v := range pairs {
		k, _, _ := strings.Cut(v, "=")
		if name, err := url.QueryUnescape(k); err == nil && name == "phrase_id" {
			pairs[i] = k + "=" + url.QueryEscape(id)
		}
	}
	return strings.Join(pairs, "&")
}
func cleanHeaders(h http.Header) {
	for _, line := range h.Values("Connection") {
		for _, name := range strings.Split(line, ",") {
			h.Del(strings.TrimSpace(name))
		}
	}
	for _, k := range []string{"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade", "Content-Length"} {
		h.Del(k)
	}
}

func (s *stockRoute) exchange(ctx context.Context, headers http.Header, method string, p *wirePart, id string) (*wireResponse, error) {
	raw := p.query
	if id != "" {
		raw = replaceID(raw, id)
	}
	req, err := http.NewRequestWithContext(ctx, method, "https://"+s.origin+p.path, bytes.NewReader(p.data))
	if err != nil {
		return nil, err
	}
	req.URL.RawQuery = raw
	req.Header = headers.Clone()
	cleanHeaders(req.Header)
	for _, k := range []string{"Content-Type", "Content-Encoding", "Accept-Encoding", "Expect", "Range", "If-None-Match", "If-Modified-Since", "Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "Idempotency-Key", "X-Idempotency-Key"} {
		req.Header.Del(k)
	}
	if p.media != "" {
		req.Header.Set("Content-Type", p.media)
	}
	if p.encoding != "" {
		req.Header.Set("Content-Encoding", p.encoding)
	}
	// Do not allow a transport replay of a possibly executing result request.
	req.GetBody = nil
	if req.Body == http.NoBody {
		req.Body = io.NopCloser(bytes.NewReader(nil))
	}
	s.stats.requests.Add(1)
	resp, err := s.transport.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, e := io.ReadAll(io.LimitReader(resp.Body, (2<<20)+1))
	if e != nil || len(data) > 2<<20 {
		return nil, errors.New("invalid response size")
	}
	cleanHeaders(resp.Header)
	return &wireResponse{resp.StatusCode, resp.Header, data}, nil
}

func (r *wireResponse) outcome() *nativeReply {
	status := "unknown"
	switch r.code {
	case 401, 403, 422:
		status = "refused"
	case 200:
		var env struct {
			Result *nativePage `json:"result"`
		}
		if json.Unmarshal(r.data, &env) == nil && env.Result != nil {
			p := env.Result
			if p.Nested != nil {
				p = p.Nested
			}
			if len(p.Controls)+len(p.Commands) > 0 {
				status = "handled"
			}
		}
	}
	return &nativeReply{status: status, cloud: r}
}

// Only IPC native.forward can enter here. Rendezvous with the actual
// /phrase/result request so that the current client supplies the session.
// Never read /data/voice-agent, re-authenticate or invent a device identity.
func (s *stockRoute) forward(ctx context.Context, p *phrase) *nativeReply {
	t := p.wire
	var r wireResult
	select {
	case r = <-t.result:
	case <-ctx.Done():
		return &nativeReply{status: "unavailable"}
	case <-p.cancelled:
		return &nativeReply{status: "unavailable"}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(r.ctx, cancel)
	defer stop()
	failed := &nativeReply{status: "unknown"}
	if !p.live() || ctx.Err() != nil {
		return &nativeReply{status: "unavailable"}
	}
	s.stats.sent.Add(1)
	create, e := s.exchange(ctx, r.headers, "POST", t.start, "")
	if e != nil {
		return failed
	}
	if create.code != 200 {
		return create.outcome()
	}
	var env struct {
		Result *nativePage `json:"result"`
	}
	if json.Unmarshal(create.data, &env) != nil || env.Result == nil {
		return failed
	}
	page := env.Result
	if page.ID == "" {
		if page.Commands != nil || page.Controls != nil || page.Token != "" || page.Nested != nil {
			return create.outcome()
		}
		return failed
	}
	if len(page.ID) > 1024 {
		return failed
	}
	id := page.ID
	t.remote.Store(&id)
	for _, part := range t.chunks {
		if page.Status == 4 || page.Status == 6 {
			break
		}
		if !p.live() {
			return failed
		}
		ack, err := s.exchange(ctx, r.headers, "POST", part, id)
		if err != nil {
			return failed
		}
		if ack.code != 200 {
			return ack.outcome()
		}
		env.Result = nil
		if json.Unmarshal(ack.data, &env) != nil || env.Result == nil {
			return failed
		}
		page = env.Result
		switch page.Status {
		case 1, 2, 4, 6:
		default:
			return failed
		}
	}
	if !p.live() {
		return failed
	}
	result, e := s.exchange(ctx, r.headers, r.method, r.part, id)
	if e != nil {
		return failed
	}
	return result.outcome()
}
