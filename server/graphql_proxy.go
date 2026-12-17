package main

import (
	"errors"
	"io"
	"net/http"
)

type graphqlProxyError struct {
	status  int
	message string
	cause   error
}

func (e *graphqlProxyError) Error() string {
	if e.cause == nil {
		return e.message
	}
	return e.message + ": " + e.cause.Error()
}

func (p *Plugin) sendSharedSecretGraphQL(r *http.Request, body io.Reader) (*http.Response, error) {
	config := p.getConfiguration()
	client, err := NewSigningClient([]byte(config.ParabolToken))
	if err != nil {
		return nil, &graphqlProxyError{http.StatusInternalServerError, "Signing error", nil}
	}
	req, err := http.NewRequest(http.MethodPost, config.ParabolURL+"/graphql", body)
	if err != nil {
		return nil, &graphqlProxyError{http.StatusInternalServerError, "Request error", err}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	for _, header := range []string{"x-application-authorization", "authorization"} {
		if copyErr := safeCopyHeader(r.Header, header, req.Header); copyErr != nil {
			return nil, &graphqlProxyError{http.StatusInternalServerError, "Header error", copyErr}
		}
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, &graphqlProxyError{http.StatusInternalServerError, "Request error", err}
	}
	return res, nil
}

func (p *Plugin) sendOAuthGraphQL(c *Context, body io.Reader) (*http.Response, error) {
	accessToken, err := p.accessToken(c.Ctx, c.UserID)
	if errors.Is(err, errNotConnected) {
		return nil, &graphqlProxyError{http.StatusUnauthorized, "not_connected", nil}
	}
	if err != nil {
		p.API.LogError("Failed to get a Parabol access token", "err", err.Error())
		return nil, &graphqlProxyError{http.StatusBadGateway, "token_unavailable", nil}
	}
	req, err := http.NewRequestWithContext(c.Ctx, http.MethodPost, p.getConfiguration().ParabolURL+"/graphql", body)
	if err != nil {
		return nil, &graphqlProxyError{http.StatusInternalServerError, "Request error", nil}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("x-application-authorization", "Bearer "+accessToken)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, &graphqlProxyError{http.StatusBadGateway, "Request error", nil}
	}
	return res, nil
}

func (p *Plugin) sendGraphQL(c *Context, r *http.Request, body io.Reader) (*http.Response, error) {
	if p.getConfiguration().authMode() == authModeOAuth {
		return p.sendOAuthGraphQL(c, body)
	}
	return p.sendSharedSecretGraphQL(r, body)
}

func writeGraphQLProxyError(w http.ResponseWriter, err error) {
	var proxyErr *graphqlProxyError
	if !errors.As(err, &proxyErr) {
		writeJSONError(w, http.StatusInternalServerError, "Request error")
		return
	}
	body := map[string]string{"error": proxyErr.message}
	if proxyErr.cause != nil {
		body["originalError"] = proxyErr.cause.Error()
	}
	writeJSON(w, proxyErr.status, body)
}

func copyGraphQLResponse(w http.ResponseWriter, res *http.Response) {
	if contentType := res.Header.Get("Content-Type"); contentType != "" {
		w.Header().Set("Content-Type", contentType)
	}
	w.WriteHeader(res.StatusCode)
	_, _ = io.Copy(w, res.Body)
}

func (p *Plugin) graphql(w http.ResponseWriter, r *http.Request) {
	defer func() { _ = r.Body.Close() }()
	if p.getConfiguration().authMode() == authModeOAuth {
		p.authenticated(p.graphqlOAuth)(w, r)
		return
	}
	res, err := p.sendSharedSecretGraphQL(r, r.Body)
	if err != nil {
		writeGraphQLProxyError(w, err)
		return
	}
	defer func() { _ = res.Body.Close() }()
	copyGraphQLResponse(w, res)
}

func (p *Plugin) graphqlOAuth(c *Context, w http.ResponseWriter, r *http.Request) {
	res, err := p.sendOAuthGraphQL(c, r.Body)
	if err != nil {
		writeGraphQLProxyError(w, err)
		return
	}
	defer func() { _ = res.Body.Close() }()
	copyGraphQLResponse(w, res)
}
