package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRoutingClassifierEnvDisablesClassifier(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	os.WriteFile(path, []byte(`{"mode":"observe"}`), 0o600)
	t.Setenv("QUASAR_ROUTING_CLASSIFIER", "0")
	cfg, err := readConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Routing.ClassifierEnabled() || cfg.Routing.DefaultDestination() != "yandex" || len(cfg.Routing.Rules) == 0 {
		t.Fatalf("classifier=%v default=%q rules=%d", cfg.Routing.ClassifierEnabled(), cfg.Routing.DefaultDestination(), len(cfg.Routing.Rules))
	}
}
