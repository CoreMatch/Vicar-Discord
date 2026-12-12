package discord

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/CoreMatch/Vicar/bridge"
	dg "github.com/bwmarrin/discordgo"
)

func TestMessageAdmission(t *testing.T) {
	a := Adapter{id: "7"}
	m := dg.Message{GuildID: "1", ChannelID: "2", ID: "3", Author: &dg.User{ID: "4"}, Content: "<@!7> question", Mentions: []*dg.User{{ID: "7"}}, Type: dg.MessageTypeReply, MessageReference: &dg.MessageReference{MessageID: "5"}}
	e, ok := a.event(&m)
	if !ok || !e.Mentioned || !e.Quoted || e.Reference != "5" || e.Sender != "4" || e.Content != "question" || e.Group != "2" {
		t.Fatal(e)
	}
	m.Mentions = nil
	if e, _ := a.event(&m); e.Mentioned {
		t.Fatal("unverified mention")
	}
	for _, change := range []func(*dg.Message){
		func(m *dg.Message) { m.GuildID = "" },
		func(m *dg.Message) { m.Author = &dg.User{ID: "7", Bot: true} },
		func(m *dg.Message) { m.Attachments = []*dg.MessageAttachment{{}} },
		func(m *dg.Message) { m.WebhookID = "8" },
		func(m *dg.Message) { m.MessageReference = &dg.MessageReference{ChannelID: "99"} },
	} {
		copy := m
		change(&copy)
		if _, ok := a.event(&copy); ok {
			t.Fatal("unexpected admission")
		}
	}
}

func TestButtonIdentity(t *testing.T) {
	a := Adapter{id: "7"}
	var i dg.Interaction
	if err := json.Unmarshal([]byte(`{"id":"9","type":3,"guild_id":"1","channel_id":"2","member":{"user":{"id":"3"}},"message":{"id":"4","author":{"id":"7"}},"data":{"component_type":2,"custom_id":"vicar:bind"}}`), &i); err != nil {
		t.Fatal(err)
	}
	e, ok := a.action(&i)
	if !ok || e.Sender != "3" || e.ID != "4:9" || e.Content != "/vicar bind" {
		t.Fatal(e)
	}
	i.Data = dg.MessageComponentInteractionData{ComponentType: dg.ButtonComponent, CustomID: "vicar:unlink"}
	if _, ok := a.action(&i); ok {
		t.Fatal("arbitrary command admitted")
	}
}

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestREST(t *testing.T) {
	s, err := dg.New("Bot test")
	if err != nil {
		t.Fatal(err)
	}
	s.ShouldRetryOnRateLimit = false
	s.MaxRestRetries = 0
	a := Adapter{session: s}
	attempts := 0
	s.Client = &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
		attempts++
		if !strings.HasSuffix(r.URL.Path, "/channels/2/messages") {
			t.Error(r.URL.Path)
		}
		code, body := 200, `{"id":"15"}`
		if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
			if err := r.ParseMultipartForm(1 << 20); err != nil || len(r.MultipartForm.File) != 1 {
				t.Error("missing gif")
			}
		} else {
			var msg struct {
				Content    string
				Components json.RawMessage
				Ref        *dg.MessageReference       `json:"message_reference"`
				Mentions   *dg.MessageAllowedMentions `json:"allowed_mentions"`
			}
			if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
				t.Fatal(err)
			}
			if msg.Mentions == nil || len(msg.Mentions.Parse) != 0 || msg.Mentions.RepliedUser {
				t.Error("unsafe mentions")
			}
			switch msg.Content {
			case "@everyone":
				if msg.Ref == nil || msg.Ref.MessageID != "4" {
					t.Error(msg)
				}
			case "denied":
				code = 403
			case "limited":
				code, body = 429, `{"retry_after":1.5}`
			case "gateway":
				code = 502
			default:
				if !strings.Contains(string(msg.Components), "vicar:skin") || !strings.Contains(msg.Content, "/vicar confirm") {
					t.Error(msg)
				}
			}
		}
		return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
	ctx := t.Context()
	d, id := a.SendReferencedReply(ctx, bridge.Event{Group: "2", ID: "4:9"}, "@everyone")
	if d.Status != "delivered" || id != "15" {
		t.Fatal(d, id)
	}
	if d := a.SendGIF(ctx, "2", []byte("GIF"), "4", "caption"); d.Status != "delivered" {
		t.Fatal(d)
	}
	panel := bridge.Panel{Rows: [][]bridge.Button{{{ID: "skin", Enter: true}, {ID: "confirm", Command: "confirm "}}}}
	if d := a.SendPanel(ctx, "2", panel, "4"); d.Status != "delivered" {
		t.Fatal(d)
	}
	for text, want := range map[string]string{"denied": "failed", "limited": "retry", "gateway": "unknown"} {
		if d := a.Send(ctx, "2", text, ""); d.Status != want || text == "limited" && d.RetryAfter != 1500*time.Millisecond {
			t.Fatal(d)
		}
	}
	if attempts != 6 {
		t.Fatal("unexpected retry", attempts)
	}
}
