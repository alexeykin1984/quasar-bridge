package home

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

type fakeHandler struct{ got string }

func (f *fakeHandler) Handle(_ context.Context, text string) (string, error) {
	f.got = text
	return "через нейросеть", nil
}

func assistServer(t *testing.T, reply string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/conversation/process" || r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["language"] != "ru" || body["text"] == "" {
			t.Errorf("bad request body: %v %v", body, err)
		}
		if body["device_id"] == "dev1" && body["text"] == "включи свет" {
			w.Write([]byte(`{"response":{"response_type":"action_done","speech":{"plain":{"speech":"Свет в комнате включён"}},"data":{}}}`))
			return
		}
		w.Write([]byte(reply))
	}))
}

func TestAssistMatched(t *testing.T) {
	s := assistServer(t, `{"response":{"response_type":"action_done","speech":{"plain":{"speech":"Свет на кухне включён"}},"data":{}}}`)
	defer s.Close()
	fb := &fakeHandler{}
	a := &Assist{URL: s.URL + "/", Token: "tok", Language: "ru", Fallback: fb}
	got, err := a.Handle(context.Background(), "включи свет на кухне")
	if err != nil || got != "Свет на кухне включён" || fb.got != "" {
		t.Fatalf("got %q, %v, fallback %q", got, err, fb.got)
	}
}

func TestAssistNoMatchFallsBack(t *testing.T) {
	s := assistServer(t, `{"response":{"response_type":"error","speech":{"plain":{"speech":"Не понял"}},"data":{"code":"no_intent_match"}}}`)
	defer s.Close()
	fb := &fakeHandler{}
	a := &Assist{URL: s.URL, Token: "tok", Language: "ru", Fallback: fb}
	got, err := a.Handle(context.Background(), "сделай уютно")
	if err != nil || got != "через нейросеть" || fb.got != "сделай уютно" {
		t.Fatalf("got %q, %v, fallback %q", got, err, fb.got)
	}
	a.Fallback = nil
	got, err = a.Handle(context.Background(), "сделай уютно")
	if err != nil || got != "Не понял" {
		t.Fatalf("no fallback: got %q, %v", got, err)
	}
}

func TestAssistUnknownTargetFallsBack(t *testing.T) {
	s := assistServer(t, `{"response":{"response_type":"error","speech":{"plain":{"speech":"Нет такого устройства"}},"data":{"code":"no_valid_targets"}}}`)
	defer s.Close()
	fb := &fakeHandler{}
	a := &Assist{URL: s.URL, Token: "tok", Language: "ru", Fallback: fb}
	got, err := a.Handle(context.Background(), "включи свет в гараже")
	if err != nil || got != "через нейросеть" || fb.got != "включи свет в гараже" {
		t.Fatalf("got %q, %v, fallback %q", got, err, fb.got)
	}
	a.Fallback = nil
	got, err = a.Handle(context.Background(), "включи свет в гараже")
	if err != nil || got != "Нет такого устройства" {
		t.Fatalf("no fallback: got %q, %v", got, err)
	}
}

func TestAssistHTTPError(t *testing.T) {
	s := assistServer(t, "")
	defer s.Close()
	a := &Assist{URL: s.URL, Token: "wrong", Language: "ru"}
	if _, err := a.Handle(context.Background(), "включи свет"); err == nil {
		t.Fatal("expected error")
	}
}

func TestAssistInternalErrorNotSpoken(t *testing.T) {
	s := assistServer(t, `{"response":{"response_type":"error","speech":{"plain":{"speech":"ValueError: Template error"}},"data":{"code":"unknown"}}}`)
	defer s.Close()
	fb := &fakeHandler{}
	a := &Assist{URL: s.URL, Token: "tok", Language: "ru", Fallback: fb}
	got, err := a.Handle(context.Background(), "какая температура на кухне")
	if err != nil || got != "через нейросеть" {
		t.Fatalf("fallback: got %q, %v", got, err)
	}
	a.Fallback = nil
	got, err = a.Handle(context.Background(), "какая температура на кухне")
	if err != nil || got != assistFailedSpeech {
		t.Fatalf("no fallback: got %q, %v", got, err)
	}
}

func TestAssistSendsDeviceID(t *testing.T) {
	s := assistServer(t, `{"response":{"response_type":"error","speech":{"plain":{"speech":"Не понял"}},"data":{"code":"no_intent_match"}}}`)
	defer s.Close()
	a := &Assist{URL: s.URL, Token: "tok", Language: "ru", DeviceID: "dev1"}
	got, err := a.Handle(context.Background(), "включи свет")
	if err != nil || got != "Свет в комнате включён" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestAssistQuietReturnsSound(t *testing.T) {
	s := assistServer(t, `{"response":{"response_type":"action_done","speech":{"plain":{"speech":"Включено"}},"data":{}}}`)
	defer s.Close()
	a := &Assist{URL: s.URL, Token: "tok", Language: "ru", Quiet: true}
	got, err := a.Handle(context.Background(), "включи свет")
	if err != nil || got != `<speaker audio="alice-sounds-things-switch-1.opus">` {
		t.Fatalf("got %q, %v", got, err)
	}
	if got, err := a.Handle(WithTextConfirmation(context.Background()), "включи свет"); err != nil || got != "Включено" {
		t.Fatalf("text confirmation: %q, %v", got, err)
	}

	a.QuietSound = "alice-sounds-game-ping-1.opus"
	if got, _ := a.Handle(context.Background(), "включи свет"); got != `<speaker audio="alice-sounds-game-ping-1.opus">` {
		t.Fatalf("custom sound: %q", got)
	}
	a.QuietSound = `bad"><x`
	if got, _ := a.Handle(context.Background(), "включи свет"); got != `<speaker audio="alice-sounds-things-switch-1.opus">` {
		t.Fatalf("invalid sound not replaced: %q", got)
	}
}

func TestAssistQuietKeepsAnswers(t *testing.T) {
	s := assistServer(t, `{"response":{"response_type":"query_answer","speech":{"plain":{"speech":"На кухне 23 градуса"}},"data":{}}}`)
	defer s.Close()
	a := &Assist{URL: s.URL, Token: "tok", Language: "ru", Quiet: true}
	got, err := a.Handle(context.Background(), "какая температура на кухне")
	if err != nil || got != "На кухне 23 градуса" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestAssistWithoutFallbackSpeaksHA(t *testing.T) {
	s := assistServer(t, `{"response":{"response_type":"error","speech":{"plain":{"speech":"Не поняла"}},"data":{"code":"no_intent_match"}}}`)
	defer s.Close()
	fb := &fakeHandler{}
	a := &Assist{URL: s.URL, Token: "tok", Language: "ru", Fallback: fb}
	got, err := a.Handle(WithoutFallback(context.Background()), "сделай уютно")
	if err != nil || got != "Не поняла" || fb.got != "" {
		t.Fatalf("got %q, %v, fallback %q", got, err, fb.got)
	}
}

func TestAssistStripsWakeWord(t *testing.T) {
	var got string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		json.NewDecoder(r.Body).Decode(&body)
		got = body["text"]
		w.Write([]byte(`{"response":{"response_type":"action_done","speech":{"plain":{"speech":"ok"}},"data":{}}}`))
	}))
	defer s.Close()
	a := &Assist{URL: s.URL, Token: "tok", Language: "ru"}
	for in, want := range map[string]string{"Алиса выключи свет": "выключи свет", "алиса, включи свет": "включи свет", "Яндекс включи свет": "включи свет", "Алиса": "Алиса", "Включи свет": "Включи свет"} {
		a.Handle(context.Background(), in)
		if got != want {
			t.Fatalf("%q -> %q, want %q", in, got, want)
		}
	}
}

func TestAssistRetriesWithNearestCommand(t *testing.T) {
	var asked []string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		json.NewDecoder(r.Body).Decode(&body)
		asked = append(asked, body["text"])
		if body["text"] == "выключи свет в родители" {
			w.Write([]byte(`{"response":{"response_type":"action_done","speech":{"plain":{"speech":"Выключено"}},"data":{}}}`))
			return
		}
		w.Write([]byte(`{"response":{"response_type":"error","speech":{"plain":{"speech":"Кто именно?"}},"data":{"code":"no_valid_targets"}}}`))
	}))
	defer s.Close()
	fb := &fakeHandler{}
	a := &Assist{URL: s.URL, Token: "tok", Language: "ru", Fallback: fb, Matcher: func(_ context.Context, text string) string {
		if text == "выключи свет в родительном" {
			return "выключи свет в родители"
		}
		return ""
	}}
	got, err := a.Handle(context.Background(), "Алиса выключи свет в родительном")
	if err != nil || got != "Выключено" || fb.got != "" || len(asked) != 2 {
		t.Fatalf("got %q, %v, asked %v, fallback %q", got, err, asked, fb.got)
	}
	// no near command: falls back as before
	asked = nil
	got, _ = a.Handle(context.Background(), "сделай уютно")
	if got != "через нейросеть" || len(asked) != 1 {
		t.Fatalf("no match: got %q asked %v", got, asked)
	}
}
