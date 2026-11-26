package main

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"net/netip"
	"net/url"
	"os"
	"strings"

	"quasarbridge/internal/esphome"
)

func esphomeSettings(control *configurationControl) *esphome.Settings {
	if control == nil {
		return nil
	}
	host := os.Getenv("QUASAR_ESPHOME_SETTINGS_HOST")
	if host == "" {
		endpoint, _ := url.Parse(os.Getenv("QUASAR_HOME_ASSIST_URL"))
		if endpoint != nil {
			host = endpoint.Hostname()
		}
	}
	address, err := netip.ParseAddr(host)
	if err != nil {
		if host != "" {
			slog.Warn("ESPHome settings require the Home Assistant source IP in QUASAR_ESPHOME_SETTINGS_HOST")
		}
		return nil
	}
	return &esphome.Settings{
		Host: address,
		List: func(ctx context.Context) ([]esphome.Setting, error) {
			data, err := control.Get(ctx, "")
			if err != nil {
				return nil, err
			}
			entries := data.(configurationCatalog).Settings
			out := make([]esphome.Setting, 0, len(entries))
			for _, entry := range entries {
				raw := entry.Effective
				value := string(raw)
				isBool := value == "true" || value == "false" || strings.HasPrefix(entry.Description, "Логическое")
				if isStringSetting(entry) {
					_ = json.Unmarshal(raw, &value)
				}
				out = append(out, esphome.Setting{Path: entry.Path, Label: entry.Label, Value: value, Boolean: isBool, Writable: entry.Writable})
			}
			return out, nil
		},
		Execute: func(ctx context.Context, op, payload string) ([]byte, error) {
			var data any
			var err error
			switch op {
			case "get":
				data, err = control.Get(ctx, strings.TrimSpace(payload))
			case "set":
				var changes map[string]jsontext.Value
				if json.Unmarshal([]byte(payload), &changes) != nil {
					return nil, errors.New("payload должен быть JSON-объектом с путями настроек")
				}
				data, err = control.Set(ctx, changes)
			case "reload", "restart":
				data, err = control.Apply(ctx, op)
			default:
				return nil, errors.New("Доступные операции: get, set, reload, restart")
			}
			if err != nil {
				return nil, err
			}
			return json.Marshal(data)
		},
		Change: func(ctx context.Context, path, value string) error {
			data, err := control.Get(ctx, path)
			if err != nil {
				return err
			}
			entry := data.(configurationCatalog).Settings[0]
			raw := []byte(value)
			if isStringSetting(entry) {
				raw, err = json.Marshal(value)
				if err != nil {
					return err
				}
			}
			_, err = control.Set(ctx, map[string]jsontext.Value{path: raw})
			return err
		},
	}
}

func isStringSetting(entry configurationEntry) bool {
	return len(entry.Effective) > 0 && entry.Effective[0] == '"'
}
