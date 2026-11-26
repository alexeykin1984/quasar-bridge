// Package esphome exposes the bridge to Home Assistant as an ESPHome device
// over the ESPHome Native API (plaintext frames, no encryption): last phrase,
// route, answer, response time, a per-command event and two config switches.
package esphome

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/encoding/protowire"
)

// Message type IDs from esphome/components/api/api.proto.
const (
	msgHelloRequest                 = 1
	msgHelloResponse                = 2
	msgAuthRequest                  = 3
	msgAuthResponse                 = 4
	msgDisconnectRequest            = 5
	msgDisconnectResponse           = 6
	msgPingRequest                  = 7
	msgPingResponse                 = 8
	msgDeviceInfoRequest            = 9
	msgDeviceInfoResponse           = 10
	msgListEntitiesRequest          = 11
	msgListBinarySensor             = 12
	msgListSensor                   = 16
	msgListSwitch                   = 17
	msgListTextSensor               = 18
	msgListEntitiesDone             = 19
	msgSubscribeStates              = 20
	msgSensorState                  = 25
	msgSwitchState                  = 26
	msgTextSensorState              = 27
	msgSwitchCommand                = 33
	msgGetTimeRequest               = 36
	msgGetTimeResponse              = 37
	msgListEvent                    = 107
	msgEventResponse                = 108
	entityCategoryConfig            = 1
	entityCategoryDiagnostic        = 2
	stateClassMeasurement           = 1
	apiVersionMajor                 = 1
	apiVersionMinor                 = 12
	maxFrame                        = 1 << 16
	textSensorLimit                 = 255
	keyPhrase                uint32 = 0x51420001
	keyRoute                 uint32 = 0x51420002
	keyAnswer                uint32 = 0x51420003
	keyLatency               uint32 = 0x51420004
	keyCommand               uint32 = 0x51420005
	keyQuiet                 uint32 = 0x51420006
	keyHome                  uint32 = 0x51420007
	keyYandexStatus          uint32 = 0x51420008
	keyOfflineStatus         uint32 = 0x51420009
	keyOfflineSTT            uint32 = 0x5142000A
)

// EventTypes are the routes reported by the «Команда» event, plus "error".
var EventTypes = []string{"home", "llm", "yandex", "offline", "music", "playback", "airplay", "recovery", "other_speaker", "error"}

// Config describes the device as Home Assistant sees it.
type Config struct {
	Name         string // ESPHome node name (lowercase, hyphens)
	FriendlyName string
	MAC          string // colon-separated MAC; HA uses it as the unique id
	Model        string
	Version      string
	Area         string // suggested area
	StatePath    string // JSON file keeping settings across restarts
	QuietSound   bool
}

// Server is a minimal ESPHome Native API server.
type Server struct {
	cfg Config
	// OnQuiet / OnHome apply switch changes to the bridge.
	OnQuiet        func(bool)
	OnHome         func(bool)
	OnQuietSound   func(string)
	Settings       *Settings
	settingsMu     sync.Mutex
	settings       []Setting
	settingsStatus string

	mu            sync.Mutex
	conns         map[*conn]struct{}
	phrase        string
	route         string
	answer        string
	latency       float32
	hasLat        bool
	quiet         bool
	home          bool
	yandexStatus  string
	offlineStatus string
	offlineSTT    string
	quietSound    string
}

type persisted struct {
	Quiet      bool   `json:"quiet"`
	Home       bool   `json:"home"`
	QuietSound string `json:"quiet_sound,omitempty"`
}

// New creates a server; quiet/home are the initial switch states, replaced by
// the saved ones when StatePath exists.
func New(cfg Config, quiet, home bool) *Server {
	s := &Server{cfg: cfg, conns: map[*conn]struct{}{}, quiet: quiet, home: home, yandexStatus: "unknown", offlineStatus: "unknown", offlineSTT: "unknown"}
	if cfg.StatePath != "" {
		if data, err := os.ReadFile(cfg.StatePath); err == nil {
			var p persisted
			if json.Unmarshal(data, &p) == nil {
				s.quiet, s.home = p.Quiet, p.Home
				if _, ok := quietSoundID(p.QuietSound); ok {
					s.quietSound = p.QuietSound
				}
			}
		}
	}
	return s
}

// Quiet and Home return the current switch states.
func (s *Server) Quiet() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.quiet }
func (s *Server) Home() bool  { s.mu.Lock(); defer s.mu.Unlock(); return s.home }

// Serve accepts API clients on addr until ctx ends.
func (s *Server) Serve(ctx context.Context, addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	go func() { <-ctx.Done(); ln.Close() }()
	slog.Info("esphome api listening", "addr", addr, "name", s.cfg.Name)
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		go s.handle(ctx, c)
	}
}

// SetConnectivity publishes changes to the last observed backend states.
func (s *Server) SetConnectivity(yandex, offline, stt string) {
	s.mu.Lock()
	var frames [][]byte
	if yandex != s.yandexStatus {
		s.yandexStatus = yandex
		frames = append(frames, textState(keyYandexStatus, yandex))
	}
	if offline != s.offlineStatus {
		s.offlineStatus = offline
		frames = append(frames, textState(keyOfflineStatus, offline))
	}
	if stt != "" && stt != s.offlineSTT {
		s.offlineSTT = stt
		frames = append(frames, textState(keyOfflineSTT, stt))
	}
	conns := s.subscribers()
	s.mu.Unlock()
	for _, c := range conns {
		for _, f := range frames {
			c.send(f)
		}
	}
}

// Record publishes the outcome of one speaker request.
func (s *Server) Record(text, route, answer string, failed bool, took time.Duration) {
	event := route
	if failed {
		event = "error"
	}
	if answer == "" && route == "home" && !failed {
		answer = "(звуковое подтверждение)"
	}
	s.mu.Lock()
	s.phrase = clip(text)
	s.route = route
	s.answer = clip(answer)
	if route != "yandex" {
		s.latency, s.hasLat = float32(took.Milliseconds()), true
	} else {
		s.hasLat = false
	}
	frames := [][]byte{
		textState(keyPhrase, s.phrase),
		textState(keyRoute, s.route),
		textState(keyAnswer, s.answer),
	}
	frames = append(frames, s.latencyState())
	frames = append(frames, frame(msgEventResponse, eventMsg(keyCommand, event)))
	conns := s.subscribers()
	s.mu.Unlock()
	for _, c := range conns {
		for _, f := range frames {
			c.send(f)
		}
	}
}

func (s *Server) subscribers() []*conn {
	var out []*conn
	for c := range s.conns {
		if c.subscribed {
			out = append(out, c)
		}
	}
	return out
}

func clip(v string) string {
	v = strings.TrimSpace(v)
	if utf8.RuneCountInString(v) <= textSensorLimit {
		return v
	}
	r := []rune(v)
	return string(r[:textSensorLimit-1]) + "…"
}

type conn struct {
	c          net.Conn
	wmu        sync.Mutex
	subscribed bool // guarded by Server.mu
}

func (c *conn) send(f []byte) {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	c.c.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if _, err := c.c.Write(f); err != nil {
		c.c.Close()
	}
}

func (s *Server) handle(ctx context.Context, nc net.Conn) {
	c := &conn{c: nc}
	s.mu.Lock()
	s.conns[c] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.conns, c)
		s.mu.Unlock()
		nc.Close()
	}()
	r := bufio.NewReader(nc)
	for ctx.Err() == nil {
		// HA pings every ~20 s; drop silent clients after a generous timeout.
		nc.SetReadDeadline(time.Now().Add(3 * time.Minute))
		typ, payload, err := readFrame(r)
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
				slog.Debug("esphome client closed", "error", err)
			}
			return
		}
		if !s.dispatch(ctx, c, typ, payload) {
			return
		}
	}
}

func (s *Server) dispatch(ctx context.Context, c *conn, typ uint64, payload []byte) bool {
	switch typ {
	case msgHelloRequest:
		var b []byte
		b = appendUint(b, 1, apiVersionMajor)
		b = appendUint(b, 2, apiVersionMinor)
		b = appendString(b, 3, "quasar-bridge "+s.cfg.Version)
		b = appendString(b, 4, s.cfg.Name)
		c.send(frame(msgHelloResponse, b))
	case msgAuthRequest:
		c.send(frame(msgAuthResponse, nil)) // no password
	case msgDisconnectRequest:
		c.send(frame(msgDisconnectResponse, nil))
		return false
	case msgPingRequest:
		c.send(frame(msgPingResponse, nil))
	case msgDeviceInfoRequest:
		c.send(frame(msgDeviceInfoResponse, s.deviceInfo()))
	case msgListEntitiesRequest:
		for _, f := range s.entities() {
			c.send(f)
		}
		if s.settingsAllowed(c) {
			s.mu.Lock()
			settings := append([]Setting(nil), s.settings...)
			s.mu.Unlock()
			for _, v := range settings {
				c.send(settingEntity(v))
			}
			c.send(settingsStatusEntity())
			c.send(settingsService())
		}
		c.send(frame(msgListEntitiesDone, nil))
	case msgSubscribeStates:
		s.mu.Lock()
		c.subscribed = true
		frames := s.states()
		if s.settingsAllowed(c) {
			for _, v := range s.settings {
				frames = append(frames, settingState(v))
			}
			frames = append(frames, textState(keySettingsStatus, s.settingsStatus))
		}
		s.mu.Unlock()
		for _, f := range frames {
			c.send(f)
		}
	case msgSwitchCommand:
		key, state := parseSwitchCommand(payload)
		if key == keyQuiet || key == keyHome {
			s.setSwitch(key, state)
		} else {
			s.changeSetting(ctx, c, key, strconv.FormatBool(state), true)
		}
	case msgConfigTextCommand:
		key, value := configTextCommand(payload)
		s.changeSetting(ctx, c, key, value, false)
	case msgRunSettingsService:
		s.runSettingsService(ctx, c, payload)
	case msgSelectCommand:
		s.selectQuietSound(payload)
	case msgGetTimeRequest:
		c.send(frame(msgGetTimeResponse, protowire.AppendFixed32(protowire.AppendTag(nil, 1, protowire.Fixed32Type), uint32(time.Now().Unix()))))
	}
	// Other requests (logs, HA services/states subscriptions) need no reply.
	return true
}

func (s *Server) deviceInfo() []byte {
	var b []byte
	b = appendString(b, 2, s.cfg.Name)
	b = appendString(b, 3, s.cfg.MAC)
	b = appendString(b, 4, s.cfg.Version)
	b = appendString(b, 5, time.Now().Format("Jan 02 2006, 15:04:05"))
	b = appendString(b, 6, s.cfg.Model)
	b = appendString(b, 8, "skrashevich.quasar-bridge")
	b = appendString(b, 9, s.cfg.Version)
	b = appendString(b, 12, "quasar-bridge")
	b = appendString(b, 13, s.cfg.FriendlyName)
	b = appendString(b, 16, s.cfg.Area)
	return b
}

func (s *Server) entities() [][]byte {
	text := func(key uint32, id, name, icon string, category uint64) []byte {
		var b []byte
		b = appendString(b, 1, id)
		b = appendFixed(b, 2, key)
		b = appendString(b, 3, name)
		b = appendString(b, 5, icon)
		b = appendUint(b, 7, category)
		return frame(msgListTextSensor, b)
	}
	sw := func(key uint32, id, name, icon string) []byte {
		var b []byte
		b = appendString(b, 1, id)
		b = appendFixed(b, 2, key)
		b = appendString(b, 3, name)
		b = appendString(b, 5, icon)
		b = appendUint(b, 8, entityCategoryConfig)
		return frame(msgListSwitch, b)
	}
	var lat []byte
	lat = appendString(lat, 1, "response_time")
	lat = appendFixed(lat, 2, keyLatency)
	lat = appendString(lat, 3, "Время ответа")
	lat = appendString(lat, 5, "mdi:timer-outline")
	lat = appendString(lat, 6, "ms")
	lat = appendUint(lat, 10, stateClassMeasurement)
	lat = appendUint(lat, 13, entityCategoryDiagnostic)
	var ev []byte
	ev = appendString(ev, 1, "command")
	ev = appendFixed(ev, 2, keyCommand)
	ev = appendString(ev, 3, "Команда")
	ev = appendString(ev, 5, "mdi:account-voice")
	for _, t := range EventTypes {
		ev = appendString(ev, 9, t)
	}
	out := [][]byte{
		text(keyPhrase, "last_phrase", "Последняя фраза", "mdi:account-voice", 0),
		text(keyRoute, "last_route", "Маршрут", "mdi:routes", 0),
		text(keyAnswer, "last_answer", "Последний ответ", "mdi:message-reply-text", 0),
		text(keyYandexStatus, "yandex_status", "Связь с Яндексом", "mdi:cloud-outline", entityCategoryDiagnostic),
		text(keyOfflineStatus, "offline_helper_status", "Офлайн-помощник", "mdi:server-network", entityCategoryDiagnostic),
		text(keyOfflineSTT, "offline_stt", "Последнее офлайн-распознавание", "mdi:microphone-message", entityCategoryDiagnostic),
		frame(msgListSensor, lat),
		frame(msgListEvent, ev),
		sw(keyQuiet, "quiet_mode", "Тихий режим", "mdi:volume-off"),
		sw(keyHome, "home_via_ha", "Умный дом через HA", "mdi:home-assistant"),
	}
	if s.cfg.QuietSound {
		out = append(out, quietSoundEntity())
	}
	return out
}

// states is called with s.mu held.
func (s *Server) states() [][]byte {
	out := [][]byte{
		textState(keyYandexStatus, s.yandexStatus),
		textState(keyOfflineStatus, s.offlineStatus),
		textState(keyOfflineSTT, s.offlineSTT),
		textState(keyPhrase, s.phrase),
		textState(keyRoute, s.route),
		textState(keyAnswer, s.answer),
		switchState(keyQuiet, s.quiet),
		switchState(keyHome, s.home),
		s.latencyState(),
	}
	if s.cfg.QuietSound {
		out = append(out, quietSoundState(s.quietSound))
	}
	return out
}

func (s *Server) latencyState() []byte {
	if s.hasLat {
		return sensorState(keyLatency, s.latency)
	}
	return frame(msgSensorState, appendBool(appendFixed(nil, 1, keyLatency), 3, true))
}

func (s *Server) setSwitch(key uint32, state bool) {
	s.mu.Lock()
	var apply func(bool)
	switch key {
	case keyQuiet:
		s.quiet, apply = state, s.OnQuiet
	case keyHome:
		s.home, apply = state, s.OnHome
	default:
		s.mu.Unlock()
		return
	}
	s.saveSettings()
	conns := s.subscribers()
	if apply != nil {
		apply(state)
	}
	s.mu.Unlock()
	slog.Info("esphome switch", "key", fmt.Sprintf("%#x", key), "state", state)
	f := switchState(key, state)
	for _, c := range conns {
		c.send(f)
	}
}

func textState(key uint32, v string) []byte {
	b := appendFixed(nil, 1, key)
	if v == "" {
		return frame(msgTextSensorState, appendBool(b, 3, true))
	}
	return frame(msgTextSensorState, appendString(b, 2, v))
}

func sensorState(key uint32, v float32) []byte {
	b := appendFixed(nil, 1, key)
	b = protowire.AppendTag(b, 2, protowire.Fixed32Type)
	b = protowire.AppendFixed32(b, math.Float32bits(v))
	return frame(msgSensorState, b)
}

func switchState(key uint32, v bool) []byte {
	return frame(msgSwitchState, appendBool(appendFixed(nil, 1, key), 2, v))
}

func eventMsg(key uint32, eventType string) []byte {
	return appendString(appendFixed(nil, 1, key), 2, eventType)
}

func parseSwitchCommand(b []byte) (key uint32, state bool) {
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return
		}
		b = b[n:]
		switch {
		case num == 1 && typ == protowire.Fixed32Type:
			v, m := protowire.ConsumeFixed32(b)
			if m < 0 {
				return
			}
			key, b = v, b[m:]
		case num == 2 && typ == protowire.VarintType:
			v, m := protowire.ConsumeVarint(b)
			if m < 0 {
				return
			}
			state, b = v != 0, b[m:]
		default:
			m := protowire.ConsumeFieldValue(num, typ, b)
			if m < 0 {
				return
			}
			b = b[m:]
		}
	}
	return
}

// Plaintext frame: 0x00, varint payload size, varint message type, payload.
func frame(typ uint64, payload []byte) []byte {
	b := []byte{0}
	b = protowire.AppendVarint(b, uint64(len(payload)))
	b = protowire.AppendVarint(b, typ)
	return append(b, payload...)
}

var errEncrypted = errors.New("encrypted (noise) ESPHome API is not supported; remove the encryption key in Home Assistant")

func readFrame(r *bufio.Reader) (uint64, []byte, error) {
	pre, err := r.ReadByte()
	if err != nil {
		return 0, nil, err
	}
	if pre != 0 {
		return 0, nil, errEncrypted
	}
	size, err := readVarint(r)
	if err != nil {
		return 0, nil, err
	}
	typ, err := readVarint(r)
	if err != nil {
		return 0, nil, err
	}
	if size > maxFrame {
		return 0, nil, errors.New("esphome frame too large")
	}
	payload := make([]byte, size)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	return typ, payload, nil
}

func readVarint(r *bufio.Reader) (uint64, error) {
	var v uint64
	for shift := 0; shift < 64; shift += 7 {
		c, err := r.ReadByte()
		if err != nil {
			return 0, err
		}
		v |= uint64(c&0x7f) << shift
		if c < 0x80 {
			return v, nil
		}
	}
	return 0, errors.New("bad varint")
}

func appendString(b []byte, num protowire.Number, v string) []byte {
	if v == "" {
		return b
	}
	return protowire.AppendString(protowire.AppendTag(b, num, protowire.BytesType), v)
}

func appendUint(b []byte, num protowire.Number, v uint64) []byte {
	if v == 0 {
		return b
	}
	return protowire.AppendVarint(protowire.AppendTag(b, num, protowire.VarintType), v)
}

func appendBool(b []byte, num protowire.Number, v bool) []byte {
	if !v {
		return b
	}
	return protowire.AppendVarint(protowire.AppendTag(b, num, protowire.VarintType), 1)
}

func appendFixed(b []byte, num protowire.Number, v uint32) []byte {
	return protowire.AppendFixed32(protowire.AppendTag(b, num, protowire.Fixed32Type), v)
}
