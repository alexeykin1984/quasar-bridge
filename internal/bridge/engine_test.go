package bridge

import (
	"context"
	"errors"
	"github.com/coder/websocket"
	"strings"
	"testing"

	"quasarbridge/internal/llm"
)

type completionFunc func(context.Context, []llm.Message, bool) (string, error)

func (f completionFunc) Complete(ctx context.Context, m []llm.Message, b bool) (string, error) {
	return f(ctx, m, b)
}

type homeFunc func(context.Context, string) (string, error)

func (f homeFunc) Handle(ctx context.Context, s string) (string, error) { return f(ctx, s) }

func TestEngineRoutesHomeComplexAndYandexWithoutDuplicateBackend(t *testing.T) {
	for _, tc := range []struct{ text, route string }{{"Включи свет в кабинете", "home"}, {"Напиши код сортировки на Go", "llm"}, {"Какая завтра погода", "yandex"}} {
		t.Run(tc.route, func(t *testing.T) {
			homeCalls, answers := 0, 0
			engine := Engine{Home: homeFunc(func(ctx context.Context, s string) (string, error) { homeCalls++; return "Включено", nil }), LLM: completionFunc(func(ctx context.Context, m []llm.Message, structured bool) (string, error) {
				if structured {
					return `{"route":"yandex"}`, nil
				}
				answers++
				return "Ответ модели", nil
			})}
			got, err := engine.Resolve(t.Context(), tc.text)
			if err != nil || got.Route != tc.route {
				t.Fatalf("result=%+v err=%v", got, err)
			}
			if (homeCalls > 0) != (tc.route == "home") || (answers > 0) != (tc.route == "llm") {
				t.Fatalf("wrong backends: home=%d llm=%d", homeCalls, answers)
			}
		})
	}
}

func TestHomeFailureIsNotRetriedInYandex(t *testing.T) {
	e := Engine{Home: homeFunc(func(context.Context, string) (string, error) { return "", errors.New("readback failed") }), LLM: completionFunc(func(context.Context, []llm.Message, bool) (string, error) {
		t.Fatal("home failure fell through to LLM")
		return "", nil
	})}
	r, err := e.Resolve(t.Context(), "Выключи свет в кабинете")
	if err == nil || r.Route != "home" {
		t.Fatalf("unsafe fallback=%+v %v", r, err)
	}
}

func TestUnconfiguredHomeRoutesToYandex(t *testing.T) {
	for _, source := range []string{"rule", "default", "classifier", "classifier_error"} {
		t.Run(source, func(t *testing.T) {
			cfg := DefaultRoutingConfig()
			e := &Engine{LLM: completionFunc(func(context.Context, []llm.Message, bool) (string, error) {
				if source == "classifier_error" {
					return "", errors.New("offline")
				}
				return `{"route":"home"}`, nil
			})}
			if source != "rule" {
				cfg.Rules = nil
			}
			if source == "default" {
				cfg.DefaultRoute = "home"
			}
			cfg.Classifier.OnError = "home"
			if err := e.SetRouting(cfg); err != nil {
				t.Fatal(err)
			}
			d := e.Decide(t.Context(), "Выключи свет")
			if d.Route != "yandex" || d.Source != "home_disabled" {
				t.Fatalf("unavailable home selected: %+v", d)
			}
			if source == "rule" && d.Rule != "home_devices" {
				t.Fatal("matching rule identity lost", d)
			}
			r, err := e.ResolveDecision(t.Context(), "Выключи свет", d)
			if err != nil || r.Route != "yandex" || r.Answer != "" {
				t.Fatalf("cloud handoff failed: %+v %v", r, err)
			}
		})
	}
	// Callers supplying a decision directly must get the same handoff.
	r, err := (&Engine{}).ResolveDecision(t.Context(), "Выключи свет", RouteDecision{Route: "home"})
	if err != nil || r.Route != "yandex" {
		t.Fatalf("direct decision failed: %+v %v", r, err)
	}
}

func TestRefusalDetectionAvoidsBenignMention(t *testing.T) {
	for _, text := range []string{"Я не могу помочь с этим запросом.", "Извините, я не могу обсуждать эту тему.", "Я не поняла ваш вопрос."} {
		if !IsRefusal(text) {
			t.Fatalf("missed refusal %q", text)
		}
	}
	if IsRefusal("Автор написал: я не могу помочь с этим запросом. Разберём эту цитату.") {
		t.Fatal("quoted refusal classified as own refusal")
	}
	if IsRefusal(strings.Repeat(" ", 3) + "Сегодня хорошая погода.") {
		t.Fatal("benign answer rejected")
	}
}

func TestObservedAliceRefusalVariants(t *testing.T) {
	for _, s := range []string{"Увы, но я не могу понять, где это на планете Кракозябра.", "Извините, я не знаю, где это.", "Я не поняла вопрос."} {
		if !IsRefusal(s) {
			t.Errorf("missed refusal: %q", s)
		}
	}
}

func TestAssistantToolsAreIsolatedFromRoutingAndHomePlanning(t *testing.T) {
	plain, agentCalls := 0, 0
	e := &Engine{LLM: completionFunc(func(ctx context.Context, m []llm.Message, structured bool) (string, error) {
		if !structured {
			t.Fatal("dialogue bypassed assistant")
		}
		plain++
		return `{"route":"llm"}`, nil
	}), Assistant: completionFunc(func(ctx context.Context, m []llm.Message, structured bool) (string, error) {
		if structured {
			t.Fatal("tools used for classification")
		}
		agentCalls++
		return "tool answer", nil
	})}
	cfg := DefaultRoutingConfig()
	cfg.Rules = nil
	cfg.DefaultRoute = "classify"
	if err := e.SetRouting(cfg); err != nil {
		t.Fatal(err)
	}
	got, err := e.Resolve(t.Context(), "прочитай веб-страницу")
	if err != nil || got.Answer != "tool answer" || plain != 1 || agentCalls != 1 {
		t.Fatalf("wrong calls: %+v %v %d %d", got, err, plain, agentCalls)
	}
}

func TestHistoryQuestionNeverExecutesQuotedHomeCommand(t *testing.T) {
	e := &Engine{LLM: completionFunc(func(context.Context, []llm.Message, bool) (string, error) {
		return "сохранённый ответ", nil
	}), Home: homeFunc(func(context.Context, string) (string, error) {
		t.Fatal("history question executed a physical command")
		return "", nil
	})}
	for _, query := range []string{"что я спрашивал, когда просил выключить свет", "найди в истории запрос включи свет", "прочитай страницу https://example.org/ про температуру"} {
		result, err := e.Resolve(t.Context(), query)
		if err != nil || result.Route != "llm" {
			t.Fatalf("query %q: %+v %v", query, result, err)
		}
	}
}

func TestHomeMarkupAnswerIsSpokenAsSound(t *testing.T) {
	e := Engine{Home: homeFunc(func(context.Context, string) (string, error) {
		return `<speaker audio="alice-sounds-things-switch-1.opus">`, nil
	})}
	got, err := e.Resolve(t.Context(), "Включи свет в кабинете")
	if err != nil || got.Route != "home" || got.Answer != "" || got.speech != `<speaker audio="alice-sounds-things-switch-1.opus">` {
		t.Fatalf("result=%+v speech=%q err=%v", got, got.speech, err)
	}
}

func TestNativeHomeSoundMarkupReachesTTS(t *testing.T) {
	const mark = `<speaker audio="alice-sounds-things-switch-1.opus">`
	n, up, down := soundSession(t, resolverFunc(func(context.Context, string) (Resolution, error) {
		return Resolution{Route: "home", speech: mark}, nil
	}))
	defer n.Close()
	if err := n.Client(t.Context(), websocket.MessageBinary, soundInput("home-sound")); err != nil {
		t.Fatal(err)
	}
	for {
		if r := nextSoundFrame(t, down).Server.GetEvent().GetAliceResponse(); r != nil {
			if r.GetVoiceResponse().GetOutputSpeech().GetText() != "" {
				t.Fatalf("visible text=%q", r.GetVoiceResponse().GetOutputSpeech().GetText())
			}
			break
		}
	}
	for {
		if tts := nextSoundFrame(t, up).Client.GetEvent().GetTtsGenerate(); tts != nil {
			if tts.GetText() != mark {
				t.Fatalf("tts=%q", tts.GetText())
			}
			return
		}
	}
}

func TestReconRedactsSecrets(t *testing.T) {
	got := redactJSON([]byte(`{"event":{"payload":{"auth_token":"SECRET","oauth_token":"X","text":"включи свет","uuid":"u","nested":[{"DeviceId":"d","ok":1}]}}}`))
	for _, bad := range []string{"SECRET", `"X"`, `"u"`, `"d"`} {
		if strings.Contains(got, bad) {
			t.Fatalf("secret leaked: %s", got)
		}
	}
	if !strings.Contains(got, "включи свет") {
		t.Fatalf("text lost: %s", got)
	}
}

func TestEngineShortPromptReplacesAssistantPrompt(t *testing.T) {
	var got []llm.Message
	e := Engine{ShortPrompt: "коротко", LLM: completionFunc(func(_ context.Context, m []llm.Message, structured bool) (string, error) {
		got = m
		return "<think>x</think> Певица.", nil
	})}
	r, err := e.Fallback(t.Context(), "кто такая Алла Пугачёва")
	if err != nil || r.Answer != "Певица." || len(got) != 2 || got[0].Content != "коротко" {
		t.Fatalf("r=%+v err=%v msgs=%v", r, err, got)
	}
}

func TestEngineShortPromptStripsModelAddress(t *testing.T) {
	var got []llm.Message
	e := Engine{ShortPrompt: "коротко", StripPrefixes: DefaultStripPrefixes(), LLM: completionFunc(func(_ context.Context, m []llm.Message, structured bool) (string, error) {
		got = m
		return "Из-за рассеяния света.", nil
	})}
	if _, err := e.Fallback(t.Context(), "Алиса спроси нейросеть почему небо голубое"); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[1].Content != "почему небо голубое" {
		t.Fatalf("user message=%q", got[len(got)-1].Content)
	}
}
