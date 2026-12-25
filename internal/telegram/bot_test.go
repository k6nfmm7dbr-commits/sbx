package telegram

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type tp struct{}

func (tp) Command(context.Context, string) (string, error) { return "safe", nil }
func TestNoTokenDoesNotStart(t *testing.T) {
	if New(Config{}, tp{}) != nil {
		t.Fatal("started without token")
	}
}
func TestAllowlistAndCommands(t *testing.T) {
	updatesCh := make(chan struct{}, 1)
	sentCh := make(chan struct{}, 1)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "getUpdates") {
			select {
			case updatesCh <- struct{}{}:
			default:
			}
			w.Write([]byte(`{"ok":true,"result":[{"update_id":1,"message":{"chat":{"id":7},"text":"/status"}},{"update_id":2,"message":{"chat":{"id":8},"text":"/status"}}]}`))
			return
		}
		sentCh <- struct{}{}
		w.Write([]byte(`{"ok":true,"result":{}}`))
	}))
	defer s.Close()
	b := New(Config{Token: "x", AllowedIDs: map[int64]struct{}{7: {}}}, tp{})
	b.base = s.URL + "/"
	ctx, c := context.WithCancel(context.Background())
	b.Start(ctx)
	select {
	case <-updatesCh:
	case <-time.After(time.Second):
		t.Fatal("updates timed out")
	}
	select {
	case <-sentCh:
	case <-time.After(time.Second):
		t.Fatal("allowed reply timed out")
	}
	c()
}
