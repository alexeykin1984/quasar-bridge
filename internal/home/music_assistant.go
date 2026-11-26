package home

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode"
)

var errMusicAssistantNoPlayableMedia = errors.New("Music Assistant found no playable media")

// PlayMusicAssistant resolves multiword queries before playing a track or artist.
func (a *Assist) PlayMusicAssistant(ctx context.Context, player, query string) error {
	values := map[string]string{
		"entity_id":  player,
		"media_id":   query,
		"media_type": "artist",
		"enqueue":    "replace",
	}
	if len(strings.Fields(query)) > 1 {
		uri, mediaType, err := a.findMusicAssistantMedia(ctx, player, query)
		if err != nil {
			return err
		}
		values["media_id"], values["media_type"] = uri, mediaType
		return a.callMusicPlayerService(ctx, "music_assistant/play_media", values)
	}
	err := a.callMusicPlayerService(ctx, "music_assistant/play_media", values)
	if !errors.Is(err, errMusicAssistantNoPlayableMedia) {
		return err
	}
	values["media_type"] = "track"
	return a.callMusicPlayerService(ctx, "music_assistant/play_media", values)
}

type musicAssistantMatch struct {
	Name    string `json:"name"`
	URI     string `json:"uri"`
	Artists []struct {
		Name string `json:"name"`
	} `json:"artists"`
}

type musicAssistantMatches struct {
	Tracks  []musicAssistantMatch `json:"tracks"`
	Artists []musicAssistantMatch `json:"artists"`
}

func normalizeMusicQuery(query string) string {
	return strings.Join(strings.FieldsFunc(strings.ReplaceAll(strings.ToLower(query), "ё", "е"), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}), " ")
}

func (matches musicAssistantMatches) resolve(query string) (uri, mediaType string) {
	query = normalizeMusicQuery(query)
	for _, track := range matches.Tracks {
		if track.URI == "" {
			continue
		}
		for _, artist := range track.Artists {
			if normalizeMusicQuery(artist.Name+" "+track.Name) == query ||
				normalizeMusicQuery(track.Name+" "+artist.Name) == query {
				return track.URI, "track"
			}
		}
	}
	for _, artist := range matches.Artists {
		if artist.URI != "" && normalizeMusicQuery(artist.Name) == query {
			return artist.URI, "artist"
		}
	}
	for _, track := range matches.Tracks {
		if track.URI != "" && normalizeMusicQuery(track.Name) == query {
			return track.URI, "track"
		}
	}
	return "", ""
}

func (a *Assist) findMusicAssistantMedia(ctx context.Context, player, query string) (uri, mediaType string, err error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	base := strings.TrimRight(a.URL, "/") + "/api/"
	template, _ := json.Marshal(map[string]string{
		"template": fmt.Sprintf("{{ config_entry_id(%q) or '' }}", player),
	})
	resp, err := a.musicPlayerRequest(ctx, http.MethodPost, base+"template", template)
	if err != nil {
		return "", "", err
	}
	entry, err := io.ReadAll(io.LimitReader(resp.Body, 256))
	resp.Body.Close()
	entryID := strings.TrimSpace(string(entry))
	if err != nil || resp.StatusCode != http.StatusOK || entryID == "" {
		return "", "", errors.New("Music Assistant configuration entry unavailable")
	}

	data, _ := json.Marshal(struct {
		EntryID    string   `json:"config_entry_id"`
		Name       string   `json:"name"`
		MediaTypes []string `json:"media_type"`
	}{entryID, query, []string{"track", "artist"}})
	resp, err = a.musicPlayerRequest(ctx, http.MethodPost, base+"services/music_assistant/search?return_response", data)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("Music Assistant search returned HTTP %d", resp.StatusCode)
	}
	var result struct {
		Matches musicAssistantMatches `json:"service_response"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&result); err != nil {
		return "", "", fmt.Errorf("invalid Music Assistant search response: %w", err)
	}
	uri, mediaType = result.Matches.resolve(query)
	if uri == "" {
		return "", "", errMusicAssistantNoPlayableMedia
	}
	return uri, mediaType, nil
}

// ControlMusicAssistantPlayback handles a transport command when MA owns an active queue.
func (a *Assist) ControlMusicAssistantPlayback(ctx context.Context, player, direction string) (bool, error) {
	var service string
	switch direction {
	case "next":
		service = "media_player/media_next_track"
	case "previous":
		service = "media_player/media_previous_track"
	case "stop":
		service = "media_player/media_stop"
	case "pause":
		service = "media_player/media_pause"
	default:
		return false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	state, err := a.musicPlayerState(ctx, player)
	if err != nil {
		return false, nil
	}
	switch state {
	case "playing", "paused", "buffering":
		return true, a.callMusicPlayerService(ctx, service, map[string]string{"entity_id": player})
	default:
		return false, nil
	}
}

// WaitForMusicAssistantPlayer allows discovery to catch up after AirPlay starts.
func (a *Assist) WaitForMusicAssistantPlayer(ctx context.Context, player string) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		state, err := a.musicPlayerState(ctx, player)
		if err != nil {
			return fmt.Errorf("check Music Assistant player: %w", err)
		}
		if state != "" && state != "unavailable" && state != "unknown" {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for Music Assistant player: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

func (a *Assist) musicPlayerState(ctx context.Context, player string) (string, error) {
	endpoint := strings.TrimRight(a.URL, "/") + "/api/states/" + player
	resp, err := a.musicPlayerRequest(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("Home Assistant player state returned HTTP %d", resp.StatusCode)
	}
	var state struct {
		State string `json:"state"`
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&state)
	return state.State, err
}

func (a *Assist) callMusicPlayerService(ctx context.Context, service string, values map[string]string) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	data, err := json.Marshal(values)
	if err != nil {
		return err
	}
	endpoint := strings.TrimRight(a.URL, "/") + "/api/services/" + service
	resp, err := a.musicPlayerRequest(ctx, http.MethodPost, endpoint, data)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		if service == "music_assistant/play_media" && resp.StatusCode == http.StatusInternalServerError {
			var body struct {
				Message string `json:"message"`
			}
			if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body) == nil {
				if body.Message == "There is nothing to play here." ||
					(strings.HasPrefix(body.Message, "Could not resolve ") &&
						strings.HasSuffix(body.Message, " to playable media item")) {
					return errMusicAssistantNoPlayableMedia
				}
			}
		}
		return fmt.Errorf("Music Assistant returned HTTP %d", resp.StatusCode)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	return nil
}

func (a *Assist) musicPlayerRequest(ctx context.Context, method, endpoint string, data []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("invalid Home Assistant URL for Music Assistant")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+a.Token)
	client := a.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("Music Assistant request failed: %w", unwrapURL(err))
	}
	return resp, nil
}
