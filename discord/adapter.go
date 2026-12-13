// Package discord implements Vicar group transport over Discord Gateway and REST.
package discord

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"time"

	"github.com/CoreMatch/Vicar-Armorial/bot"
	"github.com/CoreMatch/Vicar/bridge"
	"github.com/CoreMatch/Vicar/bridgeapi"
	dg "github.com/bwmarrin/discordgo"
)

type Adapter struct {
	session *dg.Session
	id      string
	ready   atomic.Bool
}

func New(ctx context.Context, token string) (*Adapter, error) {
	s, err := dg.New("Bot " + token)
	if err != nil {
		return nil, errors.New("invalid Discord token")
	}
	s.Client = bridgeapi.Client(8 * time.Second)
	s.Identify.Intents = dg.IntentsGuildMessages | dg.IntentMessageContent
	s.StateEnabled = false
	s.SyncEvents = true
	s.LogLevel = -1
	// The durable bridge alone decides whether a delivery can be retried.
	s.MaxRestRetries = 0
	s.ShouldRetryOnRateLimit = false
	self, err := s.User("@me", dg.WithContext(ctx))
	if err != nil || self == nil || !self.Bot || self.ID == "" {
		return nil, errors.New("Discord bot identity check failed")
	}
	return &Adapter{session: s, id: self.ID}, nil
}
func (*Adapter) Name() string       { return "discord" }
func (a *Adapter) Instance() string { return "discord:" + a.id }
func (a *Adapter) Ready() bool      { return a.ready.Load() }

func (a *Adapter) event(m *dg.Message) (bridge.Event, bool) {
	var e bridge.Event
	if m == nil || m.ID == "" || m.GuildID == "" || m.ChannelID == "" || m.Author == nil || m.Author.Bot || m.Author.ID == "" || m.WebhookID != "" || m.Content == "" ||
		len(m.Attachments)+len(m.StickerItems)+len(m.MessageSnapshots)+len(m.Components) > 0 || m.Poll != nil ||
		(m.Type != dg.MessageTypeDefault && m.Type != dg.MessageTypeReply) {
		return e, false
	}
	e.Group, e.ID, e.Sender = m.ChannelID, m.ID, m.Author.ID
	e.SenderName = m.Author.GlobalName
	if m.Member != nil && m.Member.Nick != "" {
		e.SenderName = m.Member.Nick
	} else if e.SenderName == "" {
		e.SenderName = m.Author.Username
	}
	e.Content = strings.TrimLeft(m.Content, " \t")
	for _, u := range m.Mentions {
		if u == nil || u.ID != a.id {
			continue
		}
		for _, prefix := range []string{"<@" + a.id + ">", "<@!" + a.id + ">"} {
			if text, ok := strings.CutPrefix(e.Content, prefix); ok {
				e.Mentioned = true
				e.Content = strings.TrimLeft(text, " \t")
				break
			}
		}
		break
	}
	if ref := m.MessageReference; ref != nil {
		if ref.Type != dg.MessageReferenceTypeDefault || ref.ChannelID != "" && ref.ChannelID != m.ChannelID {
			return bridge.Event{}, false
		}
		e.Quoted = true
		e.Reference = ref.MessageID
	}
	e.Plain = !e.Quoted
	return e, true
}

func (a *Adapter) action(i *dg.Interaction) (bridge.Event, bool) {
	var e bridge.Event
	if i == nil || i.Type != dg.InteractionMessageComponent || i.ID == "" || i.GuildID == "" || i.ChannelID == "" || i.Member == nil || i.Member.User == nil || i.Member.User.Bot || i.Member.User.ID == "" ||
		i.Message == nil || i.Message.ID == "" || i.Message.Author == nil || i.Message.Author.ID != a.id {
		return e, false
	}
	data, ok := i.Data.(dg.MessageComponentInteractionData)
	if !ok || data.ComponentType != dg.ButtonComponent {
		return e, false
	}
	e.Content = bot.Action(data.CustomID)
	e.ID = i.Message.ID + ":" + i.ID
	e.Sender = i.Member.User.ID
	e.Group = i.ChannelID
	e.Plain = true
	return e, e.Content != ""
}

func (a *Adapter) Run(ctx context.Context, admit func(bridge.Event)) error {
	s := a.session
	s.AddHandler(func(_ *dg.Session, _ *dg.Ready) { a.ready.Store(true) })
	s.AddHandler(func(_ *dg.Session, _ *dg.Resumed) { a.ready.Store(true) })
	s.AddHandler(func(_ *dg.Session, _ *dg.Disconnect) { a.ready.Store(false) })
	s.AddHandler(func(_ *dg.Session, m *dg.MessageCreate) {
		if e, ok := a.event(m.Message); ok {
			admit(e)
		}
	})
	s.AddHandler(func(_ *dg.Session, i *dg.InteractionCreate) {
		if e, ok := a.action(i.Interaction); ok {
			ack, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
			defer cancel()
			_ = s.InteractionRespond(i.Interaction, &dg.InteractionResponse{Type: dg.InteractionResponseDeferredMessageUpdate}, dg.WithContext(ack))
			admit(e)
		}
	})
	if err := s.Open(); err != nil {
		return errors.New("Discord Gateway connection failed, check Message Content Intent")
	}
	<-ctx.Done()
	a.ready.Store(false)
	return s.Close()
}

func delivery(err error) bridge.Delivery {
	var limit *dg.RateLimitError
	if errors.As(err, &limit) {
		return bridge.Delivery{Status: "retry", Code: "delivery_rate_limited", RetryAfter: limit.RetryAfter}
	}
	var api *dg.RESTError
	if errors.As(err, &api) && api.Response != nil {
		switch code := api.Response.StatusCode; {
		case code == 401 || code == 403:
			return bridge.Delivery{Status: "failed", Code: "delivery_denied"}
		case code == 429:
			return bridge.Delivery{Status: "retry", Code: "delivery_rate_limited"}
		case code >= 400 && code < 500 && code != 408:
			return bridge.Delivery{Status: "failed", Code: "delivery_rejected"}
		}
	}
	return bridge.Delivery{Status: "unknown", Code: "delivery_unknown"}
}

func (a *Adapter) send(ctx context.Context, group, reply string, msg *dg.MessageSend) (bridge.Delivery, string) {
	msg.AllowedMentions = &dg.MessageAllowedMentions{Parse: []dg.AllowedMentionType{}}
	if reply != "" {
		original, _, _ := strings.Cut(reply, ":")
		msg.Reference = &dg.MessageReference{ChannelID: group, MessageID: original}
	}
	result, err := a.session.ChannelMessageSendComplex(group, msg, dg.WithContext(ctx))
	if err != nil || result == nil || result.ID == "" {
		return delivery(err), ""
	}
	return bridge.Delivery{Status: "delivered"}, result.ID
}

func (a *Adapter) Send(ctx context.Context, group, text, reply string) bridge.Delivery {
	d, _ := a.send(ctx, group, reply, &dg.MessageSend{Content: text})
	return d
}
func (a *Adapter) SendReferencedReply(ctx context.Context, e bridge.Event, text string) (bridge.Delivery, string) {
	return a.send(ctx, e.Group, e.ID, &dg.MessageSend{Content: text})
}
func (a *Adapter) SendGIF(ctx context.Context, group string, gif []byte, reply, caption string) bridge.Delivery {
	d, _ := a.send(ctx, group, reply, &dg.MessageSend{Content: caption, Files: []*dg.File{{Name: "skin.gif", ContentType: "image/gif", Reader: bytes.NewReader(gif)}}})
	return d
}
func (a *Adapter) SendPanel(ctx context.Context, group string, p bridge.Panel, reply string) bridge.Delivery {
	text, rows := bot.Menu(p)
	msg := &dg.MessageSend{Content: text}
	for _, row := range rows {
		buttons := dg.ActionsRow{}
		for _, b := range row {
			item := dg.Button{Label: b.Label}
			if b.URL != "" {
				item.Style = dg.LinkButton
				item.URL = b.URL
			} else {
				item.Style = dg.PrimaryButton
				item.CustomID = "vicar:" + b.ID
			}
			buttons.Components = append(buttons.Components, item)
		}
		msg.Components = append(msg.Components, buttons)
	}
	d, _ := a.send(ctx, group, reply, msg)
	return d
}
