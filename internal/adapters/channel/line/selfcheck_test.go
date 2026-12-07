package line

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

const (
	botInfoPath     = "/v2/bot/info"
	webhookInfoPath = "/v2/bot/channel/webhook/endpoint"
	profilePath     = "/v2/bot/profile/" + testUserID
)

func TestBotInfo(t *testing.T) {
	a, rec := newAPIServer(t, func(path string) (int, string) {
		if path != botInfoPath {
			return http.StatusNotFound, `{}`
		}
		return http.StatusOK, `{"userId":"Ubot","basicId":"@123abcde","displayName":"小助理","chatMode":"bot","markAsReadMode":"auto","futureField":1}`
	})
	got, err := a.BotInfo(context.Background())
	if err != nil {
		t.Fatalf("BotInfo: %v", err)
	}
	if want := (BotInfo{UserID: "Ubot", BasicID: "@123abcde", DisplayName: "小助理"}); got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	reqs := rec.Requests()
	if len(reqs) != 1 || reqs[0].Method != http.MethodGet || reqs[0].Path != botInfoPath {
		t.Fatalf("requests = %+v", reqs)
	}
	if got := reqs[0].Header.Get("Authorization"); got != "Bearer "+testToken {
		t.Fatalf("Authorization = %q", got)
	}
}

func TestBotInfoUnauthorized(t *testing.T) {
	a, _ := newAPIServer(t, func(string) (int, string) {
		return http.StatusUnauthorized, `{"message":"Authentication failed"}`
	})
	_, err := a.BotInfo(context.Background())
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusUnauthorized {
		t.Fatalf("err = %v, want an APIError with HTTP 401", err)
	}
}

func TestWebhookInfo(t *testing.T) {
	for _, active := range []bool{true, false} {
		body := `{"endpoint":"https://example.com/webhooks/line","active":false}`
		if active {
			body = `{"endpoint":"https://example.com/webhooks/line","active":true}`
		}
		a, rec := newAPIServer(t, func(path string) (int, string) {
			if path != webhookInfoPath {
				return http.StatusNotFound, `{}`
			}
			return http.StatusOK, body
		})
		got, err := a.WebhookInfo(context.Background())
		if err != nil {
			t.Fatalf("WebhookInfo: %v", err)
		}
		if want := (WebhookInfo{Endpoint: "https://example.com/webhooks/line", Active: active}); got != want {
			t.Fatalf("got %+v, want %+v", got, want)
		}
		if reqs := rec.Requests(); len(reqs) != 1 || reqs[0].Method != http.MethodGet {
			t.Fatalf("requests = %+v", reqs)
		}
	}
}

func TestWebhookInfoError(t *testing.T) {
	a, _ := newAPIServer(t, func(string) (int, string) {
		return http.StatusInternalServerError, `{"message":"oops"}`
	})
	_, err := a.WebhookInfo(context.Background())
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusInternalServerError || apiErr.Op != "webhook info" {
		t.Fatalf("err = %v, want a webhook info APIError with HTTP 500", err)
	}
}

func TestFriendName(t *testing.T) {
	a, rec := newAPIServer(t, func(path string) (int, string) {
		if path != profilePath {
			return http.StatusNotFound, `{"message":"Not found"}`
		}
		return http.StatusOK, `{"displayName":"王老闆","userId":"` + testUserID + `","language":"zh-TW"}`
	})
	name, err := a.FriendName(context.Background(), testUserID)
	if err != nil || name != "王老闆" {
		t.Fatalf("FriendName = %q, %v", name, err)
	}
	if reqs := rec.Requests(); len(reqs) != 1 || reqs[0].Method != http.MethodGet || reqs[0].Path != profilePath {
		t.Fatalf("requests = %+v", reqs)
	}
}

func TestFriendNameNotFriend(t *testing.T) {
	a, _ := newAPIServer(t, func(string) (int, string) {
		return http.StatusNotFound, `{"message":"Not found"}`
	})
	_, err := a.FriendName(context.Background(), testUserID)
	if !errors.Is(err, ErrNotFriend) {
		t.Fatalf("err = %v, want ErrNotFriend", err)
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusNotFound {
		t.Fatalf("err = %v, want an APIError with HTTP 404", err)
	}
}

func TestFriendNameOtherErrors(t *testing.T) {
	a, _ := newAPIServer(t, func(string) (int, string) {
		return http.StatusTooManyRequests, `{"message":"slow down"}`
	})
	_, err := a.FriendName(context.Background(), testUserID)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("err = %v, want an APIError with HTTP 429", err)
	}
	if errors.Is(err, ErrNotFriend) {
		t.Fatalf("429 reported as ErrNotFriend: %v", err)
	}
	if _, err := a.FriendName(context.Background(), ""); err == nil {
		t.Fatal("empty user ID accepted")
	}

	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	down := newTestAdapter(t, func(c *Config) { c.APIEndpoint = url })
	_, err = down.FriendName(context.Background(), testUserID)
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 0 || errors.Is(err, ErrNotFriend) {
		t.Fatalf("err = %v, want an APIError without status", err)
	}
}
