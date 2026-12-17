package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/gorilla/mux"
	"github.com/mattermost/mattermost/server/public/model"
)

const (
	maxLinkRequestBytes  = 1 << 20
	maxLinkResponseBytes = 10 << 20
)

type linkRequestError string

func (e linkRequestError) Error() string {
	return string(e)
}

// Only a persisted operation may carry the token: query text could echo $webhookToken back.
func withWebhookToken(requestBody []byte, channelID, webhookToken string) ([]byte, error) {
	var request map[string]json.RawMessage
	if err := json.Unmarshal(requestBody, &request); err != nil || request == nil {
		return nil, linkRequestError("invalid_body")
	}
	var docID string
	if err := json.Unmarshal(request["docId"], &docID); err != nil || docID == "" {
		return nil, linkRequestError("persisted_operation_required")
	}
	if query, hasQuery := request["query"]; hasQuery && string(query) != "null" {
		return nil, linkRequestError("persisted_operation_required")
	}
	var variables map[string]json.RawMessage
	if err := json.Unmarshal(request["variables"], &variables); err != nil || variables == nil {
		return nil, linkRequestError("invalid_variables")
	}
	if _, hasWebhookToken := variables["webhookToken"]; hasWebhookToken {
		return nil, linkRequestError("webhook_token_not_allowed")
	}
	var variableChannelID string
	if err := json.Unmarshal(variables["channelId"], &variableChannelID); err != nil || variableChannelID != channelID {
		return nil, linkRequestError("channel_mismatch")
	}
	encodedToken, err := json.Marshal(webhookToken)
	if err != nil {
		return nil, err
	}
	variables["webhookToken"] = encodedToken
	encodedVariables, err := json.Marshal(variables)
	if err != nil {
		return nil, err
	}
	request["variables"] = encodedVariables
	return json.Marshal(request)
}

func (p *Plugin) linkChannel(c *Context, w http.ResponseWriter, r *http.Request) {
	channelID := mux.Vars(r)["channelID"]
	if !p.API.HasPermissionToChannel(c.UserID, channelID, model.PermissionCreatePost) {
		writeJSONError(w, http.StatusForbidden, "no_post_permission")
		return
	}
	requestBody, err := io.ReadAll(io.LimitReader(r.Body, maxLinkRequestBytes))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_body")
		return
	}
	secret, err := p.pluginSecret()
	if err != nil {
		p.API.LogError("Failed to load the plugin secret", "err", err.Error())
		writeJSONError(w, http.StatusInternalServerError, "secret_unavailable")
		return
	}
	webhookToken := channelToken(secret, channelID)
	linkBody, err := withWebhookToken(requestBody, channelID, webhookToken)
	var requestErr linkRequestError
	if errors.As(err, &requestErr) {
		writeJSONError(w, http.StatusBadRequest, string(requestErr))
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "invalid_body")
		return
	}

	res, err := p.sendGraphQL(c, r, bytes.NewReader(linkBody))
	if err != nil {
		writeGraphQLProxyError(w, err)
		return
	}
	defer func() { _ = res.Body.Close() }()
	responseBody, err := io.ReadAll(io.LimitReader(res.Body, maxLinkResponseBytes))
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "Request error")
		return
	}
	if bytes.Contains(responseBody, []byte(webhookToken)) {
		p.API.LogError("Parabol echoed the channel's webhook token; withheld the response", "channelId", channelID)
		writeJSONError(w, http.StatusBadGateway, "unsafe_response")
		return
	}
	if contentType := res.Header.Get("Content-Type"); contentType != "" {
		w.Header().Set("Content-Type", contentType)
	}
	w.WriteHeader(res.StatusCode)
	_, _ = w.Write(responseBody)
}
