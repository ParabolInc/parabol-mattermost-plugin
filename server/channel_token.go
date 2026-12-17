package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"net/http"
	"strings"

	"github.com/gorilla/mux"
	"github.com/mattermost/mattermost/server/public/model"
)

const (
	pluginSecretKey    = "plugin_secret"
	pluginSecretLength = 32
)

func (p *Plugin) pluginSecret() ([]byte, error) {
	p.pluginSecretLock.Lock()
	defer p.pluginSecretLock.Unlock()
	if p.pluginSecretCache != nil {
		return p.pluginSecretCache, nil
	}
	storedSecret, appErr := p.API.KVGet(pluginSecretKey)
	if appErr != nil {
		return nil, appErr
	}
	if storedSecret == nil {
		candidateSecret := make([]byte, pluginSecretLength)
		if _, err := rand.Read(candidateSecret); err != nil {
			return nil, err
		}
		if _, setErr := p.API.KVSetWithOptions(pluginSecretKey, candidateSecret, model.PluginKVSetOptions{Atomic: true}); setErr != nil {
			return nil, setErr
		}
		storedSecret, appErr = p.API.KVGet(pluginSecretKey)
		if appErr != nil {
			return nil, appErr
		}
		if storedSecret == nil {
			return nil, errors.New("plugin secret was not stored")
		}
	}
	p.pluginSecretCache = storedSecret
	return storedSecret, nil
}

func channelToken(secret []byte, channelID string) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(channelID))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func isChannelTokenValid(secret []byte, channelID, token string) bool {
	if token == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(channelToken(secret, channelID)), []byte(token)) == 1
}

func (p *Plugin) isNotifyBearerValid(r *http.Request) bool {
	token, hasBearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !hasBearer {
		return false
	}
	secret, err := p.pluginSecret()
	if err != nil {
		p.API.LogError("Failed to load the plugin secret", "err", err.Error())
		return false
	}
	return isChannelTokenValid(secret, mux.Vars(r)["channelID"], token)
}

func (p *Plugin) getChannelToken(c *Context, w http.ResponseWriter, r *http.Request) {
	channelID := mux.Vars(r)["channelID"]
	if _, appErr := p.API.GetChannelMember(channelID, c.UserID); appErr != nil {
		writeJSONError(w, http.StatusForbidden, "not_channel_member")
		return
	}
	secret, err := p.pluginSecret()
	if err != nil {
		p.API.LogError("Failed to load the plugin secret", "err", err.Error())
		writeJSONError(w, http.StatusInternalServerError, "secret_unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"token": channelToken(secret, channelID)})
}
