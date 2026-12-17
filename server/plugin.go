package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/mux"
	"github.com/mattermost/mattermost/server/public/model"
	"github.com/mattermost/mattermost/server/public/plugin"

	"github.com/yaronf/httpsign"
)

const (
	botUserID      = "botUserID"
	requestTimeout = 30 * time.Second
	// well below the 4kb limit of nginx
	maxHeaderLength = 1024
)

type SlashCommand struct {
	Trigger     string `json:"trigger"`
	Description string `json:"description"`
}

type ClientConfig struct {
	Commands []SlashCommand `json:"commands"`
}

// Plugin implements the interface expected by the Mattermost server to communicate between the server and plugin processes.
type Plugin struct {
	plugin.MattermostPlugin

	// configurationLock synchronizes access to the configuration.
	configurationLock sync.RWMutex

	// configuration is the active plugin configuration. Consult getConfiguration and
	// setConfiguration for usage.
	configuration *configuration

	commands []SlashCommand

	// router is the HTTP router for handling API requests.
	router *mux.Router

	pluginSecretLock  sync.Mutex
	pluginSecretCache []byte
}

type Context struct {
	Ctx    context.Context
	UserID string
	User   *model.User
}

type HTTPHandlerFuncWithContext func(c *Context, w http.ResponseWriter, r *http.Request)

func safeCopyHeader(from http.Header, header string, to http.Header) error {
	for _, value := range from.Values(header) {
		if len(header)+len(value) > maxHeaderLength {
			return errors.New("header too long")
		}
		// Prevent header injection by disallowing newline characters
		if strings.ContainsAny(value, "\r\n") {
			return errors.New("invalid characters in header")
		}
		to.Add(header, value)
	}
	return nil
}

func (p *Plugin) createContext(userID string) (*Context, context.CancelFunc) {
	user, _ := p.API.GetUser(userID)
	// TODO check email and email verified

	ctx, cancel := context.WithTimeout(context.Background(), requestTimeout)

	context := &Context{
		Ctx:    ctx,
		UserID: userID,
		User:   user,
	}

	return context, cancel
}

func (p *Plugin) authenticated(handler HTTPHandlerFuncWithContext) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		userID := r.Header.Get("Mattermost-User-ID")
		if userID == "" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error": "Not authorized"}`))
			return
		}

		context, cancel := p.createContext(userID)
		defer cancel()
		handler(context, w, r)
	}
}

/*
Mattermost strips the plugin path prefix from the request before forwarding it to the plugin.
If we want to verify the path of the request, we need to add it back.
https://github.com/mattermost/mattermost/blob/751d84bf13aa63f4706843318e45e8ca8401eba5/server/channels/app/plugin_requests.go#L226
*/
func (p *Plugin) fixedPath(handler http.HandlerFunc) http.HandlerFunc {
	pluginID := p.API.GetPluginID()
	path := "/plugins/" + pluginID
	return func(w http.ResponseWriter, r *http.Request) {
		r.URL.Path = path + r.URL.Path
		handler(w, r)
	}
}

func (p *Plugin) notify(w http.ResponseWriter, r *http.Request) {
	config := p.getConfiguration()
	if config.authMode() == authModeOAuth {
		if !p.isNotifyBearerValid(r) {
			writeJSONError(w, http.StatusUnauthorized, "Invalid token")
			return
		}
	} else {
		privKey := []byte(config.ParabolToken)
		verifier, err := NewVerifier(privKey)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error": "Verify config error"}`))
			return
		}
		if err1 := httpsign.VerifyRequest("parabol", *verifier, r); err1 != nil {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error": "Verification error"}`))
			return
		}
	}

	vars := mux.Vars(r)
	channelID := vars["channelID"]
	userID, err1 := p.API.KVGet(botUserID)
	if err1 != nil {
		w.WriteHeader(http.StatusInternalServerError)
		msg := fmt.Sprintf(`{"error": "Bot User not found", "originalError": "%v"}`, err1)
		_, _ = w.Write([]byte(msg))
		return
	}

	var props map[string]any
	if err := getJSON(r.Body, &props); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		msg := fmt.Sprintf(`{"error": "Error parsing body", "originalError": "%v"}`, err)
		_, _ = w.Write([]byte(msg))
		return
	}
	if _, err := p.API.CreatePost(&model.Post{
		ChannelId: channelID,
		Props:     props,
		UserId:    string(userID),
	}); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		msg := fmt.Sprintf(`{"error": "Error posting notification", "originalError": "%v"}`, err)
		_, _ = w.Write([]byte(msg))
		return
	}
}

func (p *Plugin) login(c *Context, w http.ResponseWriter, r *http.Request) {
	if p.getConfiguration().authMode() == authModeOAuth {
		writeJSONError(w, http.StatusNotFound, "login_unavailable")
		return
	}
	var variables json.RawMessage
	if err := getJSON(r.Body, &variables); err != nil && err != io.EOF {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	config := p.getConfiguration()
	url := config.ParabolURL + "/mattermost"
	privKey := []byte(config.ParabolToken)
	client, err := NewSigningClient(privKey)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error": "Signing error"}`))
		return
	}

	query := struct {
		Email string `json:"email"`
	}{
		Email: c.User.Email,
	}
	requestBody, err := json.Marshal(query)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error": "Marshal error"}`))
		return
	}
	res, err := client.Post(url, "application/json", bufio.NewReader(bytes.NewReader(requestBody)))
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		msg := fmt.Sprintf(`{"error": "Parabol server error", "originalError": "%v", "statusCode": "%v"}`, err, res.StatusCode)
		_, _ = w.Write([]byte(msg))
		return
	}
	defer func() { _ = res.Body.Close() }()
	responseBody, err := io.ReadAll(res.Body)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error": "Serialization error"}`))
		return
	}

	if res.StatusCode != http.StatusOK {
		w.WriteHeader(res.StatusCode)
		msg := fmt.Sprintf(`{"error": "%s"}`, responseBody)
		_, _ = w.Write([]byte(msg))
		return
	}

	if _, err = w.Write(responseBody); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error": "Response error"}`))
		return
	}
}

func (p *Plugin) graphql(w http.ResponseWriter, r *http.Request) {
	config := p.getConfiguration()
	if config.authMode() == authModeOAuth {
		p.authenticated(p.graphqlOAuth)(w, r)
		return
	}
	url := config.ParabolURL + "/graphql"
	privKey := []byte(config.ParabolToken)

	client, err := NewSigningClient(privKey)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error": "Signing error"}`))
		return
	}
	defer func() { _ = r.Body.Close() }()
	req, err1 := http.NewRequest("POST", url, r.Body)
	if err1 != nil {
		w.WriteHeader(http.StatusInternalServerError)
		msg := fmt.Sprintf(`{"error": "Request error", "originalError": "%v"}`, err1)
		_, _ = w.Write([]byte(msg))
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	if errCopy := safeCopyHeader(r.Header, "x-application-authorization", req.Header); errCopy != nil {
		w.WriteHeader(http.StatusInternalServerError)
		msg := fmt.Sprintf(`{"error": "Header error", "originalError": "%v"}`, errCopy)
		_, _ = w.Write([]byte(msg))
		return
	}

	if errCopy := safeCopyHeader(r.Header, "authorization", req.Header); errCopy != nil {
		w.WriteHeader(http.StatusInternalServerError)
		msg := fmt.Sprintf(`{"error": "Header error", "originalError": "%v"}`, errCopy)
		_, _ = w.Write([]byte(msg))
		return
	}

	res, err2 := client.Do(req)
	if err2 != nil {
		w.WriteHeader(http.StatusInternalServerError)
		msg := fmt.Sprintf(`{"error": "Request error", "originalError": "%v"}`, err2)
		_, _ = w.Write([]byte(msg))
		return
	}
	defer func() { _ = res.Body.Close() }()

	w.WriteHeader(res.StatusCode)
	_, _ = io.Copy(w, res.Body)
}

func (p *Plugin) graphqlOAuth(c *Context, w http.ResponseWriter, r *http.Request) {
	defer func() { _ = r.Body.Close() }()
	accessToken, err := p.accessToken(c.Ctx, c.UserID)
	if errors.Is(err, errNotConnected) {
		writeJSONError(w, http.StatusUnauthorized, "not_connected")
		return
	}
	if err != nil {
		p.API.LogError("Failed to get a Parabol access token", "err", err.Error())
		writeJSONError(w, http.StatusBadGateway, "token_unavailable")
		return
	}
	req, err := http.NewRequestWithContext(c.Ctx, http.MethodPost, p.getConfiguration().ParabolURL+"/graphql", r.Body)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "Request error")
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("x-application-authorization", "Bearer "+accessToken)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "Request error")
		return
	}
	defer func() { _ = res.Body.Close() }()
	if contentType := res.Header.Get("Content-Type"); contentType != "" {
		w.Header().Set("Content-Type", contentType)
	}
	w.WriteHeader(res.StatusCode)
	_, _ = io.Copy(w, res.Body)
}

func (p *Plugin) getConfig(c *Context, w http.ResponseWriter, r *http.Request) {
	config := p.getConfiguration()
	authMode := config.authMode()
	connected := false
	if authMode == authModeOAuth {
		tokens, err := p.loadUserTokens(c.UserID, config.ParabolURL)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "Token lookup error")
			return
		}
		connected = tokens != nil
	}
	writeJSON(w, http.StatusOK, struct {
		ParabolURL string `json:"parabolUrl"`
		AuthMode   string `json:"authMode"`
		Connected  bool   `json:"connected"`
	}{
		ParabolURL: config.ParabolURL,
		AuthMode:   authMode,
		Connected:  connected,
	})
}

/*
Endpoint for module federation, serves components from parabol.
We cannot contact the Parabol instance directly from the webapp because of security settings on it.
*/
func (p *Plugin) components(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	file := vars["file"]
	config := p.getConfiguration()
	url := config.ParabolURL + "/components/" + file

	client := &http.Client{}
	res, err := client.Get(url)
	if err != nil {
		http.Error(w, "Server Error", http.StatusBadGateway)
		msg := fmt.Sprintf(`{"error": "Request error", "originalError": "%v"}`, err)
		_, _ = w.Write([]byte(msg))
		return
	}
	defer func() { _ = res.Body.Close() }()

	for header := range res.Header {
		if err := safeCopyHeader(res.Header, header, w.Header()); err != nil {
			http.Error(w, "Server Error", http.StatusInternalServerError)
			msg := fmt.Sprintf(`{"error": "Header error", "originalError": "%v"}`, err)
			_, _ = w.Write([]byte(msg))
			return
		}
	}

	w.WriteHeader(res.StatusCode)
	_, _ = io.Copy(w, res.Body)
}

func (p *Plugin) parabolRedirect(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	path := vars["path"]
	config := p.getConfiguration()
	url := config.ParabolURL + "/" + path
	http.Redirect(w, r, url, http.StatusSeeOther)
}

func commandsEqual(a, b []SlashCommand) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Trigger != b[i].Trigger || a[i].Description != b[i].Description {
			return false
		}
	}
	return true
}

func (p *Plugin) connect(c *Context, w http.ResponseWriter, r *http.Request) {
	var config ClientConfig
	if err := getJSON(r.Body, &config); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		msg := fmt.Sprintf(`{"error": "Error parsing commands", "originalError": "%v"}`, err)
		_, _ = w.Write([]byte(msg))
		return
	}
	if !commandsEqual(p.commands, config.Commands) {
		p.commands = config.Commands
		if err := p.registerCommands(); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			msg := fmt.Sprintf(`{"error": "Error registering commands", "originalError": "%v"}`, err)
			_, _ = w.Write([]byte(msg))
			return
		}
	}
	w.WriteHeader(http.StatusOK)
}

// initRouter initializes the HTTP router for the plugin.
func (p *Plugin) initRouter() *mux.Router {
	router := mux.NewRouter()

	router.HandleFunc("/notify/{channelID}", p.fixedPath(p.notify)).Methods("POST")
	router.HandleFunc("/login", p.authenticated(p.login)).Methods("POST")
	router.HandleFunc("/graphql", p.graphql).Methods("POST")
	router.HandleFunc("/connect", p.authenticated(p.connect)).Methods("POST")
	router.HandleFunc("/config", p.authenticated(p.getConfig)).Methods("GET")
	router.HandleFunc("/oauth/start", p.authenticated(p.oauthOnly(p.startOAuth))).Methods("GET")
	router.HandleFunc("/oauth/callback", p.authenticated(p.oauthOnly(p.oauthCallback))).Methods("GET")
	router.HandleFunc("/disconnect", p.authenticated(p.disconnect)).Methods("POST")
	router.HandleFunc("/channel-token/{channelID}", p.authenticated(p.getChannelToken)).Methods("GET")
	router.HandleFunc("/components/{file}", p.components).Methods("GET")
	router.HandleFunc("/parabol/{path...}", p.parabolRedirect).Methods("GET")

	return router
}

// ServeHTTP demonstrates a plugin that handles HTTP requests by greeting the world.
// The root URL is currently <siteUrl>/plugins/com.mattermost.plugin-starter-template/api/v1/. Replace com.mattermost.plugin-starter-template with the plugin ID.
func (p *Plugin) ServeHTTP(c *plugin.Context, w http.ResponseWriter, r *http.Request) {
	p.router.ServeHTTP(w, r)
}
