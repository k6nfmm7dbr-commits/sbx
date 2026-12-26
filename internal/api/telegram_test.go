package api

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/k6nfmm7dbr-commits/sbx/internal/config"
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

func TestTelegramScopeAndReload(t *testing.T) {
	path := t.TempDir() + "/config.json"
	t.Setenv("SBX_CONF", path)
	writeTemp(t, path, `{"telegram":{"bot_token":"old","allowed_ids":[42]}}`)
	cfg := &config.Config{Token: "panel", TelegramBotToken: "old", TelegramAllowedIDs: map[int64]struct{}{42: {}}}
	s, _ := New(cfg, nil, nil, nil)
	raw := makeTelegramInitData(t, "old", 42, time.Now().Unix())
	request := func(method, path, body, origin string, panel bool, want int) string {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if panel {
			r.Header.Set("Authorization", "Bearer panel")
		} else {
			r.Header.Set("X-Telegram-Init-Data", raw)
		}
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: %d, want %d: %s", method, path, w.Code, want, w.Body.String())
		}
		return w.Body.String()
	}
	for _, m := range []string{"GET", "HEAD"} {
		request(m, "/api/telegram/status", "", "", false, 200)
		for _, route := range []string{"/api/nodes", "/api/access", "/api/telegram/config", "/api/summary", "/api/live"} {
			request(m, route, "", "", false, 401)
		}
	}
	const endpoint = "/api/telegram/config"
	calls := 0
	s.SetTelegramReload(func(token string, ids map[int64]struct{}) {
		calls++
		if token != "old" || len(ids) != 1 {
			t.Fatalf("unexpected reload")
		}
		delete(ids, 7)
	})
	request("PUT", endpoint, `{"allowed_ids":[]}`, "https://bad.example", true, 403)
	request("POST", "/api/telegram/test", "", "https://bad.example", true, 403)
	request("POST", "/api/telegram/test", "", "", false, 401)
	request("PUT", endpoint, `{"allowed_ids":[-1]}`, "", true, 400)
	if calls != 0 {
		t.Fatal("reloaded on rejected request")
	}
	body := request("PUT", endpoint, `{"token":"  ","allowed_ids":[7]}`, "", true, 200)
	if calls != 1 || !strings.Contains(body, `"token_configured":true`) {
		t.Fatal(body, calls)
	}
	request("GET", "/api/telegram/status", "", "", false, 401)
	raw = makeTelegramInitData(t, "old", 7, time.Now().Unix())
	request("GET", "/api/telegram/status", "", "", false, 200)
	if _, ok := cfg.TelegramAllowedIDs[42]; !ok {
		t.Fatal("mutated shared config")
	}
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	http.DefaultTransport = telegramTransport(func(r *http.Request) (*http.Response, error) {
		deadline, ok := r.Context().Deadline()
		if !ok || time.Until(deadline) > 5*time.Second || r.URL.Path != "/botold/getMe" {
			t.Fatal("invalid probe or missing timeout")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true}`))}, nil
	})
	request("POST", "/api/telegram/test", "", "", true, 200)
}

type telegramTransport func(*http.Request) (*http.Response, error)

func (f telegramTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestTelegramConcurrentSave(t *testing.T) {
	t.Setenv("SBX_CONF", t.TempDir()+"/config.json")
	s, _ := New(&config.Config{}, nil, nil, nil)
	var last string
	s.SetTelegramReload(func(token string, ids map[int64]struct{}) { last = token })
	var wg sync.WaitGroup
	for i := int64(1); i <= 8; i++ {
		wg.Go(func() {
			if _, err := s.saveTelegram(strconv.FormatInt(i, 10), []int64{i}); err != nil {
				t.Error(err)
			}
			snap := s.telegramConfig()
			for id := range snap.ids {
				if snap.token != strconv.FormatInt(id, 10) {
					t.Error("torn snapshot")
				}
			}
		})
	}
	wg.Wait()
	disk, err := config.LoadStrict()
	if err != nil || last == "" || last != disk.TelegramBotToken || last != s.telegramConfig().token {
		t.Fatal("reload order differs from disk", err)
	}
}
