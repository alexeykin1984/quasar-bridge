package bridge

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"quasarbridge/internal/journal"
	"quasarbridge/internal/wire"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

type Proxy struct {
	Journal       *journal.Writer
	Subscriptions *SubscriptionMonitor
	Upstream      string
	Observer      func(direction string, kind websocket.MessageType, data []byte)
	NewSession    func(context.Context, Sender, Sender) Session
	// Offline (recon) accepts the speaker without dialing Yandex.
	Offline bool
	// OfflineSession, when set, serves the speaker locally if Yandex cannot
	// be reached (see LocalServer). OfflineDial bounds the dial attempt.
	OfflineSession func(context.Context, Sender) Session
	OfflineDial    time.Duration
	OfflineForce   bool // test: always serve locally, never dial Yandex
	// UpstreamProbe bounds the ping that checks Yandex when a voice request
	// starts (and periodically); a dead connection is closed so the speaker
	// reconnects and gets the offline session. 0 disables the check.
	UpstreamProbe time.Duration
	// OfflineRecheck: how often an offline session checks whether Yandex is
	// back; when it is and the speaker is idle, the session is closed so the
	// speaker reconnects online. 0 = 30 s.
	OfflineRecheck time.Duration
	upstreamStatus atomic.Pointer[string]
	offlineMu      sync.Mutex
	offlineUntil   time.Time
}

// UpstreamStatus describes the last observed connection to Yandex.
func (p *Proxy) UpstreamStatus() string {
	if p.Offline || p.OfflineForce {
		return "offline_forced"
	}
	if status := p.upstreamStatus.Load(); status != nil {
		return *status
	}
	return "unknown"
}

func (p *Proxy) noteUpstreamStatus(status string) {
	p.upstreamStatus.Store(&status)
}

type Sender func(context.Context, websocket.MessageType, []byte) error
type Session interface {
	Client(context.Context, websocket.MessageType, []byte) error
	Server(context.Context, websocket.MessageType, []byte) error
	Close()
}

// upstreamRequest builds the Yandex URL and headers for a speaker request.
func (p *Proxy) upstreamRequest(r *http.Request) (string, http.Header, []string, error) {
	u, err := url.Parse(p.Upstream)
	if err != nil || u.Host == "" {
		return "", nil, nil, errors.New("invalid upstream")
	}
	if r.URL.RawQuery != "" {
		if u.RawQuery != "" {
			u.RawQuery += "&"
		}
		u.RawQuery += r.URL.RawQuery
	}
	headers := r.Header.Clone()
	for _, key := range []string{"Connection", "Upgrade", "Sec-WebSocket-Key", "Sec-WebSocket-Version", "Sec-WebSocket-Extensions", "Sec-WebSocket-Protocol"} {
		headers.Del(key)
	}
	var protocols []string
	for value := range strings.SplitSeq(r.Header.Get("Sec-WebSocket-Protocol"), ",") {
		if value = strings.TrimSpace(value); value != "" {
			protocols = append(protocols, value)
		}
	}
	return u.String(), headers, protocols, nil
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if p.Offline {
		p.serveOffline(w, r)
		return
	}
	target, headers, protocols, err := p.upstreamRequest(r)
	if err != nil {
		http.Error(w, "invalid upstream", http.StatusBadGateway)
		return
	}
	u, _ := url.Parse(target)
	dialTimeout := 15 * time.Second
	if p.OfflineSession != nil && p.OfflineForce {
		p.serveLocal(w, r)
		return
	}
	if p.OfflineSession != nil {
		p.offlineMu.Lock()
		recent := time.Now().Before(p.offlineUntil)
		p.offlineMu.Unlock()
		if recent {
			// Yandex failed moments ago: answer at once instead of making
			// the speaker wait for another dial timeout.
			p.serveLocal(w, r)
			return
		}
		if p.OfflineDial > 0 {
			dialTimeout = p.OfflineDial
		}
	}
	dialCtx, dialCancel := context.WithTimeout(r.Context(), dialTimeout)
	up, _, err := websocket.Dial(dialCtx, u.String(), &websocket.DialOptions{HTTPHeader: headers, Subprotocols: protocols})
	dialCancel()
	if err != nil {
		if r.Context().Err() == nil {
			p.noteUpstreamStatus("unreachable")
		}
		if p.OfflineSession != nil {
			slog.Warn("upstream unavailable, serving offline", "error", err)
			p.offlineMu.Lock()
			p.offlineUntil = time.Now().Add(30 * time.Second)
			p.offlineMu.Unlock()
			p.serveLocal(w, r)
			return
		}
		http.Error(w, "upstream unavailable", http.StatusBadGateway)
		return
	}
	p.noteUpstreamStatus("reachable")
	defer up.CloseNow()
	var selected []string
	if proto := up.Subprotocol(); proto != "" {
		selected = []string{proto}
	}
	down, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: selected, OriginPatterns: []string{u.Hostname()}})
	if err != nil {
		return
	}
	defer down.CloseNow()
	down.SetReadLimit(8 << 20)
	up.SetReadLimit(8 << 20)
	ctx, cancel := context.WithCancel(context.WithoutCancel(r.Context()))
	defer cancel()
	var session Session
	var trace *conversation
	downSend := Sender(down.Write)
	if p.Journal != nil {
		trace = newConversation(p.Journal)
		if p.NewSession != nil {
			trace.initialRoute = ""
		}
		downSend = func(ctx context.Context, k websocket.MessageType, data []byte) error {
			if err := down.Write(ctx, k, data); err != nil {
				return err
			}
			trace.server(data, true)
			return nil
		}
	}
	if p.NewSession != nil {
		session = p.NewSession(ctx, up.Write, downSend)
		if n, ok := session.(*Native); ok && trace != nil {
			n.OnRoute = trace.route
		}
	}
	if p.Subscriptions != nil {
		session = p.Subscriptions.NewSession(up.Write, downSend, session)
	}
	if session != nil {
		defer session.Close()
	}
	var probe func(reason string)
	var lastServer atomic.Int64 // unix nanos of the last message from Yandex
	copyMessages := func(dst, src *websocket.Conn, direction string) {
		defer cancel()
		for {
			kind, data, err := src.Read(ctx)
			if err != nil {
				return
			}
			if trace != nil {
				if direction == "client" {
					trace.client(data)
				} else {
					trace.server(data, false)
				}
			}
			if p.Observer != nil {
				p.Observer(direction, kind, data)
			}
			if direction == "server" {
				lastServer.Store(time.Now().UnixNano())
			}
			if probe != nil && direction == "client" && wire.Decode(data, wire.ClientToServer).Kind() == "VoiceInput" {
				probe("voice_input")
			}
			if session != nil {
				if direction == "client" {
					err = session.Client(ctx, kind, data)
				} else {
					err = session.Server(ctx, kind, data)
				}
				if err != nil {
					return
				}
				continue
			}
			send := Sender(dst.Write)
			if direction == "server" {
				send = downSend
			}
			if err := send(ctx, kind, data); err != nil {
				return
			}
		}
	}
	if p.OfflineSession != nil && p.UpstreamProbe > 0 {
		// Yandex answers every voice request within ~100 ms (InputStartAck,
		// AsrResult). Silence from the server for UpstreamProbe after a voice
		// request means the connection is dead (websocket pings are not
		// answered by Uniproxy, so they cannot be used for this).
		var probing sync.Mutex
		probe = func(reason string) {
			if !probing.TryLock() {
				return
			}
			sent := time.Now().UnixNano()
			go func() {
				defer probing.Unlock()
				select {
				case <-ctx.Done():
					return
				case <-time.After(p.UpstreamProbe):
				}
				if lastServer.Load() < sent && ctx.Err() == nil {
					p.noteUpstreamStatus("unreachable")
					slog.Warn("upstream silent after voice request, switching to offline", "reason", reason, "wait", p.UpstreamProbe.String())
					p.offlineMu.Lock()
					p.offlineUntil = time.Now().Add(30 * time.Second)
					p.offlineMu.Unlock()
					cancel() // the speaker reconnects and repeats the request locally
				}
			}()
		}
	}
	var wg sync.WaitGroup
	wg.Go(func() { copyMessages(up, down, "client") })
	wg.Go(func() { copyMessages(down, up, "server") })
	wg.Wait()
}
