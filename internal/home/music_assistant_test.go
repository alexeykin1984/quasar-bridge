package home

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

func TestPlayMusicAssistant(t *testing.T) {
	status := http.StatusOK
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/services/music_assistant/play_media" || r.Header.Get("Authorization") != "Bearer test-token" {
			t.Error("unexpected service request")
		}
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil ||
			body["entity_id"] != "media_player.airplay_alisa_roditeli" ||
			body["media_id"] != "Alphaville" || body["media_type"] != "artist" || body["enqueue"] != "replace" {
			t.Errorf("body=%v err=%v", body, err)
		}
		w.WriteHeader(status)
	}))
	defer server.Close()
	a := &Assist{URL: server.URL, Token: "test-token"}
	if err := a.PlayMusicAssistant(t.Context(), "media_player.airplay_alisa_roditeli", "Alphaville"); err != nil {
		t.Fatal(err)
	}
	status = http.StatusServiceUnavailable
	if err := a.PlayMusicAssistant(t.Context(), "media_player.airplay_alisa_roditeli", "Alphaville"); err == nil {
		t.Fatal("accepted failed service call")
	}
}

func TestPlayMusicAssistantFallsBackToTrack(t *testing.T) {
	var mediaTypes []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil ||
			body["media_id"] != "Кино" {
			t.Errorf("body=%v err=%v", body, err)
		}
		mediaTypes = append(mediaTypes, body["media_type"])
		if body["media_type"] == "artist" {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]string{"message": "There is nothing to play here."})
		}
	}))
	defer server.Close()
	a := &Assist{URL: server.URL, Token: "test-token"}
	if err := a.PlayMusicAssistant(t.Context(), "media_player.speaker", "Кино"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(mediaTypes, []string{"artist", "track"}) {
		t.Fatalf("media types = %v", mediaTypes)
	}
}

func TestPlayMusicAssistantResolvesArtistAndTrack(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/template":
			w.Write([]byte("test-entry"))
		case "/api/services/music_assistant/search":
			w.Write([]byte(`{"service_response":{"artists":[{"name":"Ария","uri":"test://artist/1"}],"tracks":[{"name":"Там высоко","uri":"test://track/2","artists":[{"name":"Другой исполнитель"}]},{"name":"Там высоко","uri":"test://track/3","artists":[{"name":"Ария"}]}]}}`))
		case "/api/services/music_assistant/play_media":
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil ||
				body["media_type"] != "track" || body["media_id"] != "test://track/3" {
				t.Errorf("body=%v err=%v", body, err)
			}
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	a := &Assist{URL: server.URL, Token: "test-token"}
	if err := a.PlayMusicAssistant(t.Context(), "media_player.speaker", "Ария, там высоко"); err != nil {
		t.Fatal(err)
	}
}

func TestControlMusicAssistantPlayback(t *testing.T) {
	for _, tc := range []struct{ state, action, service string }{
		{"playing", "next", "media_next_track"},
		{"playing", "stop", "media_stop"},
		{"playing", "pause", "media_pause"},
		{"idle", "pause", ""},
		{"paused", "stop", "media_stop"},
		{"idle", "stop", ""},
	} {
		t.Run(tc.state+"/"+tc.action, func(t *testing.T) {
			called := make(chan string, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/states/media_player.speaker":
					json.NewEncoder(w).Encode(map[string]string{"state": tc.state})
				case "/api/services/media_player/" + tc.service:
					var body map[string]string
					json.NewDecoder(r.Body).Decode(&body)
					called <- body["entity_id"]
				default:
					t.Error("unexpected service request")
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			a := &Assist{URL: server.URL, Token: "test-token"}
			handled, err := a.ControlMusicAssistantPlayback(t.Context(), "media_player.speaker", tc.action)
			if err != nil || handled != (tc.service != "") {
				t.Fatalf("handled=%v err=%v", handled, err)
			}
			select {
			case target := <-called:
				if !handled || target != "media_player.speaker" {
					t.Fatalf("unexpected command target %q", target)
				}
			default:
				if handled {
					t.Fatal("playback command missing")
				}
			}
		})
	}
}
