package discord

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/CoreMatch/Vicar/bridge"
	dg "github.com/bwmarrin/discordgo"
	"github.com/gorilla/websocket"
)

func TestGatewayLifecycle(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upgrader := websocket.Upgrader{}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		conn.WriteMessage(websocket.TextMessage, []byte(`{"op":10,"d":{"heartbeat_interval":45000}}`))
		var identify struct {
			Op int
			D  struct{ Intents dg.Intent }
		}
		if err := conn.ReadJSON(&identify); err != nil || identify.Op != 2 || identify.D.Intents != dg.IntentsGuildMessages|dg.IntentMessageContent {
			t.Error("identify", identify, err)
			return
		}
		conn.WriteMessage(websocket.TextMessage, []byte(`{"op":0,"s":1,"t":"READY","d":{"session_id":"test","user":{"id":"7","bot":true}}}`))
		conn.WriteMessage(websocket.TextMessage, []byte(`{"op":0,"s":2,"t":"MESSAGE_CREATE","d":{"id":"1","guild_id":"2","channel_id":"3","author":{"id":"4"},"content":"/mc status"}}`))
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer server.Close()
	original := http.DefaultTransport
	http.DefaultTransport = transport(func(r *http.Request) (*http.Response, error) {
		body := `{"id":"7","bot":true}`
		if strings.HasSuffix(r.URL.Path, "/gateway") {
			body = `{"url":"` + strings.Replace(server.URL, "http", "ws", 1) + `"}`
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})
	defer func() { http.DefaultTransport = original }()
	a, err := New(ctx, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	received := make(chan bridge.Event, 1)
	err = a.Run(ctx, func(e bridge.Event) {
		if !a.Ready() {
			t.Error("not ready after READY")
		}
		received <- e
		cancel()
	})
	if err != nil || a.Ready() || len(received) != 1 {
		t.Fatal("gateway lifecycle", err)
	}
	if e := <-received; e.Content != "/mc status" || e.Group != "3" || e.Sender != "4" {
		t.Fatal(e)
	}
}
