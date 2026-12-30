package main

import (
	"crypto/rand"
	"crypto/sha256"
	"sync"
	"sync/atomic"
	"time"
)

const maxInput = 30 * 32000

// Only the IPC loop publishes results. All retries observe the same result.
type phrases struct {
	recognize         recognizer
	recognitionStatus atomic.Value
	localCommands     bool
	offset            string
	device            *speaker
	mu                sync.Mutex
	current           *phrase
	release           *time.Timer
	jobs              chan *phrase
	upstream          *nativeClient
	stock             *stockRoute
	nativeGranted     bool
	commitGranted     bool
	pcmDisabled       bool
	micGranted        bool
}

type chunk struct {
	sum    [32]byte
	last   bool
	status int
}

type phrase struct {
	confirm          bool
	follow, silent   bool
	played           chan struct{}
	confirmed        sync.Once
	callback         string
	started          atomic.Pointer[time.Time]
	id, stream, page string
	expires          time.Time
	capture          bool
	keyword          bool
	endpoint         endpoint
	text             string
	chunks           []chunk
	raw              []byte
	wire             *wireTurn // Present only for the managed production protocol.
	sent             bool
	ready            chan struct{}
	result           []byte
	native           *nativeReply
	fetched          chan struct{}
	once             sync.Once
	stopped          atomic.Bool
	cancelled        chan struct{}
	cancelOnce       sync.Once
}

func (p *phrase) live() bool {
	return p != nil && !p.stopped.Load() && time.Now().Before(p.expires)
}

func (p *phrase) cancel() {
	p.stopped.Store(true)
	p.cancelOnce.Do(func() { close(p.cancelled) })
}

func (s *phrases) open(capture, keyword bool, text string) *phrase {
	return s.openWire(capture, keyword, text, nil)
}
func (s *phrases) openWire(capture, keyword bool, text string, wire *wireTurn) *phrase {
	return s.openClient(capture, keyword, text, wire, false, false)
}
func (s *phrases) openClient(capture, keyword bool, text string, wire *wireTurn, confirm, follow bool) *phrase {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p := s.current; p.live() {
		select {
		case <-p.fetched:
		default:
			return nil
		}
	}
	p := &phrase{id: rand.Text(), stream: rand.Text(), ready: make(chan struct{}), fetched: make(chan struct{}), cancelled: make(chan struct{}), expires: time.Now().Add(time.Minute), capture: capture, keyword: keyword, text: text}
	p.wire = wire
	p.follow = follow
	if confirm {
		p.played = make(chan struct{})
		p.callback = rand.Text()
		p.confirm = true
	}
	if wire != nil {
		p.id = localPrefix + p.id
		p.stream = localPrefix + p.stream
	}
	p.page = p.id + "/" + rand.Text()
	s.current = p
	if s.release != nil {
		s.release.Stop()
	}
	if wire != nil {
		// Even an abandoned /create, canceled job or successful final turn
		// must not retain its buffered audio/session response indefinitely.
		id := p.id
		s.release = time.AfterFunc(time.Until(p.expires), func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.current != nil && s.current.id == id {
				s.current = nil
			}
		})
	}
	if text != "" && !s.enqueue(p) {
		return nil
	}
	return p
}

func (s *phrases) lookup() *phrase {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.current.live() {
		return nil
	}
	return s.current
}

// Caller holds mu. Input is immutable from this point.
func (s *phrases) enqueue(p *phrase) bool {
	if p.sent {
		return true
	}
	p.sent = true
	// A follow-up without speech is a normal end of conversation. Return a
	// successful empty queue instead of asking the recognizer to decode silence.
	if p.follow && p.endpoint.samples >= 5*16000 && p.endpoint.speech < 1920 {
		p.silent = true
		close(p.ready)
		p.once.Do(func() { close(p.fetched) })
		return true
	}
	select {
	case s.jobs <- p:
		return true
	default:
		p.cancel()
		return false
	}
}

func (s *phrases) finish(p *phrase) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return p == s.current && p.live() && (p.sent || len(p.raw) > 0 && s.enqueue(p))
}

func (s *phrases) submit(p *phrase, n int, body []byte, last bool) int {
	return s.submitWire(p, n, body, last, nil)
}
func (s *phrases) submitWire(p *phrase, n int, body []byte, last bool, part *wirePart) int {
	sum := sha256.Sum256(body)
	s.mu.Lock()
	defer s.mu.Unlock()
	// Legacy clients can omit chunk_num. Only numbered additions are replayable.
	if n == -1 {
		n = len(p.chunks)
	}
	switch {
	case p != s.current || !p.live() || n < 0 || n >= 1024 || n > len(p.chunks):
		return 0
	case n < len(p.chunks):
		c := p.chunks[n]
		if c.sum == sum && c.last == last {
			return c.status
		}
		return 0
	case p.sent:
		return 0
	}
	if part != nil && (p.wire == nil || !p.wire.canAdd(part)) {
		return -1
	}
	status := 1
	if p.capture {
		status = 2
		if len(body) > 0 {
			pcm, err := capturePCM(body)
			if err != nil || len(pcm) == 0 {
				return -1
			}
			// The Xiaomi keyword buffer precedes the command, including the wake
			// word itself. Never discard the start of a normal or button utterance.
			if n == 0 && p.keyword && len(pcm) >= 1480*32 && len(pcm) <= 1500*32 && !last {
				pcm = nil
			}
			if len(p.raw)+len(pcm) > maxInput {
				return -1
			}
			body = pcm
			if p.endpoint.feed(body) {
				status = 6
			}
		}
		if last {
			status = 6
		}
	} else if last {
		status = 4
	}
	if len(p.raw)+len(body) > maxInput+65536 || len(p.raw)+len(body) == 0 && last {
		return 0
	}
	if part != nil {
		p.wire.add(part)
	}
	p.raw = append(p.raw, body...)
	p.chunks = append(p.chunks, chunk{sum, last, status})
	if (last || status == 6) && !s.enqueue(p) {
		return 0
	}
	return status
}
