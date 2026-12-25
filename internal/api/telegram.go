package api

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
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
	id, ok := telegramInitDataUser(raw, s.cfg.TelegramBotToken, time.Now())
	if !ok {
		return 0, false
	}
	_, allowed := s.cfg.TelegramAllowedIDs[id]
	return id, allowed
}

// jsonUnmarshal is a variable to keep the verifier easy to unit test without network dependencies.
var jsonUnmarshal = func(data []byte, v any) error { return json.Unmarshal(data, v) }
