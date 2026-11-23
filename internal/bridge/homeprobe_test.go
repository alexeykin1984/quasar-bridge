package bridge

import (
	"context"
	"testing"
)

func TestHomeProbeRoutesKnownCommands(t *testing.T) {
	e := &Engine{Home: homeFunc(func(context.Context, string) (string, error) { return "ok", nil })}
	cfg := DefaultRoutingConfig()
	off := false
	cfg.Classifier.Enabled = &off
	cfg.DefaultRoute = "yandex"
	if err := e.SetRouting(cfg); err != nil {
		t.Fatal(err)
	}
	e.HomeProbe = func(_ context.Context, text string) string {
		if text == "включи чайник" {
			return text
		}
		return ""
	}
	if d := e.Decide(t.Context(), "включи чайник"); d.Route != "home" || d.Source != "home_match" {
		t.Fatalf("known command not routed home: %+v", d)
	}
	if d := e.Decide(t.Context(), "расскажи анекдот"); d.Route != "yandex" {
		t.Fatalf("unknown phrase left default route: %+v", d)
	}
	// rules still win: the probe is not asked for matched phrases
	e.HomeProbe = func(context.Context, string) string { t.Fatal("probe asked"); return "" }
	if d := e.Decide(t.Context(), "какая погода"); d.Route != "yandex" {
		t.Fatalf("rule lost: %+v", d)
	}
	cfg.HomeProbeEnabled = false
	if err := e.SetRouting(cfg); err != nil {
		t.Fatal(err)
	}
	if d := e.Decide(t.Context(), "включи чайник"); d.Route != "yandex" {
		t.Fatalf("disabled probe still used: %+v", d)
	}
	cfg.HomeProbeEnabled = true
	if err := e.SetRouting(cfg); err != nil {
		t.Fatal(err)
	}
	e.HomeProbe = func(_ context.Context, text string) string { return text }
	e.HomeOff.Store(true)
	if d := e.Decide(t.Context(), "включи чайник"); d.Route != "yandex" {
		t.Fatalf("home switch off ignored: %+v", d)
	}
}
