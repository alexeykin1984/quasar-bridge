package esphome

import (
	"encoding/json"
	"log/slog"
	"os"

	"google.golang.org/protobuf/encoding/protowire"
)

const (
	msgListSelect                  = 52
	msgSelectState                 = 53
	msgSelectCommand               = 54
	keyQuietSound           uint32 = 0x5142000B
	defaultQuietSoundOption        = "Из настроек колонки"
)

var quietSoundOptions = []struct{ label, id string }{
	{defaultQuietSoundOption, ""},
	{"Щелчок выключателя", "alice-sounds-things-switch-1.opus"},
	{"Короткий сигнал", "alice-sounds-game-ping-1.opus"},
	{"8-битная монета", "alice-sounds-game-8-bit-coin-1.opus"},
	{"Колокольчик", "alice-sounds-things-bell-1.opus"},
	{"Победа", "alice-sounds-game-win-2.opus"},
}

func quietSoundID(label string) (string, bool) {
	for _, option := range quietSoundOptions {
		if option.label == label {
			return option.id, true
		}
	}
	return "", false
}

// QuietSound returns the saved override for Assist.
func (s *Server) QuietSound() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, _ := quietSoundID(s.quietSound)
	return id
}

func quietSoundEntity() []byte {
	b := appendString(nil, 1, "quiet_sound")
	b = appendFixed(b, 2, keyQuietSound)
	b = appendString(b, 3, "Звук подтверждения")
	b = appendString(b, 5, "mdi:music-note")
	for _, option := range quietSoundOptions {
		b = appendString(b, 6, option.label)
	}
	return frame(msgListSelect, appendUint(b, 8, entityCategoryConfig))
}

func quietSoundState(label string) []byte {
	if label == "" {
		label = defaultQuietSoundOption
	}
	return frame(msgSelectState, appendString(appendFixed(nil, 1, keyQuietSound), 2, label))
}

func (s *Server) selectQuietSound(payload []byte) {
	if !s.cfg.QuietSound {
		return
	}
	var key uint32
	var label string
	for len(payload) > 0 {
		num, typ, n := protowire.ConsumeTag(payload)
		if n < 0 {
			return
		}
		payload = payload[n:]
		switch {
		case num == 1 && typ == protowire.Fixed32Type:
			key, n = protowire.ConsumeFixed32(payload)
		case num == 2 && typ == protowire.BytesType:
			label, n = protowire.ConsumeString(payload)
		default:
			n = protowire.ConsumeFieldValue(num, typ, payload)
		}
		if n < 0 {
			return
		}
		payload = payload[n:]
	}
	id, ok := quietSoundID(label)
	if key != keyQuietSound || !ok {
		return
	}

	s.mu.Lock()
	s.quietSound = label
	s.saveSettings()
	if s.OnQuietSound != nil {
		s.OnQuietSound(id)
	}
	conns := s.subscribers()
	s.mu.Unlock()
	state := quietSoundState(label)
	for _, c := range conns {
		c.send(state)
	}
}

// saveSettings is called with s.mu held.
func (s *Server) saveSettings() {
	if s.cfg.StatePath == "" {
		return
	}
	data, err := json.Marshal(persisted{Quiet: s.quiet, Home: s.home, QuietSound: s.quietSound})
	if err == nil {
		tmp := s.cfg.StatePath + ".tmp"
		if err = os.WriteFile(tmp, data, 0o600); err == nil {
			err = os.Rename(tmp, s.cfg.StatePath)
		}
	}
	if err != nil {
		slog.Warn("cannot save esphome settings", "error", err)
	}
}
