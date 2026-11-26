package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestESPHomeSettingsShareConfigurationCatalog(t *testing.T) {
	t.Setenv("QUASAR_ESPHOME_SETTINGS_HOST", "192.0.2.15")
	t.Setenv("QUASAR_LLM_MODEL", "managed-model")
	control := configurationFixture(t, `{"llm_model":"file-model","llm_base_url":"https://private.example/v1?api_key=private-key"}`)
	settings := esphomeSettings(control)
	if settings == nil || settings.Host.String() != "192.0.2.15" {
		t.Fatal("ESPHome settings did not use the configured HA address")
	}
	entries, err := settings.List(t.Context())
	if err != nil || len(entries) != len(voiceSettings) {
		t.Fatalf("settings: %d, error: %v", len(entries), err)
	}
	for _, entry := range entries {
		if entry.Label == "" || entry.Label == entry.Path {
			t.Fatalf("missing readable label for %s", entry.Path)
		}
		if entry.Path == "assistant_tools.play_sound" && entry.Label != "Воспроизведение звука" {
			t.Fatalf("unexpected playback label: %q", entry.Label)
		}
		if entry.Path == "llm_model" && (entry.Writable || entry.Value != "managed-model") {
			t.Fatalf("model must reflect its environment override: %+v", entry)
		}
	}
	data, err := settings.Execute(t.Context(), "get", "")
	if err != nil || bytes.Contains(data, []byte("private-key")) {
		t.Fatalf("catalog read error or secret exposed: %v", err)
	}
	if err := settings.Change(t.Context(), "routing.classifier.timeout_ms", "3000"); err != nil {
		t.Fatal(err)
	}
	rule := `{"routing.rules":[{"name":"long","route":"yandex","match":{"contains_any":["` + strings.Repeat("x", 500) + `"]}}]}`
	if _, err := settings.Execute(t.Context(), "set", rule); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.Execute(t.Context(), "reload", ""); err != nil {
		t.Fatal(err)
	}
	data, err = settings.Execute(t.Context(), "get", "routing.rules")
	if err != nil || !bytes.Contains(data, []byte(strings.Repeat("x", 500))) {
		t.Fatalf("long rule was not preserved: %v", err)
	}
	if _, err := settings.Execute(t.Context(), "set", `{"llm_base_url":"https://example.invalid"}`); err == nil {
		t.Fatal("ESPHome accepted an unlisted setting")
	}
}
