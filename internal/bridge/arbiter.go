package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Arbiter picks one speaker when several heard the same wake word: each
// bridge sends the start of its microphone audio to the helper, which
// measures how loud it was and answers whether this speaker won (the loudest
// one, usually the nearest). Requests handled by the bridge itself (home,
// LLM) run only on the winner; Yandex arbitrates its own route in the cloud.
type Arbiter struct {
	Helper, Secret, Station string
	// Capture: audio sent after the wake word end (SpotterEnd), Max: the
	// claim is sent at the latest this long after the request started.
	Capture, Max time.Duration
	// Wait bounds how long a local request waits for the decision.
	Wait time.Duration
	HTTP *http.Client
}

// NewArbiter returns an arbiter with default timings.
func NewArbiter(helper, secret, station string) *Arbiter {
	return &Arbiter{
		Helper: strings.TrimRight(helper, "/"), Secret: secret, Station: station,
		Capture: 300 * time.Millisecond, Max: 1200 * time.Millisecond, Wait: 2500 * time.Millisecond,
		HTTP: &http.Client{Timeout: 3 * time.Second},
	}
}

// arbClaim collects one request's audio and holds the decision.
type arbClaim struct {
	mu       sync.Mutex
	pages    oggPages
	spotted  bool
	sent     bool
	done     chan struct{}
	won      bool
	level    float64
	reason   string
	timer    *time.Timer
	request  string
	arbiter  *Arbiter
	parent   context.Context
	finished sync.Once
}

func (a *Arbiter) start(ctx context.Context, request string) *arbClaim {
	c := &arbClaim{done: make(chan struct{}), won: true, request: request, arbiter: a, parent: ctx}
	c.timer = time.AfterFunc(a.Max, c.send)
	return c
}

func (c *arbClaim) feed(chunk []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.sent {
		c.pages.feed(chunk, true)
	}
}

// spotterEnd: the wake word is over; send it with a little audio after it.
func (c *arbClaim) spotterEnd() {
	c.mu.Lock()
	first := !c.spotted
	c.spotted = true
	c.mu.Unlock()
	if first {
		c.timer.Reset(c.arbiter.Capture)
	}
}

func (c *arbClaim) send() {
	c.mu.Lock()
	if c.sent {
		c.mu.Unlock()
		return
	}
	c.sent = true
	audio := append([]byte(nil), c.pages.all...)
	c.mu.Unlock()
	go func() {
		won, level, reason := c.arbiter.claim(c.parent, c.request, audio)
		c.finish(won, level, reason)
	}()
}

func (c *arbClaim) finish(won bool, level float64, reason string) {
	c.finished.Do(func() {
		c.won, c.level, c.reason = won, level, reason
		close(c.done)
	})
}

func (c *arbClaim) stop() {
	c.timer.Stop()
	c.finish(true, 0, "stopped")
}

// decide waits for the decision; any failure means "answer" (never silence
// a speaker because the helper is down).
func (c *arbClaim) decide(ctx context.Context) (bool, float64, string) {
	c.send() // text arrived before the claim timer: send what we have
	t := time.NewTimer(c.arbiter.Wait)
	defer t.Stop()
	select {
	case <-c.done:
		return c.won, c.level, c.reason
	case <-t.C:
		return true, 0, "timeout"
	case <-ctx.Done():
		return true, 0, "canceled"
	}
}

func (a *Arbiter) claim(ctx context.Context, request string, audio []byte) (bool, float64, string) {
	if len(audio) == 0 {
		return true, 0, "no audio"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.Helper+"/arbitrate?station="+url.QueryEscape(a.Station)+"&request="+url.QueryEscape(request), bytes.NewReader(audio))
	if err != nil {
		return true, 0, "request"
	}
	req.Header.Set("Content-Type", "audio/ogg")
	if a.Secret != "" {
		req.Header.Set("Authorization", "Bearer "+a.Secret)
	}
	resp, err := a.HTTP.Do(req)
	if err != nil {
		slog.Warn("arbiter unavailable", "error", err)
		return true, 0, "unavailable"
	}
	defer resp.Body.Close()
	var out struct {
		Won    bool    `json:"won"`
		Level  float64 `json:"level"`
		Winner string  `json:"winner"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&out) != nil {
		return true, 0, "bad answer"
	}
	return out.Won, out.Level, out.Winner
}
