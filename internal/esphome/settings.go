package esphome

import (
	"context"
	"encoding/json"
	"errors"
	"hash/fnv"
	"net"
	"net/netip"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
)

const (
	msgListSettingsService     = 41
	msgRunSettingsService      = 42
	msgSettingsServiceResponse = 131
	msgListConfigText          = 97
	msgConfigTextState         = 98
	msgConfigTextCommand       = 99
	keySettingsService         = 0x51420010
	keySettingsStatus          = 0x51420011
)

type Setting struct {
	Path     string
	Label    string
	Value    string
	Boolean  bool
	Writable bool
}

type Settings struct {
	Host    netip.Addr
	List    func(context.Context) ([]Setting, error)
	Execute func(context.Context, string, string) ([]byte, error)
	Change  func(context.Context, string, string) error
}

func (s *Server) settingsAllowed(c *conn) bool {
	if s.Settings == nil {
		return false
	}
	peer, ok := c.c.RemoteAddr().(*net.TCPAddr)
	return ok && peer.AddrPort().Addr().Unmap() == s.Settings.Host.Unmap()
}

func settingKey(path string) uint32 {
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(path))
	return hash.Sum32() | 0x80000000
}

func settingEntity(v Setting) []byte {
	b := appendString(nil, 1, "setting_"+strings.ReplaceAll(v.Path, ".", "_"))
	b = appendFixed(b, 2, settingKey(v.Path))
	b = appendString(b, 3, v.Label)
	if !v.Writable {
		return frame(msgListTextSensor, appendUint(b, 7, entityCategoryDiagnostic))
	}
	if v.Boolean {
		return frame(msgListSwitch, appendUint(b, 8, entityCategoryConfig))
	}
	b = appendUint(b, 7, entityCategoryConfig)
	return frame(msgListConfigText, appendUint(b, 9, textSensorLimit))
}

func settingState(v Setting) []byte {
	key := settingKey(v.Path)
	if !v.Writable {
		return textState(key, clip(v.Value))
	}
	if v.Boolean {
		return switchState(key, v.Value == "true")
	}
	b := appendFixed(nil, 1, key)
	if len(v.Value) > textSensorLimit {
		return frame(msgConfigTextState, appendBool(b, 3, true))
	}
	return frame(msgConfigTextState, appendString(b, 2, v.Value))
}

func settingsService() []byte {
	b := appendString(nil, 1, "bridge_config")
	b = appendFixed(b, 2, keySettingsService)
	for _, arg := range []string{"operation", "payload"} {
		b = protowire.AppendTag(b, 3, protowire.BytesType)
		b = protowire.AppendBytes(b, appendUint(appendString(nil, 1, arg), 2, 3))
	}
	return frame(msgListSettingsService, appendUint(b, 4, 2))
}

func settingsStatusEntity() []byte {
	b := appendString(nil, 1, "bridge_config_status")
	b = appendFixed(b, 2, keySettingsStatus)
	b = appendString(b, 3, "Результат изменения настроек")
	return frame(msgListTextSensor, appendUint(b, 7, entityCategoryDiagnostic))
}

func (s *Server) InitializeSettings(ctx context.Context) { s.refreshSettings(ctx, "") }

func (s *Server) RunSettings(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.refreshSettings(ctx, "")
		}
	}
}

func (s *Server) refreshSettings(ctx context.Context, status string) {
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	next, err := s.Settings.List(ctx)
	s.mu.Lock()
	var updates [][]byte
	if err == nil {
		prior := make(map[string]Setting, len(s.settings))
		for _, v := range s.settings {
			prior[v.Path] = v
		}
		for _, v := range next {
			if old, ok := prior[v.Path]; !ok || old != v || status != "" {
				updates = append(updates, settingState(v))
			}
		}
		s.settings = next
	}
	if status != "" {
		s.settingsStatus = clip(status)
		updates = append(updates, textState(keySettingsStatus, s.settingsStatus))
	}
	conns := s.subscribers()
	s.mu.Unlock()
	for _, c := range conns {
		if s.settingsAllowed(c) {
			for _, f := range updates {
				c.send(f)
			}
		}
	}
}

func (s *Server) changeSetting(ctx context.Context, c *conn, key uint32, value string, boolean bool) {
	if !s.settingsAllowed(c) {
		return
	}
	s.mu.Lock()
	var path string
	for _, v := range s.settings {
		if settingKey(v.Path) == key && boolean == v.Boolean && v.Writable {
			path = v.Path
			break
		}
	}
	s.mu.Unlock()
	if path == "" {
		return
	}
	status := "Сохранено"
	if err := s.Settings.Change(ctx, path, value); err != nil {
		status = err.Error()
	}
	s.refreshSettings(ctx, status)
}

func configTextCommand(payload []byte) (key uint32, value string) {
	for len(payload) > 0 {
		field, kind, n := protowire.ConsumeTag(payload)
		if n < 0 {
			break
		}
		payload = payload[n:]
		switch {
		case field == 1 && kind == protowire.Fixed32Type:
			key, n = protowire.ConsumeFixed32(payload)
		case field == 2 && kind == protowire.BytesType:
			value, n = protowire.ConsumeString(payload)
		default:
			n = protowire.ConsumeFieldValue(field, kind, payload)
		}
		if n < 0 {
			return 0, ""
		}
		payload = payload[n:]
	}
	return key, value
}

func (s *Server) runSettingsService(ctx context.Context, c *conn, payload []byte) {
	if !s.settingsAllowed(c) {
		return
	}
	var key, callID uint32
	var args []string
	for len(payload) > 0 {
		field, kind, n := protowire.ConsumeTag(payload)
		if n < 0 {
			return
		}
		payload = payload[n:]
		switch {
		case field == 1 && kind == protowire.Fixed32Type:
			key, n = protowire.ConsumeFixed32(payload)
		case field == 2 && kind == protowire.BytesType:
			var arg []byte
			arg, n = protowire.ConsumeBytes(payload)
			if len(arg) == 0 {
				args = append(args, "")
			} else if arg[0] == byte(4<<3|2) {
				value, size := protowire.ConsumeString(arg[1:])
				if size < 0 || size != len(arg)-1 {
					return
				}
				args = append(args, value)
			} else {
				return
			}
		case field == 3 && kind == protowire.VarintType:
			var value uint64
			value, n = protowire.ConsumeVarint(payload)
			callID = uint32(value)
		default:
			n = protowire.ConsumeFieldValue(field, kind, payload)
		}
		if n < 0 {
			return
		}
		payload = payload[n:]
	}
	if key != keySettingsService || callID == 0 || len(args) != 2 {
		return
	}
	data, err := s.Settings.Execute(ctx, args[0], args[1])
	if len(data) > maxFrame-128 || (err == nil && !json.Valid(data)) {
		err = errors.New("Ответ слишком большой или недоступен. При чтении укажите раздел настроек.")
	}
	b := appendUint(nil, 1, uint64(callID))
	if err != nil {
		b = appendString(b, 3, clip(err.Error()))
	} else {
		b = appendBool(b, 2, true)
		b = protowire.AppendBytes(protowire.AppendTag(b, 4, protowire.BytesType), data)
	}
	c.send(frame(msgSettingsServiceResponse, b))
	if args[0] != "get" {
		status := "Операция выполнена"
		if err != nil {
			status = err.Error()
		}
		s.refreshSettings(ctx, status)
	}
}
