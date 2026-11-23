package bridge

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	asr_result "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/asr_result"
	asrcommon "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/asr_result/common"
	header "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/common/event_header"
	input_start_ack "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/input_start_ack"
	stream "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/stream_control"
	synchronize_state_response "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/synchronize_state_response"
	tts_speak "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/tts_speak"
	server "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/server"

	"quasarbridge/internal/home"
	"quasarbridge/internal/llm"
	"quasarbridge/internal/wire"
)

// Offline mode: when Yandex is unreachable, LocalServer stands in for the
// Uniproxy server. Native talks to it exactly as to Yandex: speech goes to the
// quasar-offline helper (Home Assistant STT), TtsGenerate to its local TTS.

// ShortLLMPrompt is deliberately short: the regular assistant prompt made
// the small local model answer in ~34 s instead of ~8 s.
// ShortLLMPrompt is used offline and, with QUASAR_LLM_SHORT=1, online too.
const ShortLLMPrompt = "Ты голосовой помощник. Отвечай по-русски одним коротким предложением, без Markdown. /no_think"

var thinkBlock = regexp.MustCompile(`(?s)<think>.*?</think>`)

// DefaultOfflineAnswer is spoken for requests that only Yandex could serve.
const DefaultOfflineAnswer = "Нет связи с интернетом. Сейчас работают только команды умного дома."

// OfflineResolver keeps home/LLM routes. What Yandex would handle goes to
// the local LLM (when UseLLM and one is configured), otherwise — or if the
// LLM fails — it gets a short notice.
type OfflineResolver struct {
	*Engine
	Answer string
	UseLLM bool
}

func (o OfflineResolver) notice() Resolution {
	answer := o.Answer
	if answer == "" {
		answer = DefaultOfflineAnswer
	}
	return Resolution{Route: "offline", Answer: answer}
}

func (o OfflineResolver) Decide(ctx context.Context, text string) RouteDecision {
	d := o.Engine.Decide(ctx, text)
	if d.Route == "yandex" {
		if o.UseLLM && (o.Engine.LLM != nil || o.Engine.Assistant != nil) {
			d.Route, d.Source = "llm", "offline_llm"
		} else {
			d.Route, d.Source = "offline", "offline"
		}
	}
	return d
}

func (o OfflineResolver) ResolveDecision(ctx context.Context, text string, d RouteDecision) (Resolution, error) {
	if d.Route == "offline" {
		return o.notice(), nil
	}
	if d.Source == "offline_llm" && o.Engine.LLM != nil {
		answer, err := o.Engine.LLM.Complete(ctx, o.Engine.modelMessages([]llm.Message{{Role: "system", Content: ShortLLMPrompt}, {Role: "user", Content: text}}), false)
		answer = strings.TrimSpace(thinkBlock.ReplaceAllString(answer, ""))
		if err != nil || answer == "" {
			if errors.Is(err, context.Canceled) {
				return Resolution{Route: "llm"}, err
			}
			slog.Warn("offline LLM answer failed", "error", err)
			return o.notice(), nil
		}
		return Resolution{Route: "llm", Answer: answer}, nil
	}
	r, err := o.Engine.ResolveDecision(home.WithoutFallback(ctx), text, d)
	if err != nil && d.Source == "offline_llm" && !errors.Is(err, context.Canceled) {
		slog.Warn("offline LLM answer failed", "error", err)
		return o.notice(), nil
	}
	return r, err
}

// LocalServer emulates the Uniproxy side of one speaker connection.
type LocalServer struct {
	Helper        string // quasar-offline base URL
	Secret        string
	HTTP          *http.Client
	MaxListen     time.Duration // hard cap for one utterance
	PollEvery     time.Duration // endpoint polling while listening
	MinSpeech     time.Duration // do not poll before this much audio after the wake word
	ctx           context.Context
	native        *Native
	in            chan []byte
	injectMu      sync.Mutex
	mu            sync.Mutex
	voices        map[uint32]*voiceInput
	nextStream    uint32
	OnRecognition func(string)
}

type voiceInput struct {
	msgID     string
	stream    uint32
	pages     oggPages
	spotted   bool // audio after the wake word (SpotterEnd) is the command
	started   time.Time
	spottedAt time.Time
	done      bool
	closed    chan struct{} // the speaker closed the mic
	closeOnce sync.Once
}

// NewLocalServer creates the emulator; Attach must be called before use.
func NewLocalServer(ctx context.Context, helper, secret string) *LocalServer {
	return &LocalServer{
		Helper: strings.TrimRight(helper, "/"), Secret: secret,
		HTTP:      &http.Client{Timeout: 10 * time.Second},
		MaxListen: 7 * time.Second, PollEvery: 250 * time.Millisecond, MinSpeech: 600 * time.Millisecond,
		ctx: ctx, in: make(chan []byte, 512), voices: map[uint32]*voiceInput{}, nextStream: 1000,
	}
}

// Attach binds the Native session and starts processing.
func (s *LocalServer) Attach(n *Native) {
	s.native = n
	go s.run()
}

// Up receives everything Native would send to Yandex.
func (s *LocalServer) Up(_ context.Context, _ websocket.MessageType, data []byte) error {
	select {
	case s.in <- append([]byte(nil), data...):
	default:
		slog.Warn("offline_queue_full")
	}
	return nil
}

func (s *LocalServer) run() {
	for {
		select {
		case <-s.ctx.Done():
			return
		case data := <-s.in:
			s.handle(data)
		}
	}
}

func (s *LocalServer) handle(data []byte) {
	f := wire.Decode(data, wire.ClientToServer)
	if f.Client == nil {
		if len(data) >= 4 {
			s.audio(binary.BigEndian.Uint32(data), data[4:])
		}
		return
	}
	if sc := f.Client.GetStreamControl(); sc != nil && f.Client.GetEvent() == nil {
		s.mu.Lock()
		v := s.voices[uint32(sc.GetStreamId())]
		if v != nil && sc.GetSpotterEnd() != nil && !v.spotted {
			v.spotted, v.spottedAt = true, time.Now()
		}
		s.mu.Unlock()
		if v != nil && sc.GetClose() != nil {
			// listen() recognises it: never two recognitions at once.
			v.closeOnce.Do(func() { close(v.closed) })
		}
		return
	}
	e := f.Client.GetEvent()
	h := e.GetHeader()
	switch f.Kind() {
	case "SynchronizeStateRequest":
		s.inject(&server.TServerMessage_TEvent{Header: s.header(h.GetMessageId()), Event: &server.TServerMessage_TEvent_SynchronizeStateResponse{SynchronizeStateResponse: newSyncResponse()}})
	case "VoiceInput":
		v := &voiceInput{msgID: h.GetMessageId(), stream: uint32(h.GetStreamId()), started: time.Now(), closed: make(chan struct{})}
		s.mu.Lock()
		s.voices[v.stream] = v
		s.mu.Unlock()
		s.inject(&server.TServerMessage_TEvent{Header: s.header(v.msgID), Event: &server.TServerMessage_TEvent_InputStartAck{InputStartAck: newInputStartAck()}})
		slog.Info("offline_voice_start", "request", requestTag(v.msgID), "stream", v.stream)
		go s.listen(v)
	case "TtsGenerate":
		go s.speak(h.GetMessageId(), e.GetTtsGenerate().GetText())
	}
	// SpeechInput/TextInput, MatchedUser, RequestStat, Ack, CancelRequest… need no reply offline.
}

func (s *LocalServer) audio(id uint32, chunk []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if v := s.voices[id]; v != nil && !v.done {
		v.pages.feed(chunk, v.spotted)
	}
}

// listen polls the helper for the end of the phrase while the mic is open.
func (s *LocalServer) listen(v *voiceInput) {
	t := time.NewTicker(s.PollEvery)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-v.closed:
			s.finish(v, sttResult{}, false)
			return
		case <-t.C:
		}
		s.mu.Lock()
		done, spotted, at, started := v.done, v.spotted, v.spottedAt, v.started
		audio := v.audio()
		s.mu.Unlock()
		if done {
			return
		}
		if time.Since(started) >= s.MaxListen {
			s.finish(v, sttResult{}, false)
			return
		}
		if !spotted {
			at = started // follow-up listening: no wake word in the stream
		}
		if time.Since(at) < s.MinSpeech {
			continue
		}
		res, err := s.stt(audio, false)
		if err == nil && res.Endpoint {
			s.finish(v, res, true)
			return
		}
	}
}

type sttResult struct {
	Text     string `json:"text"`
	Endpoint bool   `json:"endpoint"`
	Engine   string `json:"engine"`
}

// finish ends listening: recognise (unless already done) and report the text.
func (s *LocalServer) finish(v *voiceInput, result sttResult, recognised bool) {
	s.mu.Lock()
	if v.done {
		s.mu.Unlock()
		return
	}
	v.done = true
	audio := v.audio()
	delete(s.voices, v.stream)
	s.mu.Unlock()
	status := ""
	if !recognised {
		if res, err := s.stt(audio, true); err != nil {
			status = "error"
			if len(audio) == 0 {
				status = "no_audio"
			}
			slog.Warn("offline_stt_failed", "request", requestTag(v.msgID), "error", err)
		} else {
			result = res
		}
	}
	if status == "" {
		status = result.Engine
		if result.Text == "" {
			status = "no_text"
		}
	}
	if s.ctx.Err() == nil && s.OnRecognition != nil {
		s.OnRecognition(status)
	}
	text := result.Text
	slog.Info("offline_asr", "request", requestTag(v.msgID), "text_bytes", len(text), "listen_ms", time.Since(v.started).Milliseconds(), "audio_bytes", len(audio), "after_wake_word", v.spotted)
	s.inject(&server.TServerMessage_TEvent{Header: s.header(v.msgID), Event: &server.TServerMessage_TEvent_AsrResult{AsrResult: newAsrResult(text)}})
	s.injectControl(&stream.TStreamControl{MessageId: v.msgID, StreamId: int64(v.stream), Action: &stream.TStreamControl_Close{Close: &stream.TStreamControl_TActionClose{}}})
}

func (s *LocalServer) stt(ogg []byte, final bool) (sttResult, error) {
	var r sttResult
	if len(ogg) == 0 {
		return r, errors.New("no audio")
	}
	q := "1"
	if !final {
		q = "0"
	}
	req, err := http.NewRequestWithContext(s.ctx, http.MethodPost, s.Helper+"/stt?final="+q, bytes.NewReader(ogg))
	if err != nil {
		return r, err
	}
	return r, s.do(req, func(body io.Reader) error { return json.NewDecoder(body).Decode(&r) })
}

// speak synthesises TtsGenerate text and streams it like Yandex TTS.
func (s *LocalServer) speak(ref, text string) {
	body, _ := json.Marshal(map[string]string{"text": text})
	req, err := http.NewRequestWithContext(s.ctx, http.MethodPost, s.Helper+"/tts", bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	var ogg []byte
	if err := s.do(req, func(b io.Reader) error {
		var e error
		ogg, e = io.ReadAll(io.LimitReader(b, 4<<20))
		return e
	}); err != nil || len(ogg) == 0 {
		slog.Warn("offline_tts_failed", "error", err)
		return
	}
	s.mu.Lock()
	s.nextStream++
	id := s.nextStream
	s.mu.Unlock()
	h := s.header(ref)
	h.StreamId = new(int64(id))
	s.inject(&server.TServerMessage_TEvent{Header: h, Event: &server.TServerMessage_TEvent_TtsSpeak{TtsSpeak: newTtsSpeak()}})
	for _, chunk := range splitOggPages(ogg, 16<<10) {
		s.injectRaw(append(binary.BigEndian.AppendUint32(nil, id), chunk...))
	}
	s.injectControl(&stream.TStreamControl{MessageId: ref, StreamId: int64(id), Action: &stream.TStreamControl_Close{Close: &stream.TStreamControl_TActionClose{}}})
	slog.Info("offline_tts", "stream", id, "bytes", len(ogg))
}

func (s *LocalServer) do(req *http.Request, read func(io.Reader) error) error {
	if s.Secret != "" {
		req.Header.Set("Authorization", "Bearer "+s.Secret)
	}
	resp, err := s.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("helper HTTP %d", resp.StatusCode)
	}
	return read(resp.Body)
}

func (s *LocalServer) header(ref string) *header.TEventHeader {
	h := &header.TEventHeader{MessageId: newID()}
	if ref != "" {
		h.RefMessageId = ref
	}
	return h
}

func (s *LocalServer) inject(e *server.TServerMessage_TEvent) {
	b, err := (wire.Frame{Server: &server.TServerMessage{Message: &server.TServerMessage_Event{Event: e}}, Prefix: []byte("AAPI")}).Marshal()
	if err == nil {
		s.injectRaw(b)
	}
}

func (s *LocalServer) injectControl(sc *stream.TStreamControl) {
	b, err := (wire.Frame{Server: &server.TServerMessage{Message: &server.TServerMessage_StreamControl{StreamControl: sc}}, Prefix: []byte("AAPI")}).Marshal()
	if err == nil {
		s.injectRaw(b)
	}
}

func (s *LocalServer) injectRaw(b []byte) {
	s.injectMu.Lock()
	defer s.injectMu.Unlock()
	if err := s.native.Server(s.ctx, websocket.MessageBinary, b); err != nil {
		slog.Debug("offline_inject_failed", "error", err)
	}
}

func newSyncResponse() *synchronize_state_response.TSynchronizeStateResponse {
	return &synchronize_state_response.TSynchronizeStateResponse{SessionId: newID(), ConnectionData: &synchronize_state_response.TSynchronizeStateResponse_TConnectionData{}}
}

func newInputStartAck() *input_start_ack.TInputStartAck {
	return &input_start_ack.TInputStartAck{RequestStartTime: uint64(time.Now().UnixMicro())}
}

func newTtsSpeak() *tts_speak.TTtsSpeak { return &tts_speak.TTtsSpeak{Format: "audio/opus"} }

func newAsrResult(text string) *asr_result.TAsrResult {
	words := []*asrcommon.TAsrRecognition_TWord{}
	for _, w := range strings.Fields(strings.ToLower(text)) {
		words = append(words, &asrcommon.TAsrRecognition_TWord{Value: new(w), Confidence: new(float32(1))})
	}
	return &asr_result.TAsrResult{
		ResponseCode:  asrcommon.EAsrResponseCode_OK.Enum(),
		EndOfUtt:      new(true),
		MessagesCount: new(uint32(1)),
		Recognition:   []*asrcommon.TAsrRecognition{{Normalized: new(text), Words: words}},
	}
}

// oggPages accumulates Ogg pages. out drops audio before the wake word end
// (keeping OpusHead/OpusTags); all keeps everything for follow-up listening,
// where the speaker sends no SpotterEnd.
type oggPages struct {
	pending []byte
	out     []byte
	all     []byte
	headers int
}

func (o *oggPages) feed(chunk []byte, keepAudio bool) {
	o.pending = append(o.pending, chunk...)
	for {
		n := oggPageLen(o.pending)
		if n <= 0 || n > len(o.pending) {
			if n < 0 { // not Ogg: keep raw so the helper can still try
				o.out = append(o.out, o.pending...)
				o.all = append(o.all, o.pending...)
				o.pending = nil
			}
			return
		}
		page := o.pending[:n]
		isHeader := o.headers < 2 && (bytes.Contains(page, []byte("OpusHead")) || bytes.Contains(page, []byte("OpusTags")))
		if isHeader {
			o.headers++
		}
		if isHeader || keepAudio {
			o.out = append(o.out, page...)
		}
		o.all = append(o.all, page...)
		o.pending = o.pending[n:]
	}
}

func (o *oggPages) bytes() []byte { return append([]byte(nil), o.out...) }

// audio returns the command audio: after the wake word, or everything when
// the speaker listened without one.
func (v *voiceInput) audio() []byte {
	if v.spotted {
		return v.pages.bytes()
	}
	return append([]byte(nil), v.pages.all...)
}

// oggPageLen returns the full page length, 0 if more data is needed, -1 if
// the data is not an Ogg page.
func oggPageLen(b []byte) int {
	if len(b) < 27 {
		if len(b) >= 4 && string(b[:4]) != "OggS" {
			return -1
		}
		return 0
	}
	if string(b[:4]) != "OggS" {
		return -1
	}
	segs := int(b[26])
	if len(b) < 27+segs {
		return 0
	}
	n := 27 + segs
	for _, l := range b[27 : 27+segs] {
		n += int(l)
	}
	return n
}

// splitOggPages groups whole pages into chunks of at most max bytes.
func splitOggPages(b []byte, max int) [][]byte {
	var out [][]byte
	var cur []byte
	for len(b) > 0 {
		n := oggPageLen(b)
		if n <= 0 || n > len(b) {
			n = len(b)
		}
		if len(cur) > 0 && len(cur)+n > max {
			out = append(out, cur)
			cur = nil
		}
		cur = append(cur, b[:n]...)
		b = b[n:]
	}
	if len(cur) > 0 {
		out = append(out, cur)
	}
	return out
}
