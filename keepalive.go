package main

import (
	"encoding/json"
	"io"
	"sync"
	"time"
)

const (
	// streamPingAfter bounds how long the client-facing Mimir stream may stay silent. Claude Code abandons a stream
	// that sends nothing for 120s; the real Anthropic API sends pings, Mimir's /anthropic does not.
	streamPingAfter = 5 * time.Second
	// streamIdleTimeout is how long a Mimir stream may stay silent before the gateway gives up on it. Pings keep the
	// client waiting until then, so it must stay well above a legitimate reasoning pause.
	streamIdleTimeout = 5 * time.Minute
)

var pingEvent = []byte("event: ping\ndata: {\"type\":\"ping\"}\n\n")

// kaStats is the per-request keepalive outcome, written to the request log.
type kaStats struct {
	mu       sync.Mutex
	pings    int
	maxIdle  time.Duration
	timedOut bool
}

func (s *kaStats) observe(idle time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if idle > s.maxIdle {
		s.maxIdle = idle
	}
}

func (s *kaStats) ping() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pings++
}

func (s *kaStats) timeout() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.timedOut = true
}

func (s *kaStats) snapshot() (pings int, maxIdle time.Duration, timedOut bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pings, s.maxIdle, s.timedOut
}

type kaRead struct {
	data []byte
	err  error
}

// keepaliveBody forwards an SSE stream and emits an Anthropic ping event whenever the upstream sends nothing for
// pingAfter, so a slow Mimir reasoning phase does not look like a dead connection to Claude Code. After idleTimeout
// of silence it emits one error event and ends the stream.
type keepaliveBody struct {
	rc                     io.ReadCloser
	pingAfter, idleTimeout time.Duration
	stats                  *kaStats

	ch   chan kaRead
	done chan struct{}
	once sync.Once

	buf  []byte
	err  error
	last time.Time
}

func newKeepaliveBody(rc io.ReadCloser, pingAfter, idleTimeout time.Duration, stats *kaStats) *keepaliveBody {
	k := &keepaliveBody{
		rc: rc, pingAfter: pingAfter, idleTimeout: idleTimeout, stats: stats,
		ch: make(chan kaRead), done: make(chan struct{}), last: time.Now(),
	}
	go k.pump()
	return k
}

func (k *keepaliveBody) pump() {
	defer close(k.ch)
	buf := make([]byte, 32<<10)
	for {
		n, err := k.rc.Read(buf)
		if n > 0 {
			b := make([]byte, n)
			copy(b, buf[:n])
			select {
			case k.ch <- kaRead{data: b}:
			case <-k.done:
				return
			}
		}
		if err != nil {
			select {
			case k.ch <- kaRead{err: err}:
			case <-k.done:
			}
			return
		}
	}
}

func stopTimer(t *time.Timer) {
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
}

func (k *keepaliveBody) Read(p []byte) (int, error) {
	for {
		if len(k.buf) > 0 {
			n := copy(p, k.buf)
			k.buf = k.buf[n:]
			return n, nil
		}
		if k.err != nil {
			return 0, k.err
		}
		timer := time.NewTimer(k.pingAfter)
		select {
		case r, ok := <-k.ch:
			stopTimer(timer)
			if !ok {
				k.err = io.EOF
				continue
			}
			if len(r.data) > 0 {
				now := time.Now()
				k.stats.observe(now.Sub(k.last))
				k.last = now
				k.buf = r.data
				continue
			}
			if r.err != nil {
				k.err = r.err
				continue
			}
		case now := <-timer.C:
			idle := now.Sub(k.last)
			k.stats.observe(idle)
			if idle >= k.idleTimeout {
				k.stats.timeout()
				k.buf = idleErrorEvent(idle)
				k.err = io.EOF
				continue
			}
			k.stats.ping()
			k.buf = append(k.buf[:0], pingEvent...)
			continue
		case <-k.done:
			stopTimer(timer)
			k.err = io.ErrClosedPipe
			continue
		}
	}
}

func (k *keepaliveBody) Close() error {
	k.once.Do(func() { close(k.done) })
	return k.rc.Close()
}

func idleErrorEvent(idle time.Duration) []byte {
	d := idle.Round(time.Second)
	if idle < time.Second {
		d = idle.Round(10 * time.Millisecond)
	}
	b, _ := json.Marshal(map[string]any{"type": "error", "error": map[string]string{
		"type":    "api_error",
		"message": "router: Mimir stream idle for " + d.String() + "; giving up",
	}})
	return []byte("event: error\ndata: " + string(b) + "\n\n")
}
