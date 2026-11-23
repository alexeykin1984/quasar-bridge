package bridge

import (
	"context"
	"testing"
)

func TestMusicAssistantArtistRouting(t *testing.T) {
	var artist string
	engine := &Engine{PlayArtist: func(_ context.Context, name string) error {
		artist = name
		return nil
	}}
	for _, text := range []string{"Алиса, включи мою музыку Alphaville", "включи мою музыку альфавиль"} {
		ctx := t.Context()
		decision := engine.Decide(ctx, text)
		if decision.Route != "music" || decision.Source != "music_assistant" {
			t.Fatalf("decision=%+v", decision)
		}
		result, err := engine.ResolveDecision(ctx, text, decision)
		if err != nil || !result.silent || artist != "Alphaville" {
			t.Fatalf("result=%+v artist=%q err=%v", result, artist, err)
		}
	}
	for _, text := range []string{"включи музыку Alphaville", "включи мою музыку", "включи мою музыку https://example.com"} {
		if got := engine.Decide(t.Context(), text); got.Source == "music_assistant" {
			t.Fatalf("unexpected decision for %q", text)
		}
	}
	if got := (&Engine{}).Decide(t.Context(), "включи мою музыку Alphaville"); got.Source == "music_assistant" {
		t.Fatal("unconfigured speaker used Music Assistant")
	}
}

func TestMusicAssistantPrefixesReload(t *testing.T) {
	var query string
	engine := &Engine{PlayArtist: func(_ context.Context, name string) error {
		query = name
		return nil
	}}
	cfg := DefaultRoutingConfig()
	rule, err := MusicAssistantPrefixRule([]string{"поставь мою", "поставь мою музыку"})
	if err != nil {
		t.Fatal(err)
	}
	cfg.Rules = []RoutingRule{rule}
	if err := engine.SetRouting(cfg); err != nil {
		t.Fatal(err)
	}
	text := "Алиса, поставь мою музыку Ария Там высоко"
	decision := engine.Decide(t.Context(), text)
	if decision.Source != "music_assistant" {
		t.Fatalf("decision = %+v", decision)
	}
	cfg.Rules = nil
	if err := engine.SetRouting(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.ResolveDecision(t.Context(), text, decision); err != nil || query != "Ария Там высоко" {
		t.Fatalf("query = %q, err = %v", query, err)
	}
	if got := engine.Decide(t.Context(), text); got.Source == "music_assistant" {
		t.Fatalf("disabled route still matched: %+v", got)
	}
}
