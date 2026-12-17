package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

const parabolOAuthScopes = "users:read teams:read teams:write meetings:read meetings:write tasks:write templates:read"

const (
	oauthClientKey        = "oauth_client"
	oauthHTTPTimeout      = 15 * time.Second
	maxOAuthResponseBytes = 1 << 20
)

var errNotConnected = errors.New("not connected to Parabol")

type registeredOAuthClient struct {
	ParabolURL  string `json:"parabolUrl"`
	RedirectURI string `json:"redirectUri"`
	ClientID    string `json:"clientId"`
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
	Error        string `json:"error"`
}

func oauthHTTPClient() *http.Client {
	return &http.Client{Timeout: oauthHTTPTimeout}
}

func (p *Plugin) ensureOAuthClient(parabolURL, redirectURI string) (string, error) {
	var storedClient registeredOAuthClient
	found, err := p.kvGetJSON(oauthClientKey, &storedClient)
	if err != nil {
		return "", err
	}
	if found && storedClient.ClientID != "" && storedClient.ParabolURL == parabolURL && storedClient.RedirectURI == redirectURI {
		return storedClient.ClientID, nil
	}
	clientID, err := registerOAuthClient(parabolURL, redirectURI)
	if err != nil {
		return "", err
	}
	newClient := registeredOAuthClient{ParabolURL: parabolURL, RedirectURI: redirectURI, ClientID: clientID}
	if err := p.kvSetJSON(oauthClientKey, newClient, 0); err != nil {
		return "", err
	}
	return clientID, nil
}

func registerOAuthClient(parabolURL, redirectURI string) (string, error) {
	requestBody, err := json.Marshal(map[string]any{
		"client_name":                "Mattermost",
		"redirect_uris":              []string{redirectURI},
		"token_endpoint_auth_method": "none",
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
	})
	if err != nil {
		return "", err
	}
	res, err := oauthHTTPClient().Post(parabolURL+"/oauth/register", "application/json", bytes.NewReader(requestBody))
	if err != nil {
		return "", err
	}
	defer func() { _ = res.Body.Close() }()
	responseBody, err := io.ReadAll(io.LimitReader(res.Body, maxOAuthResponseBytes))
	if err != nil {
		return "", err
	}
	if res.StatusCode != http.StatusCreated {
		return "", fmt.Errorf("client registration returned %d: %s", res.StatusCode, responseBody)
	}
	var registration struct {
		ClientID string `json:"client_id"`
	}
	if err := json.Unmarshal(responseBody, &registration); err != nil {
		return "", err
	}
	if registration.ClientID == "" {
		return "", errors.New("client registration returned no client_id")
	}
	return registration.ClientID, nil
}

func requestTokens(parabolURL string, form url.Values) (*tokenResponse, error) {
	res, err := oauthHTTPClient().PostForm(parabolURL+"/oauth/token", form)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	var tokens tokenResponse
	if err := json.NewDecoder(io.LimitReader(res.Body, maxOAuthResponseBytes)).Decode(&tokens); err != nil {
		return nil, fmt.Errorf("token endpoint returned %d: %w", res.StatusCode, err)
	}
	if res.StatusCode != http.StatusOK {
		if tokens.Error == "invalid_grant" || tokens.Error == "invalid_client" {
			return nil, errNotConnected
		}
		return nil, fmt.Errorf("token endpoint returned %d: %s", res.StatusCode, tokens.Error)
	}
	if tokens.AccessToken == "" || tokens.RefreshToken == "" {
		return nil, errors.New("token endpoint returned no tokens")
	}
	return &tokens, nil
}
