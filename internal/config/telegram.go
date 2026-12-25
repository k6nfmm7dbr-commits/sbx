package config

import (
	"encoding/json"
	"fmt"
	"github.com/k6nfmm7dbr-commits/sbx/internal/fsx"
	"strings"
)

// TelegramSettings is the panel-safe Telegram configuration view.
type TelegramSettings struct {
	TokenConfigured bool    `json:"token_configured"`
	AllowedIDs      []int64 `json:"allowed_ids"`
}

func TelegramSettingsView() (TelegramSettings, error) {
	c, err := LoadStrict()
	if err != nil {
		return TelegramSettings{}, err
	}
	ids := make([]int64, 0, len(c.TelegramAllowedIDs))
	for id := range c.TelegramAllowedIDs {
		ids = append(ids, id)
	}
	return TelegramSettings{TokenConfigured: c.TelegramBotToken != "", AllowedIDs: ids}, nil
}
func SetTelegram(token string, ids []int64) error {
	c, err := LoadStrict()
	if err != nil {
		return fmt.Errorf("拒绝修改配置: %w", err)
	}
	a := make([]any, 0, len(ids))
	for _, id := range ids {
		if id <= 0 {
			return fmt.Errorf("invalid administrator id")
		}
		a = append(a, json.Number(fmt.Sprint(id)))
	}
	if strings.TrimSpace(token) != "" {
		c.raw["telegram"] = map[string]any{"bot_token": strings.TrimSpace(token), "allowed_ids": a}
	} else {
		old := map[string]any{}
		if v, ok := c.raw["telegram"].(map[string]any); ok {
			old = v
		}
		old["allowed_ids"] = a
		c.raw["telegram"] = old
	}
	out, err := fsx.MarshalIndent(c.raw)
	if err != nil {
		return err
	}
	out = append(out, '\n')
	return fsx.WriteFileAtomic(ConfPath(), out, 0600)
}
