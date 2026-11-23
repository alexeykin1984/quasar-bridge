package home

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
)

// Handler is the subset of Controller used as a fallback for Assist.
type Handler interface {
	Handle(context.Context, string) (string, error)
}

// Assist sends home commands to the Home Assistant conversation API
// (/api/conversation/process). With the built-in agent the text is matched
// against Assist sentence templates, without an LLM. When Assist does not
// recognise the phrase and Fallback is set, the request goes to Fallback
// (the MCP + LLM controller).
//
// Token is a Home Assistant long-lived access token: never log it.
type Assist struct {
	URL      string // Home Assistant base URL, e.g. http://homeassistant.local:8123
	Token    string
	AgentID  string // empty = HA default agent
	Language string
	// DeviceID is the HA device of this speaker; Assist uses its area for
	// commands without a room («включи свет»).
	DeviceID string
	// Quiet replaces the spoken confirmation of a performed action with a
	// sound from the Alice TTS library. Answers to questions are still spoken.
	Quiet bool
	// QuietSound is the Alice library sound ID; empty = DefaultQuietSound.
	QuietSound    string
	soundOverride atomic.Pointer[string]
	quiet         atomic.Pointer[bool] // runtime override of Quiet (ESPHome switch)
	// Matcher returns the nearest known command sentence (speech-to-phrase
	// templates) for text Assist did not understand, or "".
	Matcher  func(ctx context.Context, text string) string
	HTTP     *http.Client
	Fallback Handler
}

type noFallbackKey struct{}
type textConfirmationKey struct{}

// WithTextConfirmation keeps the Home Assistant answer in text-only sessions.
func WithTextConfirmation(ctx context.Context) context.Context {
	return context.WithValue(ctx, textConfirmationKey{}, true)
}

// WithoutFallback disables the MCP/LLM fallback for this request (offline:
// a minute-long LLM attempt is worse than an immediate «не поняла»).
func WithoutFallback(ctx context.Context) context.Context {
	return context.WithValue(ctx, noFallbackKey{}, true)
}

// SetQuiet switches quiet confirmations at runtime.
func (a *Assist) SetQuiet(v bool) { a.quiet.Store(&v) }

// IsQuiet reports the effective quiet mode.
func (a *Assist) IsQuiet() bool {
	if v := a.quiet.Load(); v != nil {
		return *v
	}
	return a.Quiet
}

// DefaultQuietSound is a light-switch click from the Alice sound library.
const DefaultQuietSound = "alice-sounds-things-switch-1.opus"

var aliceSound = regexp.MustCompile(`^alice-sounds-[a-z0-9-]+\.opus$`)

// Yandex ASR sometimes keeps the wake word («Алиса выключи свет»); Assist
// does not understand it with that prefix.
var wakeWord = regexp.MustCompile(`(?i)^\s*(?:алиса|яндекс)[\s,.!?-]+`)

// SetQuietSound selects a confirmation sound. Empty restores the configured sound.
func (a *Assist) SetQuietSound(sound string) { a.soundOverride.Store(&sound) }

func (a *Assist) quietSound() string {
	if sound := a.soundOverride.Load(); sound != nil && aliceSound.MatchString(*sound) {
		return *sound
	}
	if aliceSound.MatchString(a.QuietSound) {
		return a.QuietSound
	}
	return DefaultQuietSound
}

// ErrAssistNoMatch means Assist did not understand the request.
var ErrAssistNoMatch = errors.New("assist: no intent match")

// ErrAssistFailed means Assist matched the request but failed internally
// (codes failed_to_handle / unknown); its speech is a raw error, not for TTS.
var ErrAssistFailed = errors.New("assist: failed to handle")

const assistFailedSpeech = "Home Assistant не смог выполнить команду."

type assistResponse struct {
	Response struct {
		ResponseType string `json:"response_type"`
		Speech       struct {
			Plain struct {
				Speech string `json:"speech"`
			} `json:"plain"`
		} `json:"speech"`
		Data struct {
			Code string `json:"code"`
		} `json:"data"`
	} `json:"response"`
}

func (a *Assist) Handle(ctx context.Context, text string) (string, error) {
	answer, done, err := a.process(ctx, text)
	if errors.Is(err, ErrAssistNoMatch) && a.Matcher != nil {
		if near := a.Matcher(ctx, wakeWord.ReplaceAllString(text, "")); near != "" && !strings.EqualFold(near, text) {
			slog.Info("assist: retry with the nearest known command", "from_bytes", len(text), "to_bytes", len(near))
			if a2, d2, e2 := a.process(ctx, near); !errors.Is(e2, ErrAssistNoMatch) {
				answer, done, err = a2, d2, e2
			}
		}
	}
	textConfirmation, _ := ctx.Value(textConfirmationKey{}).(bool)
	if err == nil && done && a.IsQuiet() && !textConfirmation {
		return `<speaker audio="` + a.quietSound() + `">`, nil
	}
	noFallback, _ := ctx.Value(noFallbackKey{}).(bool)
	if (errors.Is(err, ErrAssistNoMatch) || errors.Is(err, ErrAssistFailed)) && a.Fallback != nil && !noFallback {
		slog.Info("assist did not handle the request, falling back to MCP controller", "reason", err)
		return a.Fallback.Handle(ctx, text)
	}
	if errors.Is(err, ErrAssistFailed) {
		// Speak a short notice instead of HA's internal error text.
		return assistFailedSpeech, nil
	}
	if errors.Is(err, ErrAssistNoMatch) {
		// No fallback: HA's own explanation is fine to speak.
		if answer == "" {
			answer = "Не поняла команду для умного дома."
		}
		return answer, nil
	}
	return answer, err
}

// Process runs one Assist request. On a non-matching phrase it returns
// HA's spoken answer together with ErrAssistNoMatch.
func (a *Assist) Process(ctx context.Context, text string) (string, error) {
	answer, _, err := a.process(ctx, text)
	return answer, err
}

// process also reports whether HA performed an action (response_type action_done).
func (a *Assist) process(ctx context.Context, text string) (string, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if stripped := wakeWord.ReplaceAllString(text, ""); strings.TrimSpace(stripped) != "" {
		text = stripped
	}
	body := map[string]string{"text": text}
	if a.Language != "" {
		body["language"] = a.Language
	}
	if a.AgentID != "" {
		body["agent_id"] = a.AgentID
	}
	if a.DeviceID != "" {
		body["device_id"] = a.DeviceID
	}
	data, err := json.Marshal(body)
	if err != nil {
		return "", false, err
	}
	endpoint := strings.TrimRight(a.URL, "/") + "/api/conversation/process"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(data))
	if err != nil {
		return "", false, errors.New("invalid Home Assistant Assist URL")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+a.Token)
	client := a.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", false, fmt.Errorf("Home Assistant Assist request failed: %w", unwrapURL(err))
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", false, err
	}
	if resp.StatusCode != http.StatusOK {
		return "", false, fmt.Errorf("Home Assistant Assist HTTP %d", resp.StatusCode)
	}
	var r assistResponse
	if err := json.Unmarshal(raw, &r); err != nil {
		return "", false, errors.New("Home Assistant Assist: invalid response")
	}
	speech := strings.TrimSpace(r.Response.Speech.Plain.Speech)
	if r.Response.ResponseType == "error" {
		switch r.Response.Data.Code {
		case "no_intent_match", "no_valid_targets":
			// Phrase or device name not recognised (Russian Assist is weak
			// with inflected names): let the MCP controller try.
			return speech, false, ErrAssistNoMatch
		case "failed_to_handle", "unknown":
			return "", false, ErrAssistFailed
		}
	}
	if speech == "" {
		speech = "Готово."
	}
	return speech, r.Response.ResponseType == "action_done", nil
}

// unwrapURL drops the request URL from transport errors (it is not secret,
// but keeps logs short and consistent with the MCP client).
func unwrapURL(err error) error {
	var ue interface{ Unwrap() error }
	if errors.As(err, &ue) {
		if inner := ue.Unwrap(); inner != nil {
			return inner
		}
	}
	return err
}
