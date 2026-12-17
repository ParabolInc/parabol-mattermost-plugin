package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

const graphqlBody = `{"query":"query { viewer { id } }"}`

func graphqlRequest(userID string) *http.Request {
	req := newUserRequest(http.MethodPost, "/graphql", userID, []byte(graphqlBody))
	req.Header.Set("x-application-authorization", "Bearer from-the-browser")
	req.Header.Set("Authorization", "Bearer from-the-browser")
	return req
}

func TestGraphQLInjectsBearer(t *testing.T) {
	parabol := newFakeParabol(t)
	p := newTestPlugin(newFakeAPI(), parabol.URL, "")
	storeTestTokens(t, p, "user1", &userTokens{
		ParabolURL:   parabol.URL,
		ClientID:     "client1",
		AccessToken:  "access-fresh",
		RefreshToken: "refresh0",
		ExpiresAt:    time.Now().Add(time.Hour),
	})

	res := serve(p, graphqlRequest("user1"))
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), `"viewer"`) {
		t.Fatalf("got %d: %s", res.Code, res.Body)
	}
	if len(parabol.graphqlRequests) != 1 {
		t.Fatalf("Parabol got %d requests", len(parabol.graphqlRequests))
	}
	upstream := parabol.graphqlRequests[0]
	if upstream.Header.Get("x-application-authorization") != "Bearer access-fresh" {
		t.Errorf("x-application-authorization = %q", upstream.Header.Get("x-application-authorization"))
	}
	if upstream.Header.Get("Authorization") != "" {
		t.Errorf("forwarded the browser's Authorization header")
	}
	if parabol.graphqlBodies[0] != graphqlBody {
		t.Errorf("body = %q", parabol.graphqlBodies[0])
	}
}

func TestGraphQLRefreshesExpiringToken(t *testing.T) {
	parabol := newFakeParabol(t)
	p := newTestPlugin(newFakeAPI(), parabol.URL, "")
	storeTestTokens(t, p, "user1", expiringTokens(parabol.URL))

	res := serve(p, graphqlRequest("user1"))
	if res.Code != http.StatusOK {
		t.Fatalf("got %d: %s", res.Code, res.Body)
	}
	if got := parabol.graphqlRequests[0].Header.Get("x-application-authorization"); got != "Bearer access1" {
		t.Errorf("x-application-authorization = %q", got)
	}
}

func TestGraphQLNotConnected(t *testing.T) {
	parabol := newFakeParabol(t)
	p := newTestPlugin(newFakeAPI(), parabol.URL, "")

	res := serve(p, graphqlRequest("user1"))
	if res.Code != http.StatusUnauthorized {
		t.Fatalf("got %d", res.Code)
	}
	var body map[string]string
	if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil || body["error"] != "not_connected" {
		t.Errorf("body = %s", res.Body)
	}
	if len(parabol.graphqlRequests) != 0 {
		t.Error("called Parabol without a token")
	}

	res = serve(p, graphqlRequest(""))
	if res.Code != http.StatusUnauthorized || len(parabol.graphqlRequests) != 0 {
		t.Errorf("a request without a Mattermost session got %d", res.Code)
	}
}

func TestGraphQLIgnoresTokensFromAnotherParabol(t *testing.T) {
	parabol := newFakeParabol(t)
	p := newTestPlugin(newFakeAPI(), parabol.URL, "")
	storeTestTokens(t, p, "user1", &userTokens{
		ParabolURL:   "https://old-parabol.example.com",
		ClientID:     "client1",
		AccessToken:  "access-old",
		RefreshToken: "refresh0",
		ExpiresAt:    time.Now().Add(time.Hour),
	})
	res := serve(p, graphqlRequest("user1"))
	if res.Code != http.StatusUnauthorized || len(parabol.graphqlRequests) != 0 {
		t.Errorf("got %d and %d upstream requests", res.Code, len(parabol.graphqlRequests))
	}
}

func TestConfigEndpoint(t *testing.T) {
	type configBody struct {
		ParabolURL string `json:"parabolUrl"`
		AuthMode   string `json:"authMode"`
		Connected  bool   `json:"connected"`
	}
	readConfig := func(p *Plugin, userID string) configBody {
		t.Helper()
		res := serve(p, newUserRequest(http.MethodGet, "/config", userID, nil))
		var body configBody
		if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return body
	}

	api := newFakeAPI()
	oauthPlugin := newTestPlugin(api, "https://parabol.example.com", "")
	storeTestTokens(t, oauthPlugin, "user1", expiringTokens("https://parabol.example.com"))
	if body := readConfig(oauthPlugin, "user1"); body != (configBody{"https://parabol.example.com", authModeOAuth, true}) {
		t.Errorf("connected user got %+v", body)
	}
	if body := readConfig(oauthPlugin, "user2"); body.Connected {
		t.Errorf("user without tokens got %+v", body)
	}

	sharedSecretPlugin := newTestPlugin(api, "https://parabol.example.com", "shared-secret")
	if body := readConfig(sharedSecretPlugin, "user1"); body != (configBody{"https://parabol.example.com", authModeSharedSecret, false}) {
		t.Errorf("shared secret mode got %+v", body)
	}
}
