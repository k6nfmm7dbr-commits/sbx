package api

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/url"
	"strconv"
	"testing"
	"time"
)

func makeTelegramInitData(t *testing.T, token string, id int64, ts int64) string {
	t.Helper()
	q := url.Values{"auth_date": {strconv.FormatInt(ts, 10)}, "user": {`{"id":` + strconv.FormatInt(id, 10) + `}`}}
	data := "auth_date=" + q.Get("auth_date") + "\nuser=" + q.Get("user")
	seed := hmac.New(sha256.New, []byte("WebAppData"))
	seed.Write([]byte(token))
	mac := hmac.New(sha256.New, seed.Sum(nil))
	mac.Write([]byte(data))
	q.Set("hash", hex.EncodeToString(mac.Sum(nil)))
	return q.Encode()
}
func TestTelegramInitDataUser(t *testing.T) {
	now := time.Unix(1700000000, 0)
	raw := makeTelegramInitData(t, "bot-token", 42, now.Unix())
	if id, ok := telegramInitDataUser(raw, "bot-token", now); !ok || id != 42 {
		t.Fatalf("valid initData rejected: %d %v", id, ok)
	}
	for _, mutate := range []string{"bad", raw + "x"} {
		if _, ok := telegramInitDataUser(mutate, "bot-token", now); ok {
			t.Fatalf("accepted malformed initData %q", mutate)
		}
	}
	if _, ok := telegramInitDataUser(makeTelegramInitData(t, "bot-token", 42, now.Unix()-86401), "bot-token", now); ok {
		t.Fatal("accepted expired initData")
	}
}
