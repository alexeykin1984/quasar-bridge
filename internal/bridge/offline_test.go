package bridge

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	common "github.com/skrashevich/quasar-go-genproto/proto/alice/megamind/protos/common"
	request "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/alice_request"
	header "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/common/event_header"
	streamctl "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/events/stream_control"
	client "github.com/skrashevich/quasar-go-genproto/proto/alice/protos/api/alicekit/protocol/client"

	"quasarbridge/internal/llm"
	"quasarbridge/internal/wire"
)

// oggPage builds a minimal Ogg page with one segment of payload.
func oggPage(payload string) []byte {
	b := []byte("OggS")
	b = append(b, make([]byte, 22)...)
	b = append(b, 1, byte(len(payload)))
	return append(b, payload...)
}

func TestOggPagesDropWakeWordAudio(t *testing.T) {
	var o oggPages
	all := append(append(oggPage("OpusHead"), oggPage("OpusTags")...), oggPage("alisa")...)
	o.feed(all[:30], false) // split mid-page
	o.feed(all[30:], false)
	o.feed(oggPage("command"), true)
	got := string(o.bytes())
	if !strings.Contains(got, "OpusHead") || !strings.Contains(got, "OpusTags") || strings.Contains(got, "alisa") || !strings.Contains(got, "command") {
		t.Fatalf("pages=%q", got)
	}
	if parts := splitOggPages(append(oggPage("a"), oggPage("b")...), 30); len(parts) != 2 {
		t.Fatalf("split=%d", len(parts))
	}
}

func TestOfflineVoiceCommandEndToEnd(t *testing.T) {
	var mu sync.Mutex
	var sttAudio string
	helper := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sec" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/stt":
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			sttAudio = string(b)
			mu.Unlock()
			if r.URL.Query().Get("final") == "0" && !strings.Contains(string(b), "command") {
				json.NewEncoder(w).Encode(map[string]any{"endpoint": false})
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"endpoint": true, "text": "включи свет", "engine": "gigaam+template"})
		case "/tts":
			var body map[string]string
			json.NewDecoder(r.Body).Decode(&body)
			w.Write(append(oggPage("OpusHead"), oggPage("speech:"+body["text"])...))
		}
	}))
	defer helper.Close()

	down := make(chan wire.Frame, 200)
	var homeText string
	engine := &Engine{Home: homeFunc(func(_ context.Context, s string) (string, error) { homeText = s; return "Свет включён", nil })}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	local := NewLocalServer(ctx, helper.URL, "sec")
	recognition := make(chan string, 1)
	local.OnRecognition = func(status string) { recognition <- status }
	local.PollEvery, local.MinSpeech = 20*time.Millisecond, 10*time.Millisecond
	n := NewNative(ctx, local.Up, func(_ context.Context, _ websocket.MessageType, b []byte) error {
		down <- wire.Decode(b, wire.ServerToClient)
		return nil
	}, OfflineResolver{Engine: engine})
	n.GateText = false
	local.Attach(n)
	defer n.Close()

	send := func(b []byte) {
		if err := n.Client(ctx, websocket.MessageBinary, b); err != nil {
			t.Fatal(err)
		}
	}
	send(aa(&client.TClientMessage{Message: &client.TClientMessage_Event{Event: &client.TClientMessage_TEvent{Header: &header.TEventHeader{MessageId: "sync"}, Event: &client.TClientMessage_TEvent_SynchronizeStateRequest{}}}}))
	send(aa(&client.TClientMessage{Message: &client.TClientMessage_Event{Event: &client.TClientMessage_TEvent{Header: &header.TEventHeader{MessageId: "voice", StreamId: new(int64(1))}, Event: &client.TClientMessage_TEvent_VoiceInput{VoiceInput: &request.TAliceRequestProto{Request: &request.TAliceRequestProto_TRequest{Event: &common.TEvent{Type: new(common.EEventType_voice_input)}}}}}}}))
	audio := func(p []byte) { send(append(binary.BigEndian.AppendUint32(nil, 1), p...)) }
	audio(append(oggPage("OpusHead"), oggPage("OpusTags")...))
	audio(oggPage("alisa"))
	send(aa(&client.TClientMessage{Message: &client.TClientMessage_StreamControl{StreamControl: &streamctl.TStreamControl{MessageId: "voice", StreamId: 1, Action: &streamctl.TStreamControl_SpotterEnd{SpotterEnd: &streamctl.TStreamControl_TActionSpotterEnd{}}}}}))
	audio(oggPage("command"))

	var seen []string
	var ttsAudio string
	deadline := time.After(5 * time.Second)
	for !strings.Contains(strings.Join(seen, ","), "TtsClose") {
		select {
		case f := <-down:
			switch {
			case f.Server == nil:
				ttsAudio += string(f.Raw[4:])
				seen = append(seen, "audio")
			case f.Server.GetStreamControl() != nil:
				if f.Server.GetStreamControl().GetStreamId() == 1 {
					seen = append(seen, "MicClose")
				} else {
					seen = append(seen, "TtsClose")
				}
			default:
				k := f.Kind()
				if k == "AsrResult" && f.Server.GetEvent().GetAsrResult().GetRecognition()[0].GetNormalized() != "включи свет" {
					t.Fatalf("asr=%v", f.Server.GetEvent().GetAsrResult())
				}
				seen = append(seen, k)
			}
		case <-deadline:
			t.Fatalf("timeout; seen=%v", seen)
		}
	}
	select {
	case status := <-recognition:
		if status != "gigaam+template" {
			t.Fatalf("recognition status=%q", status)
		}
	default:
		t.Fatal("recognition status was not published")
	}
	got := strings.Join(seen, ",")
	for _, want := range []string{"SynchronizeStateResponse", "InputStartAck", "AsrResult", "MicClose", "AliceResponse", "TtsSpeak", "audio", "TtsClose"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %s in %s", want, got)
		}
	}
	if homeText != "включи свет" || !strings.Contains(ttsAudio, "speech:Свет включён") {
		t.Fatalf("home=%q tts=%q", homeText, ttsAudio)
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Contains(sttAudio, "alisa") || !strings.Contains(sttAudio, "OpusHead") {
		t.Fatalf("wake word audio not dropped: %q", sttAudio)
	}
}

func TestOfflineResolverAnswersYandexRoutes(t *testing.T) {
	r := OfflineResolver{Engine: &Engine{}}
	d := r.Decide(t.Context(), "Какая завтра погода")
	if d.Route != "offline" {
		t.Fatalf("route=%s", d.Route)
	}
	res, err := r.ResolveDecision(t.Context(), "Какая завтра погода", d)
	if err != nil || res.Answer != DefaultOfflineAnswer {
		t.Fatalf("res=%+v err=%v", res, err)
	}
}

type recordSession struct{ got chan []byte }

func (r recordSession) Client(_ context.Context, _ websocket.MessageType, b []byte) error {
	r.got <- b
	return nil
}
func (recordSession) Server(context.Context, websocket.MessageType, []byte) error { return nil }
func (recordSession) Close()                                                      {}

func TestProxyFallsBackToOfflineSession(t *testing.T) {
	rec := recordSession{got: make(chan []byte, 4)}
	p := &Proxy{Upstream: "ws://127.0.0.1:1/uni.ws", OfflineDial: time.Second, OfflineSession: func(context.Context, Sender) Session { return rec }}
	srv := httptest.NewServer(p)
	defer srv.Close()
	for i := range 2 { // second connection uses the cached offline state
		c, _, err := websocket.Dial(t.Context(), "ws"+strings.TrimPrefix(srv.URL, "http")+"/uni.ws", nil)
		if err != nil {
			t.Fatalf("dial %d: %v", i, err)
		}
		c.Write(t.Context(), websocket.MessageBinary, []byte("hello"))
		select {
		case b := <-rec.got:
			if string(b) != "hello" {
				t.Fatalf("got %q", b)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("offline session did not receive the message")
		}
		c.CloseNow()
	}
}

func TestOfflineFollowUpWithoutSpotterKeepsAudio(t *testing.T) {
	v := &voiceInput{}
	v.pages.feed(append(oggPage("OpusHead"), oggPage("OpusTags")...), false)
	v.pages.feed(oggPage("command"), false)
	if !strings.Contains(string(v.audio()), "command") {
		t.Fatal("follow-up audio dropped")
	}
	v.spotted = true
	if strings.Contains(string(v.audio()), "command") {
		t.Fatal("pre-wake audio kept after SpotterEnd")
	}
}

func TestOfflineMicCloseRecognisesOnceWithoutOverlap(t *testing.T) {
	var mu sync.Mutex
	inFlight, maxInFlight, finals := 0, 0, 0
	helper := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/stt" {
			w.Write(oggPage("OpusHead"))
			return
		}
		mu.Lock()
		inFlight++
		maxInFlight = max(maxInFlight, inFlight)
		if r.URL.Query().Get("final") == "1" {
			finals++
		}
		mu.Unlock()
		time.Sleep(30 * time.Millisecond)
		mu.Lock()
		inFlight--
		mu.Unlock()
		if r.URL.Query().Get("final") == "0" {
			json.NewEncoder(w).Encode(map[string]any{"endpoint": false})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"endpoint": true, "text": "какая погода"})
	}))
	defer helper.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	down := make(chan wire.Frame, 100)
	local := NewLocalServer(ctx, helper.URL, "")
	local.PollEvery, local.MinSpeech = 10*time.Millisecond, 0
	n := NewNative(ctx, local.Up, func(_ context.Context, _ websocket.MessageType, b []byte) error {
		down <- wire.Decode(b, wire.ServerToClient)
		return nil
	}, OfflineResolver{Engine: &Engine{}})
	local.Attach(n)
	defer n.Close()
	send := func(b []byte) { n.Client(ctx, websocket.MessageBinary, b) }
	send(aa(&client.TClientMessage{Message: &client.TClientMessage_Event{Event: &client.TClientMessage_TEvent{Header: &header.TEventHeader{MessageId: "v2", StreamId: new(int64(3))}, Event: &client.TClientMessage_TEvent_VoiceInput{VoiceInput: &request.TAliceRequestProto{Request: &request.TAliceRequestProto_TRequest{Event: &common.TEvent{Type: new(common.EEventType_voice_input)}}}}}}}))
	send(append(binary.BigEndian.AppendUint32(nil, 3), append(oggPage("OpusHead"), oggPage("speech")...)...))
	time.Sleep(60 * time.Millisecond)
	closeMsg := aa(&client.TClientMessage{Message: &client.TClientMessage_StreamControl{StreamControl: &streamctl.TStreamControl{MessageId: "c", StreamId: 3, Action: &streamctl.TStreamControl_Close{Close: &streamctl.TStreamControl_TActionClose{}}}}})
	send(closeMsg)
	send(closeMsg) // duplicate close must not panic or recognise twice
	deadline := time.After(3 * time.Second)
	for {
		select {
		case f := <-down:
			if f.Kind() == "AsrResult" {
				time.Sleep(50 * time.Millisecond)
				mu.Lock()
				defer mu.Unlock()
				if finals != 1 || maxInFlight != 1 {
					t.Fatalf("finals=%d maxInFlight=%d", finals, maxInFlight)
				}
				return
			}
		case <-deadline:
			t.Fatal("no AsrResult after mic close")
		}
	}
}

func TestProxyDropsDeadUpstreamOnVoiceInput(t *testing.T) {
	for _, alive := range []bool{false, true} {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer c.CloseNow()
			for { // alive answers every request (like InputStartAck); dead stays silent
				if _, _, err := c.Read(r.Context()); err != nil {
					return
				}
				if alive {
					c.Write(r.Context(), websocket.MessageBinary, []byte("ack"))
				}
			}
		}))
		rec := recordSession{got: make(chan []byte, 4)}
		p := &Proxy{Upstream: "ws" + strings.TrimPrefix(upstream.URL, "http") + "/uni.ws", UpstreamProbe: 300 * time.Millisecond,
			OfflineSession: func(context.Context, Sender) Session { return rec }}
		srv := httptest.NewServer(p)
		c, _, err := websocket.Dial(t.Context(), "ws"+strings.TrimPrefix(srv.URL, "http")+"/uni.ws", nil)
		if err != nil {
			t.Fatal(err)
		}
		voice := aa(&client.TClientMessage{Message: &client.TClientMessage_Event{Event: &client.TClientMessage_TEvent{Header: &header.TEventHeader{MessageId: "v"}, Event: &client.TClientMessage_TEvent_VoiceInput{VoiceInput: &request.TAliceRequestProto{}}}}})
		c.Write(t.Context(), websocket.MessageBinary, voice)
		ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
		start := time.Now()
		_, _, err = c.Read(ctx)
		took := time.Since(start)
		cancel()
		closed := err != nil && took < 1400*time.Millisecond
		t.Logf("alive=%v err=%v after %v", alive, err, took)
		if closed == alive {
			t.Fatalf("alive=%v: connection closed=%v (%v)", alive, closed, err)
		}
		p.offlineMu.Lock()
		offline := time.Now().Before(p.offlineUntil)
		p.offlineMu.Unlock()
		if offline == alive {
			t.Fatalf("alive=%v: offline mode=%v", alive, offline)
		}
		c.CloseNow()
		srv.Close()
		upstream.Close()
	}
}

func TestOfflineEmptyRecognitionSpeaksNotice(t *testing.T) {
	helper := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/stt" {
			json.NewEncoder(w).Encode(map[string]any{"endpoint": true, "text": ""})
			return
		}
		var body map[string]string
		json.NewDecoder(r.Body).Decode(&body)
		w.Write(oggPage("speech:" + body["text"]))
	}))
	defer helper.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	down := make(chan wire.Frame, 100)
	local := NewLocalServer(ctx, helper.URL, "")
	local.PollEvery, local.MinSpeech = 10*time.Millisecond, 0
	n := NewNative(ctx, local.Up, func(_ context.Context, _ websocket.MessageType, b []byte) error {
		down <- wire.Decode(b, wire.ServerToClient)
		return nil
	}, OfflineResolver{Engine: &Engine{}})
	n.EmptyAnswer = "Не расслышала."
	local.Attach(n)
	defer n.Close()
	n.Client(ctx, websocket.MessageBinary, aa(&client.TClientMessage{Message: &client.TClientMessage_Event{Event: &client.TClientMessage_TEvent{Header: &header.TEventHeader{MessageId: "e", StreamId: new(int64(5))}, Event: &client.TClientMessage_TEvent_VoiceInput{VoiceInput: &request.TAliceRequestProto{Request: &request.TAliceRequestProto_TRequest{Event: &common.TEvent{Type: new(common.EEventType_voice_input)}}}}}}}))
	n.Client(ctx, websocket.MessageBinary, append(binary.BigEndian.AppendUint32(nil, 5), append(oggPage("OpusHead"), oggPage("noise")...)...))
	deadline := time.After(3 * time.Second)
	audio := ""
	for {
		select {
		case f := <-down:
			if f.Server == nil {
				audio += string(f.Raw[4:])
				if strings.Contains(audio, "speech:Не расслышала.") {
					return
				}
			}
		case <-deadline:
			t.Fatalf("no notice spoken; audio=%q", audio)
		}
	}
}

func TestOfflineResolverAsksLocalLLM(t *testing.T) {
	ok := completionFunc(func(context.Context, []llm.Message, bool) (string, error) { return "Певица.", nil })
	r := OfflineResolver{Engine: &Engine{LLM: ok}, UseLLM: true}
	d := r.Decide(t.Context(), "Кто такая Алла Пугачёва")
	res, err := r.ResolveDecision(t.Context(), "Кто такая Алла Пугачёва", d)
	if d.Route != "llm" || err != nil || res.Answer != "Певица." {
		t.Fatalf("route=%s res=%+v err=%v", d.Route, res, err)
	}
	broken := completionFunc(func(context.Context, []llm.Message, bool) (string, error) { return "", errors.New("down") })
	r = OfflineResolver{Engine: &Engine{LLM: broken}, UseLLM: true}
	d = r.Decide(t.Context(), "Кто такая Алла Пугачёва")
	res, err = r.ResolveDecision(t.Context(), "Кто такая Алла Пугачёва", d)
	if err != nil || res.Answer != DefaultOfflineAnswer {
		t.Fatalf("llm down: res=%+v err=%v", res, err)
	}
}

func TestOfflineSlowLLMUsesProgressAndSpeaksAnswer(t *testing.T) {
	fillerOgg, _ := os.ReadFile("testdata/offline_tts_a.ogg")
	answerOgg, _ := os.ReadFile("testdata/offline_tts_answer.ogg")
	var mu sync.Mutex
	var spoken []string
	helper := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/stt" {
			json.NewEncoder(w).Encode(map[string]any{"endpoint": true, "text": "кто такая алла пугачева"})
			return
		}
		var body map[string]string
		json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		spoken = append(spoken, body["text"])
		mu.Unlock()
		if body["text"] == "а" {
			w.Write(fillerOgg)
			return
		}
		w.Write(answerOgg)
	}))
	defer helper.Close()
	slow := completionFunc(func(ctx context.Context, _ []llm.Message, structured bool) (string, error) {
		if structured {
			return `{"route":"yandex"}`, nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(400 * time.Millisecond):
		}
		return "Певица.", nil
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	down := make(chan wire.Frame, 400)
	local := NewLocalServer(ctx, helper.URL, "")
	local.PollEvery, local.MinSpeech = 10*time.Millisecond, 0
	n := NewNative(ctx, local.Up, func(_ context.Context, _ websocket.MessageType, b []byte) error {
		down <- wire.Decode(b, wire.ServerToClient)
		return nil
	}, OfflineResolver{Engine: &Engine{LLM: slow}, UseLLM: true})
	n.ShouldListen = false
	n.ProgressAfter, n.ProgressInterval = 50*time.Millisecond, 100*time.Millisecond
	local.Attach(n)
	defer n.Close()
	n.Client(ctx, websocket.MessageBinary, aa(&client.TClientMessage{Message: &client.TClientMessage_Event{Event: &client.TClientMessage_TEvent{Header: &header.TEventHeader{MessageId: "q", StreamId: new(int64(7))}, Event: &client.TClientMessage_TEvent_VoiceInput{VoiceInput: &request.TAliceRequestProto{Header: &request.TAliceRequestProto_THeader{RequestId: new("req-q")}, Request: &request.TAliceRequestProto_TRequest{Event: &common.TEvent{Type: new(common.EEventType_voice_input)}}}}}}}))
	n.Client(ctx, websocket.MessageBinary, append(binary.BigEndian.AppendUint32(nil, 7), append(oggPage("OpusHead"), oggPage("speech")...)...))
	streaming, keepalive, audio, last := false, false, 0, false
	deadline := time.After(5 * time.Second)
	for !last {
		select {
		case f := <-down:
			switch {
			case f.Server == nil:
				audio += len(f.Raw) - 4
			case f.Server.GetEvent().GetAliceResponse().GetResponse().GetIsStreaming():
				streaming = true
			case f.Server.GetEvent().GetDeferredAliceResponse() != nil:
				d := f.Server.GetEvent().GetDeferredAliceResponse()
				if d.GetIsLast() {
					last = true
					if d.GetBaseResponse().GetText() != "Певица." {
						t.Fatalf("final text=%q", d.GetBaseResponse().GetText())
					}
				} else {
					keepalive = true
				}
			}
		case <-deadline:
			t.Fatalf("no final answer; streaming=%v keepalive=%v audio=%d", streaming, keepalive, audio)
		}
	}
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if !streaming || !keepalive || audio == 0 {
		t.Fatalf("streaming=%v keepalive=%v audio=%d spoken=%v", streaming, keepalive, audio, spoken)
	}
	if len(spoken) < 2 || spoken[len(spoken)-1] != "Певица." {
		t.Fatalf("spoken=%v", spoken)
	}
}

func TestOfflineLLMUsesShortPromptAndStripsThinking(t *testing.T) {
	var got []llm.Message
	model := completionFunc(func(_ context.Context, m []llm.Message, structured bool) (string, error) {
		if structured {
			return `{"route":"yandex"}`, nil
		}
		got = m
		return "<think>\nhmm\n</think>\nПевица.", nil
	})
	r := OfflineResolver{Engine: &Engine{LLM: model}, UseLLM: true}
	d := r.Decide(t.Context(), "Кто такая Алла Пугачёва")
	res, err := r.ResolveDecision(t.Context(), "Кто такая Алла Пугачёва", d)
	if err != nil || res.Answer != "Певица." || len(got) != 2 || got[0].Content != ShortLLMPrompt || got[1].Content != "Кто такая Алла Пугачёва" {
		t.Fatalf("res=%+v err=%v messages=%v", res, err, got)
	}
}

func TestOfflineSessionEndsWhenUpstreamReturns(t *testing.T) {
	var reachable atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !reachable.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		for {
			if _, _, err := c.Read(r.Context()); err != nil {
				return
			}
		}
	}))
	defer upstream.Close()
	rec := recordSession{got: make(chan []byte, 4)}
	p := &Proxy{Upstream: "ws" + strings.TrimPrefix(upstream.URL, "http") + "/uni.ws", OfflineDial: time.Second, OfflineRecheck: 100 * time.Millisecond,
		OfflineSession: func(context.Context, Sender) Session { return rec }}
	srv := httptest.NewServer(p)
	defer srv.Close()
	c, _, err := websocket.Dial(t.Context(), "ws"+strings.TrimPrefix(srv.URL, "http")+"/uni.ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	c.Write(t.Context(), websocket.MessageBinary, []byte("hi"))
	select {
	case <-rec.got:
	case <-time.After(2 * time.Second):
		t.Fatal("offline session not used")
	}
	reachable.Store(true)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	_, _, err = c.Read(ctx)
	if websocket.CloseStatus(err) != websocket.StatusGoingAway {
		t.Fatalf("offline session not closed when upstream returned: %v", err)
	}
	p.offlineMu.Lock()
	defer p.offlineMu.Unlock()
	if time.Now().Before(p.offlineUntil) {
		t.Fatal("offline state not cleared")
	}
}
