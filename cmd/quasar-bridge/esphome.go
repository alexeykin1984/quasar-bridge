package main

import (
	"bytes"
	"context"
	stdjson "encoding/json"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"quasarbridge/internal/bridge"
	"quasarbridge/internal/esphome"
	"quasarbridge/internal/home"
	"quasarbridge/internal/update"
)

// startESPHome serves the ESPHome Native API when QUASAR_ESPHOME_LISTEN is set
// (e.g. ":6053"). Switches: «Тихий режим» → assist quiet confirmations,
// «Умный дом через HA» → home route on/off (off sends home commands to Yandex).
func startESPHome(ctx context.Context, configuration *configurationControl, enabled bool, assist *home.Assist, engine *bridge.Engine) *esphome.Server {
	listen := os.Getenv("QUASAR_ESPHOME_LISTEN")
	if !enabled || listen == "" {
		return nil
	}
	mac := strings.ToUpper(os.Getenv("QUASAR_ESPHOME_MAC"))
	if mac == "" {
		mac = esphome.InterfaceMAC()
	}
	tail := strings.ToLower(strings.ReplaceAll(mac, ":", ""))
	if len(tail) > 6 {
		tail = tail[len(tail)-6:]
	}
	name := os.Getenv("QUASAR_ESPHOME_NAME")
	if name == "" {
		name = "quasar-bridge-" + tail
	}
	friendly := os.Getenv("QUASAR_ESPHOME_FRIENDLY_NAME")
	if friendly == "" {
		friendly = "Quasar Bridge"
	}
	dir := os.Getenv("QUASAR_DATA_DIR")
	if dir == "" {
		dir, _ = os.Getwd()
	}
	version := strings.TrimPrefix(update.Version, "v")
	if version == "dev" || version == "" {
		version = "0.8.2"
	}
	cfg := esphome.Config{
		Name:         name,
		FriendlyName: friendly,
		MAC:          mac,
		Model:        "Yandex Station + quasar-bridge",
		Version:      version + "-assist",
		Area:         os.Getenv("QUASAR_ESPHOME_AREA"),
		StatePath:    filepath.Join(dir, "esphome-state.json"),
		QuietSound:   assist != nil,
	}
	srv := esphome.New(cfg, assist != nil && assist.IsQuiet(), true)
	srv.Settings = esphomeSettings(configuration)
	if srv.Settings != nil {
		srv.InitializeSettings(ctx)
		go srv.RunSettings(ctx)
	}
	// Apply saved switch states, then keep them in sync.
	if assist != nil {
		assist.SetQuiet(srv.Quiet())
		assist.SetQuietSound(srv.QuietSound())
		srv.OnQuietSound = assist.SetQuietSound
	}
	engine.HomeOff.Store(!srv.Home())
	srv.OnQuiet = func(v bool) {
		if assist != nil {
			assist.SetQuiet(v)
		}
	}
	srv.OnHome = func(v bool) { engine.HomeOff.Store(!v) }
	go func() {
		if err := srv.Serve(ctx, listen); err != nil {
			slog.Error("esphome api stopped", "error", err)
		}
	}()
	if os.Getenv("QUASAR_ESPHOME_MDNS") != "0" {
		_, portText, _ := net.SplitHostPort(listen)
		port, _ := strconv.Atoi(portText)
		if port > 0 {
			if stop, err := srv.Advertise(port); err != nil {
				slog.Warn("esphome mdns disabled", "error", err)
			} else {
				go func() { <-ctx.Done(); stop() }()
			}
		}
	}
	return srv
}

func monitorESPHome(ctx context.Context, server *esphome.Server, proxy *bridge.Proxy, helper string, stt *atomic.Pointer[string]) {
	client := &http.Client{Timeout: 2 * time.Second}
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		status := offlineHTTPStatus(ctx, client, helper)
		engine := ""
		if last := stt.Load(); last != nil {
			engine = *last
		}
		server.SetConnectivity(proxy.UpstreamStatus(), status, engine)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func offlineHTTPStatus(ctx context.Context, client *http.Client, helper string) string {
	if helper == "" {
		return "not_configured"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(helper, "/")+"/healthz", nil)
	if err != nil {
		return "unreachable"
	}
	resp, err := client.Do(req)
	if err != nil {
		return "unreachable"
	}
	defer resp.Body.Close()
	var health struct {
		Status string `json:"status"`
	}
	if resp.StatusCode != http.StatusOK || stdjson.NewDecoder(resp.Body).Decode(&health) != nil || health.Status != "ok" {
		return "unhealthy"
	}
	return "http_ok"
}

// helperMatcher asks quasar-offline for the nearest known command sentence
// (speech-to-phrase templates); "" on any error or when nothing is close.
func helperMatcher(base, secret string) func(context.Context, string) string {
	client := &http.Client{Timeout: 2 * time.Second}
	base = strings.TrimRight(base, "/")
	return func(ctx context.Context, text string) string {
		body, _ := stdjson.Marshal(map[string]string{"text": text})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/match", bytes.NewReader(body))
		if err != nil {
			return ""
		}
		req.Header.Set("Content-Type", "application/json")
		if secret != "" {
			req.Header.Set("Authorization", "Bearer "+secret)
		}
		resp, err := client.Do(req)
		if err != nil {
			slog.Warn("command matcher unavailable", "error", err)
			return ""
		}
		defer resp.Body.Close()
		var out struct {
			Text string `json:"text"`
		}
		if resp.StatusCode != http.StatusOK || stdjson.NewDecoder(resp.Body).Decode(&out) != nil {
			return ""
		}
		return out.Text
	}
}
