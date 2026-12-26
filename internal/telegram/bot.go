package telegram

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Config struct {
	Token      string
	AllowedIDs map[int64]struct{}
}
type Provider interface {
	Command(context.Context, string) (string, error)
}
type Bot struct {
	cfg    Config
	p      Provider
	client *http.Client
	base   string
	wg     sync.WaitGroup
}

func New(cfg Config, p Provider) *Bot {
	if strings.TrimSpace(cfg.Token) == "" {
		return nil
	}
	cfg.AllowedIDs = maps.Clone(cfg.AllowedIDs)
	return &Bot{cfg: cfg, p: p, client: &http.Client{Timeout: 40 * time.Second}, base: "https://api.telegram.org/bot" + cfg.Token + "/"}
}
func (b *Bot) Start(ctx context.Context) {
	if b == nil {
		return
	}
	b.wg.Add(1)
	go b.poll(ctx)
	if provider, ok := b.p.(interface {
		ForwardAlerts(context.Context) []string
	}); ok {
		b.wg.Add(1)
		go func() {
			defer b.wg.Done()
			ticker := time.NewTicker(30 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					for _, text := range provider.ForwardAlerts(ctx) {
						for id := range b.cfg.AllowedIDs {
							if ctx.Err() != nil {
								return
							}
							if id > 0 {
								_, _ = b.call(ctx, "sendMessage", url.Values{"chat_id": {strconv.FormatInt(id, 10)}, "text": {text}})
							}
						}
					}
				}
			}
		}()
	}
}
func (b *Bot) Wait() {
	if b != nil {
		b.wg.Wait()
	}
}

type update struct {
	UpdateID int64 `json:"update_id"`
	Message  *struct {
		Chat struct {
			ID int64 `json:"id"`
		} `json:"chat"`
		Text string `json:"text"`
	} `json:"message"`
}
type response struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result"`
}

func (b *Bot) call(ctx context.Context, method string, vals url.Values) (json.RawMessage, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.base+method, strings.NewReader(vals.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r, err := b.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer r.Body.Close()
	var x response
	if err = json.NewDecoder(r.Body).Decode(&x); err != nil {
		return nil, err
	}
	if !x.OK {
		return nil, fmt.Errorf("telegram %s failed", method)
	}
	return x.Result, nil
}
func (b *Bot) poll(ctx context.Context) {
	defer b.wg.Done()
	var off int64
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		v := url.Values{"timeout": {"25"}, "limit": {"100"}}
		if off > 0 {
			v.Set("offset", strconv.FormatInt(off, 10))
		}
		raw, err := b.call(ctx, "getUpdates", v)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Second):
			}
			continue
		}
		var us []update
		if json.Unmarshal(raw, &us) != nil {
			continue
		}
		for _, u := range us {
			if ctx.Err() != nil {
				return
			}
			if u.UpdateID >= off {
				off = u.UpdateID + 1
			}
			if u.Message == nil {
				continue
			}
			if _, ok := b.cfg.AllowedIDs[u.Message.Chat.ID]; !ok {
				continue
			}
			text := strings.TrimSpace(u.Message.Text)
			if !strings.HasPrefix(text, "/") {
				continue
			}
			cmd := strings.ToLower(strings.Fields(text)[0])
			cmd = strings.Split(cmd, "@")[0]
			out := ""
			switch cmd {
			case "/start", "/help":
				out = "只读机器人\n/status 状态\n/nodes 节点\n/traffic 流量\n/forward 转发统计\n/help 帮助"
			case "/status", "/nodes", "/traffic", "/forward":
				out, err = b.p.Command(ctx, strings.TrimPrefix(cmd, "/"))
				if err != nil {
					out = "暂时无法读取状态"
					slog.Warn("telegram readonly command", "err", err)
				}
			default:
				out = "未知命令，请使用 /help"
			}
			if len(out) > 3900 {
				if chars := []rune(out); len(chars) > 3900 {
					out = string(chars[:3900])
				}
			}
			if ctx.Err() != nil {
				return
			}
			_, _ = b.call(ctx, "sendMessage", url.Values{"chat_id": {strconv.FormatInt(u.Message.Chat.ID, 10)}, "text": {out}})
		}
	}
}
