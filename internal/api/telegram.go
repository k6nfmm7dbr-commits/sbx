package api

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/k6nfmm7dbr-commits/sbx/internal/config"
)

// telegramInitDataUser validates Telegram WebApp initData and returns user ID.
func telegramInitDataUser(raw, botToken string, now time.Time) (int64, bool) {
	if raw == "" || botToken == "" {
		return 0, false
	}
	q, err := url.ParseQuery(raw)
	if err != nil {
		return 0, false
	}
	got := q.Get("hash")
	if len(got) != 64 {
		return 0, false
	}
	q.Del("hash")
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for i, k := range keys {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(q.Get(k))
	}
	secretMAC := hmac.New(sha256.New, []byte("WebAppData"))
	secretMAC.Write([]byte(botToken))
	mac := hmac.New(sha256.New, secretMAC.Sum(nil))
	mac.Write([]byte(b.String()))
	expected := mac.Sum(nil)
	provided, err := hex.DecodeString(got)
	if err != nil || !hmac.Equal(provided, expected) {
		return 0, false
	}
	ts, err := strconv.ParseInt(q.Get("auth_date"), 10, 64)
	if err != nil || ts <= 0 || now.Unix()-ts > 24*60*60 || ts-now.Unix() > 60 {
		return 0, false
	}
	var user struct {
		ID int64 `json:"id"`
	}
	if err := jsonUnmarshal([]byte(q.Get("user")), &user); err != nil || user.ID <= 0 {
		return 0, false
	}
	return user.ID, true
}

func (s *Server) telegramAuthorized(r *http.Request) (int64, bool) {
	raw := r.Header.Get("X-Telegram-Init-Data")
	if raw == "" {
		auth := r.Header.Get("Authorization")
		for _, prefix := range []string{"Telegram ", "TMA "} {
			if strings.HasPrefix(auth, prefix) {
				raw = strings.TrimSpace(strings.TrimPrefix(auth, prefix))
				break
			}
		}
	}
	cfg := s.telegramConfig()
	id, ok := telegramInitDataUser(raw, cfg.token, time.Now())
	if !ok {
		return 0, false
	}
	_, allowed := cfg.ids[id]
	return id, allowed
}

// jsonUnmarshal is a variable to keep the verifier easy to unit test without network dependencies.
var jsonUnmarshal = func(data []byte, v any) error { return json.Unmarshal(data, v) }

type telegramSnapshot struct {
	token string
	ids   map[int64]struct{}
}

func (s *Server) telegramConfig() telegramSnapshot {
	s.telegramMu.RLock()
	defer s.telegramMu.RUnlock()
	if s.telegramState != nil {
		return *s.telegramState
	}
	return telegramSnapshot{s.cfg.TelegramBotToken, s.cfg.TelegramAllowedIDs}
}

// SetTelegramReload registers a synchronous callback for successful saves.
// The callback owns its IDs and must not re-enter Telegram configuration methods.
func (s *Server) SetTelegramReload(fn func(token string, ids map[int64]struct{})) {
	s.telegramMu.Lock()
	defer s.telegramMu.Unlock()
	s.telegramReload = fn
}

func (s *Server) saveTelegram(token string, ids []int64) (bool, error) {
	s.telegramMu.Lock()
	defer s.telegramMu.Unlock()
	token, err := config.SaveTelegram(token, ids)
	if err != nil {
		return false, err
	}
	allowed := make(map[int64]struct{}, len(ids))
	for _, id := range ids {
		allowed[id] = struct{}{}
	}
	s.telegramState = &telegramSnapshot{token, allowed}
	if s.telegramReload != nil {
		s.telegramReload(token, maps.Clone(allowed))
	}
	return token != "", nil
}

func checkTelegram(ctx context.Context, token string) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.telegram.org/bot"+url.PathEscape(token)+"/getMe", nil)
	if err != nil {
		return false
	}
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	var result struct {
		OK bool `json:"ok"`
	}
	return resp.StatusCode == 200 && json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&result) == nil && result.OK
}
