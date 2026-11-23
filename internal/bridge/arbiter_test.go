package bridge

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestArbiterLosesToLouderSpeaker(t *testing.T) {
	var got []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/arbitrate" || r.URL.Query().Get("station") != "Кухня" || r.Header.Get("Authorization") != "Bearer s" {
			http.Error(w, "bad", 400)
			return
		}
		got, _ = io.ReadAll(r.Body)
		w.Write([]byte(`{"won":false,"level":-30.5,"winner":"Родители"}`))
	}))
	defer srv.Close()
	a := NewArbiter(srv.URL, "s", "Кухня")
	a.Max = 50 * time.Millisecond
	c := a.start(context.Background(), "req")
	c.feed([]byte("not ogg audio"))
	won, level, winner := c.decide(context.Background())
	if won || winner != "Родители" || level != -30.5 || string(got) != "not ogg audio" {
		t.Fatalf("won=%v level=%v winner=%q body=%q", won, level, winner, got)
	}
}

func TestArbiterAnswersWhenHelperIsDown(t *testing.T) {
	a := NewArbiter("http://127.0.0.1:1", "", "x")
	c := a.start(context.Background(), "req")
	c.feed([]byte("audio"))
	if won, _, _ := c.decide(context.Background()); !won {
		t.Fatal("a speaker must answer when the arbiter is unreachable")
	}
	c2 := a.start(context.Background(), "req2") // no audio at all
	if won, _, _ := c2.decide(context.Background()); !won {
		t.Fatal("no audio must not silence the speaker")
	}
}
