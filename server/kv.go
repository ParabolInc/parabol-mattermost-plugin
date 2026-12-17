package main

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"

	"github.com/mattermost/mattermost/server/public/model"
)

func (p *Plugin) kvGetJSON(key string, target any) (bool, error) {
	data, appErr := p.API.KVGet(key)
	if appErr != nil {
		return false, appErr
	}
	if data == nil {
		return false, nil
	}
	return true, json.Unmarshal(data, target)
}

func (p *Plugin) kvSetJSON(key string, value any, expireInSeconds int64) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if _, appErr := p.API.KVSetWithOptions(key, data, model.PluginKVSetOptions{ExpireInSeconds: expireInSeconds}); appErr != nil {
		return appErr
	}
	return nil
}

func (p *Plugin) kvDelete(key string) error {
	if appErr := p.API.KVDelete(key); appErr != nil {
		return appErr
	}
	return nil
}

func randomToken(byteCount int) (string, error) {
	randomBytes := make([]byte, byteCount)
	if _, err := rand.Read(randomBytes); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(randomBytes), nil
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeJSONError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}
