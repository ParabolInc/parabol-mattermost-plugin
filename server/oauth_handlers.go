package main

import (
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	oauthStateTTL       = 10 * time.Minute
	oauthStateMaxLength = 64
)

var errInvalidOAuthState = errors.New("invalid OAuth state")

type oauthState struct {
	UserID      string    `json:"userId"`
	Verifier    string    `json:"verifier"`
	ParabolURL  string    `json:"parabolUrl"`
	ClientID    string    `json:"clientId"`
	RedirectURI string    `json:"redirectUri"`
	ExpiresAt   time.Time `json:"expiresAt"`
}

var oauthResultPage = template.Must(template.New("oauthResult").Parse(`<!DOCTYPE html>
<html>
<head><meta charset="utf-8"><title>Parabol</title></head>
<body>
<p>{{.Message}}</p>
<script>
{{if .Origin}}if (window.opener) {
  window.opener.postMessage({{.Payload}}, {{.Origin}});
}{{end}}
window.close();
</script>
</body>
</html>
`))

func oauthStateKey(state string) string {
	return "oauth_state_" + state
}

func (p *Plugin) siteURL() string {
	config := p.API.GetConfig()
	if config == nil || config.ServiceSettings.SiteURL == nil {
		return ""
	}
	return strings.TrimSuffix(*config.ServiceSettings.SiteURL, "/")
}

func oauthRedirectURI(siteURL string) string {
	return siteURL + "/plugins/" + manifest.Id + "/oauth/callback"
}

func siteOrigin(siteURL string) string {
	parsedURL, err := url.Parse(siteURL)
	if err != nil || parsedURL.Scheme == "" || parsedURL.Host == "" {
		return ""
	}
	return parsedURL.Scheme + "://" + parsedURL.Host
}

func pkceChallenge(verifier string) string {
	digest := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(digest[:])
}

func (p *Plugin) oauthOnly(handler HTTPHandlerFuncWithContext) HTTPHandlerFuncWithContext {
	return func(c *Context, w http.ResponseWriter, r *http.Request) {
		if p.getConfiguration().authMode() != authModeOAuth {
			writeJSONError(w, http.StatusNotFound, "oauth_disabled")
			return
		}
		handler(c, w, r)
	}
}

func (p *Plugin) writeOAuthResult(w http.ResponseWriter, ok bool) {
	message := "You're connected to Parabol. You can close this window."
	status := http.StatusOK
	if !ok {
		message = "Couldn't connect to Parabol. Close this window and try again."
		status = http.StatusBadRequest
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.WriteHeader(status)
	_ = oauthResultPage.Execute(w, struct {
		Message string
		Payload map[string]any
		Origin  string
	}{Message: message, Payload: map[string]any{"type": "parabol-oauth", "ok": ok}, Origin: siteOrigin(p.siteURL())})
}

func (p *Plugin) startOAuth(c *Context, w http.ResponseWriter, r *http.Request) {
	parabolURL := p.getConfiguration().ParabolURL
	siteURL := p.siteURL()
	if parabolURL == "" || siteURL == "" {
		p.API.LogError("Parabol URL and Mattermost Site URL must both be set to connect to Parabol")
		p.writeOAuthResult(w, false)
		return
	}
	redirectURI := oauthRedirectURI(siteURL)
	clientID, err := p.ensureOAuthClient(parabolURL, redirectURI)
	if err != nil {
		p.API.LogError("Failed to register with Parabol", "err", err.Error())
		p.writeOAuthResult(w, false)
		return
	}
	verifier, err := randomToken(32)
	if err != nil {
		p.writeOAuthResult(w, false)
		return
	}
	state, err := randomToken(32)
	if err != nil {
		p.writeOAuthResult(w, false)
		return
	}
	stateRecord := oauthState{
		UserID:      c.UserID,
		Verifier:    verifier,
		ParabolURL:  parabolURL,
		ClientID:    clientID,
		RedirectURI: redirectURI,
		ExpiresAt:   time.Now().Add(oauthStateTTL),
	}
	if err := p.kvSetJSON(oauthStateKey(state), stateRecord, int64(oauthStateTTL/time.Second)); err != nil {
		p.API.LogError("Failed to store the OAuth state", "err", err.Error())
		p.writeOAuthResult(w, false)
		return
	}
	query := url.Values{
		"client_id":             {clientID},
		"redirect_uri":          {redirectURI},
		"response_type":         {"code"},
		"state":                 {state},
		"code_challenge":        {pkceChallenge(verifier)},
		"code_challenge_method": {"S256"},
		"scope":                 {parabolOAuthScopes},
	}
	http.Redirect(w, r, parabolURL+"/oauth/authorize?"+query.Encode(), http.StatusFound)
}

func (p *Plugin) consumeOAuthState(state, userID string) (*oauthState, error) {
	if state == "" || len(state) > oauthStateMaxLength {
		return nil, errInvalidOAuthState
	}
	var stateRecord oauthState
	found, err := p.kvGetJSON(oauthStateKey(state), &stateRecord)
	if err != nil {
		return nil, err
	}
	if !found || stateRecord.UserID != userID {
		return nil, errInvalidOAuthState
	}
	if err := p.kvDelete(oauthStateKey(state)); err != nil {
		return nil, err
	}
	if time.Now().After(stateRecord.ExpiresAt) {
		return nil, errInvalidOAuthState
	}
	return &stateRecord, nil
}

func (p *Plugin) oauthCallback(c *Context, w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	stateRecord, err := p.consumeOAuthState(query.Get("state"), c.UserID)
	if err != nil {
		p.API.LogWarn("Rejected a Parabol OAuth callback", "err", err.Error())
		p.writeOAuthResult(w, false)
		return
	}
	code := query.Get("code")
	if query.Get("error") != "" || code == "" {
		p.writeOAuthResult(w, false)
		return
	}
	tokens, err := requestTokens(stateRecord.ParabolURL, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {stateRecord.RedirectURI},
		"client_id":     {stateRecord.ClientID},
		"code_verifier": {stateRecord.Verifier},
	})
	if err != nil {
		p.API.LogWarn("Failed to exchange the Parabol authorization code", "err", err.Error())
		p.writeOAuthResult(w, false)
		return
	}
	if err := p.storeUserTokens(c.UserID, newUserTokens(stateRecord.ParabolURL, stateRecord.ClientID, tokens)); err != nil {
		p.API.LogError("Failed to store Parabol tokens", "err", err.Error())
		p.writeOAuthResult(w, false)
		return
	}
	p.writeOAuthResult(w, true)
}

func (p *Plugin) disconnect(c *Context, w http.ResponseWriter, r *http.Request) {
	unlock, err := p.lockRefresh(c.Ctx, c.UserID)
	if err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, "disconnect_failed")
		return
	}
	defer unlock()
	if err := p.kvDelete(userTokensKey(c.UserID)); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "disconnect_failed")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
