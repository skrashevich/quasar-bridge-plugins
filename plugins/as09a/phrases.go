package main

import (
	"crypto/rand"
	"crypto/sha256"
	"sync"
	"sync/atomic"
	"time"
)

const maxInput = 30 * 32000

// The Bridge side owns a single active turn. Transport handlers only append
// input and read the immutable answer. Polling never submits another turn.
type phrases struct {
	mu      sync.Mutex
	current *phrase
	jobs    chan *phrase
}

type chunk struct {
	sum  [32]byte
	last bool
}

type phrase struct {
	id, stream, page string
	expires          time.Time
	chunks           []chunk
	raw              []byte
	sent             bool
	ready            chan struct{}
	result           []byte // mono PCM, immutable after ready
	fetched          chan struct{}
	once             sync.Once
	stopped          atomic.Bool
}

func (p *phrase) live() bool {
	return p != nil && !p.stopped.Load() && time.Now().Before(p.expires)
}

func (s *phrases) create() *phrase {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p := s.current; p.live() {
		select {
		case <-p.fetched:
		default:
			return nil
		}
	}
	p := &phrase{id: rand.Text(), stream: rand.Text(), ready: make(chan struct{}), fetched: make(chan struct{}), expires: time.Now().Add(time.Minute)}
	p.page = p.id + "/" + rand.Text()
	s.current = p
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

func (s *phrases) submit(p *phrase, n int, body []byte, last bool) bool {
	c := chunk{sha256.Sum256(body), last}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case p != s.current || !p.live() || n < 0 || n >= 1024 || n > len(p.chunks):
		return false
	case n < len(p.chunks):
		return p.chunks[n] == c
	case p.sent || len(p.raw)+len(body) > maxInput+65536:
		return false
	}
	p.raw = append(p.raw, body...)
	p.chunks = append(p.chunks, c)
	if last {
		p.sent = true
		select {
		case s.jobs <- p:
		default:
			p.stopped.Store(true)
			return false
		}
	}
	return true
}
