package line

import (
	"context"
	"errors"
	"fmt"
	"net/http"
)

// Read-only calls a deployment self-check (preflight) makes to prove that
// the access token works, that LINE delivers webhooks to the expected URL,
// and that the people bound to the bot can be reached. None of them sends a
// message or changes a setting.

// BotInfo identifies the bot the channel access token belongs to.
type BotInfo struct {
	// UserID is the bot's own LINE user ID.
	UserID string
	// BasicID is the bot's basic ID ("@..."), what people search for to add
	// it as a friend.
	BasicID string
	// DisplayName is the bot's display name.
	DisplayName string
}

// WebhookInfo is the channel's webhook setting as LINE has it.
type WebhookInfo struct {
	// Endpoint is the configured webhook URL ("" when none is set).
	Endpoint string
	// Active reports whether LINE sends webhook events to Endpoint.
	Active bool
}

// ErrNotFriend is wrapped by FriendName when LINE answers 404 for a user's
// profile: the user has not added the bot as a friend, has blocked it, or
// the user ID is wrong (for example one issued under another provider).
var ErrNotFriend = errors.New("line: user is not a friend of the bot (not added, blocked, or unknown user ID)")

// BotInfo returns the identity of the bot (GET /v2/bot/info). A failure
// carries the HTTP status in an *APIError; 401 means the access token is
// invalid or revoked.
func (a *Adapter) BotInfo(ctx context.Context) (BotInfo, error) {
	client, err := a.api(ctx)
	if err != nil {
		return BotInfo{}, err
	}
	res, info, err := client.GetBotInfoWithHttpInfo()
	if err != nil {
		return BotInfo{}, newAPIError("bot info", res, err)
	}
	return BotInfo{UserID: info.UserId, BasicID: info.BasicId, DisplayName: info.DisplayName}, nil
}

// WebhookInfo returns the channel's webhook endpoint setting
// (GET /v2/bot/channel/webhook/endpoint). A failure carries the HTTP status
// in an *APIError.
func (a *Adapter) WebhookInfo(ctx context.Context) (WebhookInfo, error) {
	client, err := a.api(ctx)
	if err != nil {
		return WebhookInfo{}, err
	}
	res, info, err := client.GetWebhookEndpointWithHttpInfo()
	if err != nil {
		return WebhookInfo{}, newAPIError("webhook info", res, err)
	}
	return WebhookInfo{Endpoint: info.Endpoint, Active: info.Active}, nil
}

// FriendName returns the display name of the LINE user userID
// (GET /v2/bot/profile/{userId}). LINE only answers for users who added the
// bot as a friend and have not blocked it; its 404 is returned as an
// *APIError (status 404) that also wraps ErrNotFriend. Other failures carry
// their HTTP status in an *APIError.
func (a *Adapter) FriendName(ctx context.Context, userID string) (string, error) {
	if userID == "" {
		return "", errors.New("line: friend name: empty user ID")
	}
	client, err := a.api(ctx)
	if err != nil {
		return "", err
	}
	res, profile, err := client.GetProfileWithHttpInfo(userID)
	if err != nil {
		if res != nil && res.StatusCode == http.StatusNotFound {
			err = fmt.Errorf("%w: %w", ErrNotFriend, err)
		}
		return "", newAPIError("profile", res, err)
	}
	return profile.DisplayName, nil
}
