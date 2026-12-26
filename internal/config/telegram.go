package config

import (
	"fmt"
	"strings"
	"sync"

	"github.com/k6nfmm7dbr-commits/sbx/internal/fsx"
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
	_, err := SaveTelegram(token, ids)
	return err
}

var telegramWriteMu sync.Mutex

// SaveTelegram returns the effective token from the same transaction, even when unchanged.
func SaveTelegram(token string, ids []int64) (string, error) {
	telegramWriteMu.Lock()
	defer telegramWriteMu.Unlock()
	c, err := LoadStrict()
	if err != nil {
		return "", fmt.Errorf("拒绝修改配置: %w", err)
	}
	for _, id := range ids {
		if id <= 0 {
			return "", fmt.Errorf("invalid administrator id")
		}
	}
	raw, _ := c.raw["telegram"].(map[string]any)
	if raw == nil {
		raw = map[string]any{}
		c.raw["telegram"] = raw
	}
	token = strings.TrimSpace(token)
	if token == "" {
		token = c.TelegramBotToken
	} else {
		raw["bot_token"] = token
	}
	raw["allowed_ids"] = append([]int64{}, ids...)
	out, err := fsx.MarshalIndent(c.raw)
	if err != nil {
		return "", err
	}
	if err := fsx.WriteFileAtomic(ConfPath(), append(out, '\n'), 0600); err != nil {
		return "", err
	}
	return token, nil
}
