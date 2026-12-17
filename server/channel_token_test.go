package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/lestrrat-go/jwx/v2/jwa"
	"github.com/yaronf/httpsign"
)

func TestAuthMode(t *testing.T) {
	cases := map[string]string{
		"":              authModeOAuth,
		"   ":           authModeOAuth,
		"shared-secret": authModeSharedSecret,
	}
	for parabolToken, expectedMode := range cases {
		config := &configuration{ParabolURL: "https://parabol.example.com", ParabolToken: parabolToken}
		if mode := config.authMode(); mode != expectedMode {
			t.Errorf("ParabolToken %q: got mode %q, want %q", parabolToken, mode, expectedMode)
		}
	}
}

func TestChannelTokenIsHMACOfChannelID(t *testing.T) {
	secret := []byte("0123456789abcdef0123456789abcdef")
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte("channel1"))
	expectedToken := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))

	token := channelToken(secret, "channel1")
	if token != expectedToken {
		t.Fatalf("got %q, want %q", token, expectedToken)
	}
	if !isChannelTokenValid(secret, "channel1", token) {
		t.Error("a channel's own token was rejected")
	}
	if isChannelTokenValid(secret, "channel2", token) {
		t.Error("a token for another channel was accepted")
	}
	if isChannelTokenValid([]byte("another secret"), "channel1", token) {
		t.Error("a token signed with another secret was accepted")
	}
	if isChannelTokenValid(secret, "channel1", token[:len(token)-1]) {
		t.Error("a truncated token was accepted")
	}
	if isChannelTokenValid(secret, "channel1", "") {
		t.Error("an empty token was accepted")
	}
}

func TestChannelTokenEndpoint(t *testing.T) {
	api := newFakeAPI()
	api.channelMembers["channel1:user1"] = true
	p := newTestPlugin(api, "https://parabol.example.com", "")

	res := serve(p, newUserRequest(http.MethodGet, "/channel-token/channel1", "user1", nil))
	if res.Code != http.StatusOK {
		t.Fatalf("member got %d: %s", res.Code, res.Body)
	}
	var body struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	storedSecret, _ := api.KVGet(pluginSecretKey)
	if len(storedSecret) != pluginSecretLength {
		t.Fatalf("plugin secret has %d bytes", len(storedSecret))
	}
	if body.Token != channelToken(storedSecret, "channel1") {
		t.Error("token was not signed with the stored plugin secret")
	}

	otherNode := newTestPlugin(api, "https://parabol.example.com", "")
	res = serve(otherNode, newUserRequest(http.MethodGet, "/channel-token/channel1", "user1", nil))
	if !bytes.Contains(res.Body.Bytes(), []byte(body.Token)) {
		t.Error("another node generated a different plugin secret")
	}

	res = serve(p, newUserRequest(http.MethodGet, "/channel-token/channel1", "user2", nil))
	if res.Code != http.StatusForbidden {
		t.Errorf("non-member got %d", res.Code)
	}
	res = serve(p, newUserRequest(http.MethodGet, "/channel-token/channel1", "", nil))
	if res.Code != http.StatusUnauthorized {
		t.Errorf("anonymous request got %d", res.Code)
	}
}

func notifyRequest(channelID, authorization string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/notify/"+channelID, bytes.NewReader([]byte(`{"text":"hi"}`)))
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	return req
}

func TestNotifyOAuthMode(t *testing.T) {
	api := newFakeAPI()
	_ = api.KVSet(botUserID, []byte("bot1"))
	p := newTestPlugin(api, "https://parabol.example.com", "")
	secret, err := p.pluginSecret()
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name          string
		authorization string
		status        int
	}{
		{"no token", "", http.StatusUnauthorized},
		{"another channel's token", "Bearer " + channelToken(secret, "channel2"), http.StatusUnauthorized},
		{"not a bearer token", channelToken(secret, "channel1"), http.StatusUnauthorized},
		{"the channel's token", "Bearer " + channelToken(secret, "channel1"), http.StatusOK},
	}
	for _, testCase := range cases {
		postsBefore := api.postCount()
		res := serve(p, notifyRequest("channel1", testCase.authorization))
		if res.Code != testCase.status {
			t.Errorf("%s: got %d, want %d", testCase.name, res.Code, testCase.status)
		}
		posted := api.postCount() > postsBefore
		if posted != (testCase.status == http.StatusOK) {
			t.Errorf("%s: posted = %v", testCase.name, posted)
		}
	}
}

func signedNotifyRequest(t *testing.T, sharedSecret, channelID string) *http.Request {
	t.Helper()
	requestBody := []byte(`{"text":"hi"}`)
	signer, err := httpsign.NewJWSSigner(jwa.SignatureAlgorithm("HS256"), []byte(sharedSecret), httpsign.NewSignConfig().SignAlg(false),
		httpsign.Headers("@request-target", "Content-Digest"))
	if err != nil {
		t.Fatal(err)
	}
	digestBody := io.NopCloser(bytes.NewReader(requestBody))
	digest, err := httpsign.GenerateContentDigestHeader(&digestBody, []string{httpsign.DigestSha256})
	if err != nil {
		t.Fatal(err)
	}
	signedReq := httptest.NewRequest(http.MethodPost, "/plugins/"+manifest.Id+"/notify/"+channelID, bytes.NewReader(requestBody))
	signedReq.Header.Set("Content-Digest", digest)
	signatureInput, signature, err := httpsign.SignRequest("parabol", *signer, signedReq)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/notify/"+channelID, bytes.NewReader(requestBody))
	req.Header.Set("Content-Digest", digest)
	req.Header.Set("Signature-Input", signatureInput)
	req.Header.Set("Signature", signature)
	return req
}

func TestNotifySharedSecretMode(t *testing.T) {
	api := newFakeAPI()
	_ = api.KVSet(botUserID, []byte("bot1"))
	p := newTestPlugin(api, "https://parabol.example.com", "shared-secret")

	res := serve(p, signedNotifyRequest(t, "shared-secret", "channel1"))
	if res.Code != http.StatusOK || api.postCount() != 1 {
		t.Fatalf("signed request got %d with %d posts: %s", res.Code, api.postCount(), res.Body)
	}

	res = serve(p, signedNotifyRequest(t, "another-secret", "channel1"))
	if res.Code == http.StatusOK || api.postCount() != 1 {
		t.Errorf("a request signed with another secret got %d", res.Code)
	}

	secret, err := p.pluginSecret()
	if err != nil {
		t.Fatal(err)
	}
	res = serve(p, notifyRequest("channel1", "Bearer "+channelToken(secret, "channel1")))
	if res.Code == http.StatusOK || api.postCount() != 1 {
		t.Errorf("a channel token was accepted in shared secret mode: %d", res.Code)
	}
}
