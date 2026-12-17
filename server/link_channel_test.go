package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

const linkResponse = `{"data":{"viewer":{"id":"u1"}}}`

func linkRequest(userID, channelID, body string) *http.Request {
	req := newUserRequest(http.MethodPost, "/link-channel/"+channelID, userID, []byte(body))
	req.Header.Set("x-application-authorization", "Bearer browser-session")
	return req
}

func linkBody(channelID string) string {
	return `{"docId":"doc123","query":null,"variables":{"teamId":"team1","channelId":"` + channelID + `"}}`
}

func newLinkTestPlugin(t *testing.T, parabolToken string) (*Plugin, *fakeParabol) {
	t.Helper()
	parabol := newFakeParabol(t)
	api := newFakeAPI()
	api.postPermissions["channel1:user1"] = true
	p := newTestPlugin(api, parabol.URL, parabolToken)
	storeTestTokens(t, p, "user1", &userTokens{
		ParabolURL:   parabol.URL,
		ClientID:     "client1",
		AccessToken:  "access-fresh",
		RefreshToken: "refresh0",
		ExpiresAt:    time.Now().Add(time.Hour),
	})
	return p, parabol
}

func upstreamVariables(t *testing.T, parabol *fakeParabol) map[string]string {
	t.Helper()
	if len(parabol.graphqlBodies) != 1 {
		t.Fatalf("Parabol got %d requests", len(parabol.graphqlBodies))
	}
	var request struct {
		DocID     string            `json:"docId"`
		Variables map[string]string `json:"variables"`
	}
	if err := json.Unmarshal([]byte(parabol.graphqlBodies[0]), &request); err != nil {
		t.Fatal(err)
	}
	if request.DocID != "doc123" {
		t.Errorf("docId = %q", request.DocID)
	}
	return request.Variables
}

func TestLinkChannelInjectsWebhookToken(t *testing.T) {
	for _, parabolToken := range []string{"", "shared-secret"} {
		p, parabol := newLinkTestPlugin(t, parabolToken)
		secret, err := p.pluginSecret()
		if err != nil {
			t.Fatal(err)
		}
		webhookToken := channelToken(secret, "channel1")

		res := serve(p, linkRequest("user1", "channel1", linkBody("channel1")))
		mode := p.getConfiguration().authMode()
		if res.Code != http.StatusOK || res.Body.String() != linkResponse {
			t.Fatalf("%s: got %d: %s", mode, res.Code, res.Body)
		}
		if strings.Contains(res.Body.String(), webhookToken) {
			t.Errorf("%s: the response carries the webhook token", mode)
		}
		variables := upstreamVariables(t, parabol)
		if variables["webhookToken"] != webhookToken || variables["channelId"] != "channel1" || variables["teamId"] != "team1" {
			t.Errorf("%s: variables = %v", mode, variables)
		}
		upstream := parabol.graphqlRequests[0]
		switch mode {
		case authModeOAuth:
			if upstream.Header.Get("x-application-authorization") != "Bearer access-fresh" {
				t.Errorf("oauth: x-application-authorization = %q", upstream.Header.Get("x-application-authorization"))
			}
		case authModeSharedSecret:
			if upstream.Header.Get("Signature") == "" || upstream.Header.Get("x-application-authorization") != "Bearer browser-session" {
				t.Errorf("sharedSecret: request was not signed with the browser's session: %v", upstream.Header)
			}
		}
	}
}

func TestLinkChannelRejects(t *testing.T) {
	cases := []struct {
		name   string
		userID string
		body   string
		status int
	}{
		{"no create_post permission", "user2", linkBody("channel1"), http.StatusForbidden},
		{"mismatched channelId", "user1", linkBody("channel2"), http.StatusBadRequest},
		{"missing channelId", "user1", `{"docId":"doc123","variables":{"teamId":"team1"}}`, http.StatusBadRequest},
		{"caller's webhookToken", "user1", `{"docId":"doc123","variables":{"channelId":"channel1","webhookToken":"mine"}}`, http.StatusBadRequest},
		{"query text", "user1", `{"query":"mutation { x }","variables":{"channelId":"channel1"}}`, http.StatusBadRequest},
		{"query text beside docId", "user1", `{"docId":"doc123","query":"mutation { x }","variables":{"channelId":"channel1"}}`, http.StatusBadRequest},
		{"no Mattermost session", "", linkBody("channel1"), http.StatusUnauthorized},
	}
	for _, parabolToken := range []string{"", "shared-secret"} {
		for _, testCase := range cases {
			p, parabol := newLinkTestPlugin(t, parabolToken)
			res := serve(p, linkRequest(testCase.userID, "channel1", testCase.body))
			if res.Code != testCase.status {
				t.Errorf("%s (%s): got %d, want %d", testCase.name, p.getConfiguration().authMode(), res.Code, testCase.status)
			}
			if len(parabol.graphqlBodies) != 0 {
				t.Errorf("%s (%s): called Parabol", testCase.name, p.getConfiguration().authMode())
			}
		}
	}
}

func TestLinkChannelWithholdsAResponseThatEchoesTheToken(t *testing.T) {
	p, parabol := newLinkTestPlugin(t, "")
	parabol.echoGraphQL = true
	secret, err := p.pluginSecret()
	if err != nil {
		t.Fatal(err)
	}
	res := serve(p, linkRequest("user1", "channel1", linkBody("channel1")))
	if res.Code != http.StatusBadGateway || strings.Contains(res.Body.String(), channelToken(secret, "channel1")) {
		t.Errorf("got %d: %s", res.Code, res.Body)
	}
}

func TestChannelTokenEndpointRemoved(t *testing.T) {
	p, _ := newLinkTestPlugin(t, "")
	res := serve(p, newUserRequest(http.MethodGet, "/channel-token/channel1", "user1", nil))
	if res.Code == http.StatusOK {
		t.Errorf("GET /channel-token still answers: %s", res.Body)
	}
}
