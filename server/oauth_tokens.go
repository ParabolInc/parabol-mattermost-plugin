package main

import (
	"context"
	"errors"
	"net/url"
	"time"

	"github.com/mattermost/mattermost/server/public/model"
)

const (
	accessTokenRefreshMargin = 60 * time.Second
	refreshLockTTLSeconds    = 30
	refreshLockWait          = 20 * time.Second
	refreshLockPollInterval  = 100 * time.Millisecond
)

type userTokens struct {
	ParabolURL   string    `json:"parabolUrl"`
	ClientID     string    `json:"clientId"`
	AccessToken  string    `json:"accessToken"`
	RefreshToken string    `json:"refreshToken"`
	ExpiresAt    time.Time `json:"expiresAt"`
}

func userTokensKey(userID string) string {
	return "oauth_tokens_" + userID
}

func refreshLockKey(userID string) string {
	return "oauth_refresh_lock_" + userID
}

func newUserTokens(parabolURL, clientID string, tokens *tokenResponse) *userTokens {
	return &userTokens{
		ParabolURL:   parabolURL,
		ClientID:     clientID,
		AccessToken:  tokens.AccessToken,
		RefreshToken: tokens.RefreshToken,
		ExpiresAt:    time.Now().Add(time.Duration(tokens.ExpiresIn) * time.Second),
	}
}

func (p *Plugin) loadUserTokens(userID, parabolURL string) (*userTokens, error) {
	var tokens userTokens
	found, err := p.kvGetJSON(userTokensKey(userID), &tokens)
	if err != nil {
		return nil, err
	}
	if !found || tokens.ParabolURL != parabolURL {
		return nil, nil
	}
	return &tokens, nil
}

func (p *Plugin) storeUserTokens(userID string, tokens *userTokens) error {
	return p.kvSetJSON(userTokensKey(userID), tokens, 0)
}

func isAccessTokenFresh(tokens *userTokens) bool {
	return time.Now().Add(accessTokenRefreshMargin).Before(tokens.ExpiresAt)
}

func (p *Plugin) accessToken(ctx context.Context, userID string) (string, error) {
	parabolURL := p.getConfiguration().ParabolURL
	tokens, err := p.loadUserTokens(userID, parabolURL)
	if err != nil {
		return "", err
	}
	if tokens == nil {
		return "", errNotConnected
	}
	if isAccessTokenFresh(tokens) {
		return tokens.AccessToken, nil
	}

	unlock, err := p.lockRefresh(ctx, userID)
	if err != nil {
		return "", err
	}
	defer unlock()

	tokens, err = p.loadUserTokens(userID, parabolURL)
	if err != nil {
		return "", err
	}
	if tokens == nil {
		return "", errNotConnected
	}
	if isAccessTokenFresh(tokens) {
		return tokens.AccessToken, nil
	}

	refreshedTokens, err := requestTokens(parabolURL, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {tokens.RefreshToken},
		"client_id":     {tokens.ClientID},
	})
	if errors.Is(err, errNotConnected) {
		if deleteErr := p.kvDelete(userTokensKey(userID)); deleteErr != nil {
			return "", deleteErr
		}
		return "", errNotConnected
	}
	if err != nil {
		return "", err
	}
	nextTokens := newUserTokens(parabolURL, tokens.ClientID, refreshedTokens)
	if err := p.storeUserTokens(userID, nextTokens); err != nil {
		return "", err
	}
	return nextTokens.AccessToken, nil
}

// The lock is shared by every node in the cluster: Parabol revokes the whole grant when a
// rotated refresh token is reused after its grace period.
func (p *Plugin) lockRefresh(ctx context.Context, userID string) (func(), error) {
	key := refreshLockKey(userID)
	lockOwner, err := randomToken(16)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(refreshLockWait)
	for {
		acquired, appErr := p.API.KVSetWithOptions(key, []byte(lockOwner), model.PluginKVSetOptions{
			Atomic:          true,
			ExpireInSeconds: refreshLockTTLSeconds,
		})
		if appErr != nil {
			return nil, appErr
		}
		if acquired {
			return func() {
				if _, appErr := p.API.KVCompareAndDelete(key, []byte(lockOwner)); appErr != nil {
					p.API.LogWarn("Failed to release the token refresh lock", "err", appErr.Error())
				}
			}, nil
		}
		if time.Now().After(deadline) {
			return nil, errors.New("timed out waiting for another token refresh")
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(refreshLockPollInterval):
		}
	}
}
