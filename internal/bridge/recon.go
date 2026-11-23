package bridge

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"regexp"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"quasarbridge/internal/wire"
)

// Recon logging (QUASAR_RECON=1): message contents with secrets removed and
// audio framing samples, to study what the speaker sends and expects.

var reconSecret = regexp.MustCompile(`(?i)token|auth|cookie|key|oauth|password|secret|sign|uuid|device_?id|serial|location|latitude|longitude|lat$|lon$|ssid|bssid|mac`)

const reconLimit = 3000

type reconState struct {
	mu      sync.Mutex
	streams map[string]int
}

var recon = reconState{streams: map[string]int{}}

// ReconFrame logs one websocket message for protocol research.
func ReconFrame(direction string, kind websocket.MessageType, data []byte) {
	d := wire.ClientToServer
	if direction == "server" {
		d = wire.ServerToClient
	}
	f := wire.Decode(data, d)
	name := f.Kind()
	if name == "opaque" && kind == websocket.MessageBinary {
		reconAudio(direction, data)
		return
	}
	var body []byte
	switch {
	case kind == websocket.MessageText:
		body = data
	case f.Client != nil:
		body = protoJSON(f.Client)
	case f.Server != nil:
		body = protoJSON(f.Server)
	case f.Legacy != nil:
		body = protoJSON(f.Legacy)
	}
	slog.Info("recon", "direction", direction, "event", name, "bytes", len(data), "body", redactJSON(body))
}

func protoJSON(m proto.Message) []byte {
	b, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(m)
	if err != nil {
		return nil
	}
	return b
}

func redactJSON(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	var v any
	if json.Unmarshal(b, &v) != nil {
		return "(not json)"
	}
	v = redactValue(v)
	out, _ := json.Marshal(v)
	if len(out) > reconLimit {
		return string(out[:reconLimit]) + "…"
	}
	return string(out)
}

func redactValue(v any) any {
	switch t := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if reconSecret.MatchString(k) {
				t[k] = "<redacted>"
				continue
			}
			t[k] = redactValue(t[k])
		}
		return t
	case []any:
		for i := range t {
			t[i] = redactValue(t[i])
		}
		return t
	case string:
		// Long opaque strings (base64 payloads, tokens without telling keys).
		if len(t) > 200 {
			return t[:60] + "…(" + itoa(len(t)) + " chars)"
		}
		return t
	}
	return v
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// Binary frames carry audio: 4-byte stream id, then payload. Log the first
// frames of each stream and every 100th with a short hex head (format magic).
func reconAudio(direction string, data []byte) {
	if len(data) < 4 {
		slog.Info("recon_audio", "direction", direction, "bytes", len(data))
		return
	}
	id := binary.BigEndian.Uint32(data[:4])
	key := direction + ":" + itoa(int(id))
	recon.mu.Lock()
	recon.streams[key]++
	n := recon.streams[key]
	recon.mu.Unlock()
	if n > 3 && n%100 != 0 {
		return
	}
	head := data[4:]
	if len(head) > 24 {
		head = head[:24]
	}
	slog.Info("recon_audio", "direction", direction, "stream", id, "frame", n, "bytes", len(data), "head", hex.EncodeToString(head))
}

// serveOffline accepts the speaker without contacting Yandex and only logs
// what it sends (QUASAR_RECON_OFFLINE=1): simulates an unreachable server.
func (p *Proxy) serveOffline(w http.ResponseWriter, r *http.Request) {
	var names []string
	for k := range r.Header {
		names = append(names, k)
	}
	sort.Strings(names)
	slog.Info("recon_offline_connect", "path", r.URL.Path, "query_keys", len(r.URL.Query()), "header_names", names, "protocol", r.Header.Get("Sec-WebSocket-Protocol"))
	down, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		slog.Warn("recon_offline_accept_failed", "error", err)
		return
	}
	defer down.CloseNow()
	down.SetReadLimit(8 << 20)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 10*time.Minute)
	defer cancel()
	start := time.Now()
	for {
		kind, data, err := down.Read(ctx)
		if err != nil {
			slog.Info("recon_offline_closed", "after", time.Since(start).Round(time.Millisecond).String(), "error", err)
			return
		}
		ReconFrame("client", kind, data)
	}
}

// serveLocal accepts the speaker and runs an offline session (no Yandex).
func (p *Proxy) serveLocal(w http.ResponseWriter, r *http.Request) {
	down, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	defer down.CloseNow()
	down.SetReadLimit(8 << 20)
	ctx, cancel := context.WithCancel(context.WithoutCancel(r.Context()))
	defer cancel()
	var writeMu sync.Mutex
	downSend := Sender(func(ctx context.Context, k websocket.MessageType, data []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		if p.Observer != nil {
			p.Observer("server", k, data)
		}
		return down.Write(ctx, k, data)
	})
	session := p.OfflineSession(ctx, downSend)
	defer session.Close()
	slog.Info("offline_session_start")
	var lastVoice atomic.Int64
	if !p.OfflineForce {
		go p.recheckUpstream(ctx, r, &lastVoice, func() {
			cancel()
			down.Close(websocket.StatusGoingAway, "upstream is back")
		})
	}
	for {
		kind, data, err := down.Read(ctx)
		if err != nil {
			slog.Info("offline_session_end", "error", err)
			return
		}
		if p.Observer != nil {
			p.Observer("client", kind, data)
		}
		if wire.Decode(data, wire.ClientToServer).Kind() == "VoiceInput" {
			lastVoice.Store(time.Now().UnixNano())
		}
		if err := session.Client(ctx, kind, data); err != nil {
			slog.Info("offline_session_end", "error", err)
			return
		}
	}
}

// recheckUpstream tries Yandex periodically; once it answers and no voice
// request came for a while, it calls back so the speaker reconnects online.
func (p *Proxy) recheckUpstream(ctx context.Context, r *http.Request, lastVoice *atomic.Int64, back func()) {
	every := p.OfflineRecheck
	if every <= 0 {
		every = 30 * time.Second
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if time.Since(time.Unix(0, lastVoice.Load())) < 20*time.Second {
			continue // do not cut a conversation in progress
		}
		target, headers, protocols, err := p.upstreamRequest(r)
		if err != nil {
			return
		}
		dctx, dcancel := context.WithTimeout(ctx, 5*time.Second)
		c, _, err := websocket.Dial(dctx, target, &websocket.DialOptions{HTTPHeader: headers, Subprotocols: protocols})
		dcancel()
		if err != nil {
			continue
		}
		p.noteUpstreamStatus("reachable")
		c.Close(websocket.StatusNormalClosure, "")
		slog.Info("upstream is reachable again, ending offline session")
		p.offlineMu.Lock()
		p.offlineUntil = time.Time{}
		p.offlineMu.Unlock()
		back()
		return
	}
}
