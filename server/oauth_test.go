package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeParabol struct {
	*httptest.Server
	registrations   atomic.Int32
	refreshes       atomic.Int32
	refreshDelay    time.Duration
	refreshError    string
	echoGraphQL     bool
	mu              sync.Mutex
	codeChallenges  map[string]string
	graphqlRequests []*http.Request
	graphqlBodies   []string
}

func newFakeParabol(t *testing.T) *fakeParabol {
	parabol := &fakeParabol{codeChallenges: map[string]string{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /oauth/register", func(w http.ResponseWriter, r *http.Request) {
		count := parabol.registrations.Add(1)
		var metadata map[string]any
		_ = json.NewDecoder(r.Body).Decode(&metadata)
		if metadata["token_endpoint_auth_method"] != "none" {
			writeJSONError(w, http.StatusBadRequest, "invalid_client_metadata")
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{"client_id": fmt.Sprintf("client%d", count)})
	})
	mux.HandleFunc("POST /oauth/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.Form.Get("client_secret") != "" {
			writeJSONError(w, http.StatusUnauthorized, "invalid_client")
			return
		}
		switch r.Form.Get("grant_type") {
		case "authorization_code":
			parabol.mu.Lock()
			challenge := parabol.codeChallenges[r.Form.Get("code")]
			parabol.mu.Unlock()
			if challenge == "" || challenge != pkceChallenge(r.Form.Get("code_verifier")) {
				writeJSONError(w, http.StatusBadRequest, "invalid_grant")
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"access_token": "access0", "refresh_token": "refresh0", "expires_in": 3600})
		case "refresh_token":
			count := parabol.refreshes.Add(1)
			time.Sleep(parabol.refreshDelay)
			if parabol.refreshError != "" {
				writeJSONError(w, http.StatusBadRequest, parabol.refreshError)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"access_token":  fmt.Sprintf("access%d", count),
				"refresh_token": fmt.Sprintf("refresh%d", count),
				"expires_in":    3600,
			})
		}
	})
	mux.HandleFunc("POST /graphql", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		parabol.mu.Lock()
		parabol.graphqlRequests = append(parabol.graphqlRequests, r)
		parabol.graphqlBodies = append(parabol.graphqlBodies, string(body))
		parabol.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if parabol.echoGraphQL {
			_, _ = w.Write(body)
			return
		}
		_, _ = w.Write([]byte(`{"data":{"viewer":{"id":"u1"}}}`))
	})
	parabol.Server = httptest.NewServer(mux)
	t.Cleanup(parabol.Close)
	return parabol
}

func (f *fakeParabol) issueCode(code, challenge string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.codeChallenges[code] = challenge
}

func startOAuthFlow(t *testing.T, p *Plugin, userID string) url.Values {
	t.Helper()
	res := serve(p, newUserRequest(http.MethodGet, "/oauth/start", userID, nil))
	if res.Code != http.StatusFound {
		t.Fatalf("start got %d: %s", res.Code, res.Body)
	}
	location, err := url.Parse(res.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(location.Path, "/oauth/authorize") {
		t.Fatalf("redirected to %s", location)
	}
	return location.Query()
}

func callback(p *Plugin, userID string, query url.Values) *httptest.ResponseRecorder {
	return serve(p, newUserRequest(http.MethodGet, "/oauth/callback?"+query.Encode(), userID, nil))
}

func TestOAuthStartRedirectsWithPKCE(t *testing.T) {
	parabol := newFakeParabol(t)
	p := newTestPlugin(newFakeAPI(), parabol.URL, "")

	authorizeQuery := startOAuthFlow(t, p, "user1")
	expectedRedirectURI := testSiteURL + "/plugins/" + manifest.Id + "/oauth/callback"
	if authorizeQuery.Get("redirect_uri") != expectedRedirectURI {
		t.Errorf("redirect_uri = %q", authorizeQuery.Get("redirect_uri"))
	}
	if authorizeQuery.Get("client_id") != "client1" || authorizeQuery.Get("response_type") != "code" {
		t.Errorf("authorize query = %v", authorizeQuery)
	}
	if authorizeQuery.Get("code_challenge_method") != "S256" || len(authorizeQuery.Get("code_challenge")) != 43 {
		t.Errorf("PKCE params = %v", authorizeQuery)
	}
	if authorizeQuery.Get("scope") != parabolOAuthScopes {
		t.Errorf("scope = %q", authorizeQuery.Get("scope"))
	}

	startOAuthFlow(t, p, "user2")
	if parabol.registrations.Load() != 1 {
		t.Errorf("registered %d clients for one Parabol URL", parabol.registrations.Load())
	}
}

func TestOAuthStartUnavailableInSharedSecretMode(t *testing.T) {
	p := newTestPlugin(newFakeAPI(), "https://parabol.example.com", "shared-secret")
	res := serve(p, newUserRequest(http.MethodGet, "/oauth/start", "user1", nil))
	if res.Code != http.StatusNotFound {
		t.Errorf("got %d", res.Code)
	}
}

func TestOAuthCallbackStoresTokensForStateOwner(t *testing.T) {
	parabol := newFakeParabol(t)
	api := newFakeAPI()
	p := newTestPlugin(api, parabol.URL, "")

	authorizeQuery := startOAuthFlow(t, p, "user1")
	parabol.issueCode("code1", authorizeQuery.Get("code_challenge"))
	callbackQuery := url.Values{"state": {authorizeQuery.Get("state")}, "code": {"code1"}}

	res := callback(p, "user2", callbackQuery)
	if res.Code != http.StatusBadRequest || !strings.Contains(res.Body.String(), `"ok":false`) {
		t.Fatalf("another user's callback got %d: %s", res.Code, res.Body)
	}
	if tokens, _ := p.loadUserTokens("user2", parabol.URL); tokens != nil {
		t.Fatal("tokens were stored for a user who did not start the flow")
	}

	res = callback(p, "user1", callbackQuery)
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), `"ok":true`) {
		t.Fatalf("owner's callback got %d: %s", res.Code, res.Body)
	}
	if !strings.Contains(res.Body.String(), `"parabol-oauth"`) || !strings.Contains(res.Body.String(), `"https://mattermost.example.com"`) {
		t.Errorf("callback page does not post to the site origin: %s", res.Body)
	}
	tokens, err := p.loadUserTokens("user1", parabol.URL)
	if err != nil || tokens == nil {
		t.Fatalf("tokens not stored: %v", err)
	}
	if tokens.AccessToken != "access0" || tokens.RefreshToken != "refresh0" || tokens.ClientID != "client1" {
		t.Errorf("stored tokens = %+v", tokens)
	}

	res = callback(p, "user1", callbackQuery)
	if res.Code != http.StatusBadRequest {
		t.Errorf("a reused state got %d", res.Code)
	}
}

func TestOAuthCallbackRejectsExpiredState(t *testing.T) {
	parabol := newFakeParabol(t)
	p := newTestPlugin(newFakeAPI(), parabol.URL, "")
	parabol.issueCode("code1", pkceChallenge("verifier"))
	expiredState := oauthState{
		UserID:      "user1",
		Verifier:    "verifier",
		ParabolURL:  parabol.URL,
		ClientID:    "client1",
		RedirectURI: oauthRedirectURI(testSiteURL),
		ExpiresAt:   time.Now().Add(-time.Second),
	}
	if err := p.kvSetJSON(oauthStateKey("expired"), expiredState, 0); err != nil {
		t.Fatal(err)
	}
	res := callback(p, "user1", url.Values{"state": {"expired"}, "code": {"code1"}})
	if res.Code != http.StatusBadRequest {
		t.Errorf("expired state got %d", res.Code)
	}
	if tokens, _ := p.loadUserTokens("user1", parabol.URL); tokens != nil {
		t.Error("tokens were stored from an expired state")
	}
}

func TestOAuthCallbackWithErrorParam(t *testing.T) {
	parabol := newFakeParabol(t)
	p := newTestPlugin(newFakeAPI(), parabol.URL, "")
	authorizeQuery := startOAuthFlow(t, p, "user1")
	res := callback(p, "user1", url.Values{"state": {authorizeQuery.Get("state")}, "error": {"access_denied"}})
	if res.Code != http.StatusBadRequest || !strings.Contains(res.Body.String(), `"ok":false`) {
		t.Errorf("denied consent got %d: %s", res.Code, res.Body)
	}
}

func expiringTokens(parabolURL string) *userTokens {
	return &userTokens{
		ParabolURL:   parabolURL,
		ClientID:     "client1",
		AccessToken:  "stale",
		RefreshToken: "refresh0",
		ExpiresAt:    time.Now().Add(30 * time.Second),
	}
}

func TestRefreshIsSerializedAcrossNodes(t *testing.T) {
	parabol := newFakeParabol(t)
	parabol.refreshDelay = 200 * time.Millisecond
	api := newFakeAPI()
	nodes := []*Plugin{newTestPlugin(api, parabol.URL, ""), newTestPlugin(api, parabol.URL, "")}
	storeTestTokens(t, nodes[0], "user1", expiringTokens(parabol.URL))

	var wg sync.WaitGroup
	accessTokens := make([]string, 8)
	errs := make([]error, 8)
	for i := range accessTokens {
		wg.Go(func() {
			accessTokens[i], errs[i] = nodes[i%2].accessToken(context.Background(), "user1")
		})
	}
	wg.Wait()

	if parabol.refreshes.Load() != 1 {
		t.Fatalf("refreshed %d times", parabol.refreshes.Load())
	}
	for i := range accessTokens {
		if errs[i] != nil || accessTokens[i] != "access1" {
			t.Errorf("caller %d got %q, %v", i, accessTokens[i], errs[i])
		}
	}
	tokens, _ := nodes[1].loadUserTokens("user1", parabol.URL)
	if tokens.RefreshToken != "refresh1" {
		t.Errorf("rotated refresh token not stored: %+v", tokens)
	}
	if lock, _ := api.KVGet(refreshLockKey("user1")); lock != nil {
		t.Error("refresh lock was not released")
	}
}

func TestRefreshWaitsForHeldLock(t *testing.T) {
	parabol := newFakeParabol(t)
	p := newTestPlugin(newFakeAPI(), parabol.URL, "")
	storeTestTokens(t, p, "user1", expiringTokens(parabol.URL))

	unlock, err := p.lockRefresh(context.Background(), "user1")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, err := p.accessToken(ctx, "user1"); err == nil {
		t.Fatal("refreshed while another caller held the lock")
	}
	if parabol.refreshes.Load() != 0 {
		t.Fatal("called Parabol while another caller held the lock")
	}
	unlock()
	if accessToken, err := p.accessToken(context.Background(), "user1"); err != nil || accessToken != "access1" {
		t.Errorf("after unlock got %q, %v", accessToken, err)
	}
}

func TestRefreshInvalidGrantDisconnects(t *testing.T) {
	parabol := newFakeParabol(t)
	parabol.refreshError = "invalid_grant"
	p := newTestPlugin(newFakeAPI(), parabol.URL, "")
	storeTestTokens(t, p, "user1", expiringTokens(parabol.URL))

	if _, err := p.accessToken(context.Background(), "user1"); err != errNotConnected {
		t.Fatalf("got %v", err)
	}
	if tokens, _ := p.loadUserTokens("user1", parabol.URL); tokens != nil {
		t.Error("tokens kept after invalid_grant")
	}
}

func TestDisconnectDeletesTokens(t *testing.T) {
	p := newTestPlugin(newFakeAPI(), "https://parabol.example.com", "")
	storeTestTokens(t, p, "user1", expiringTokens("https://parabol.example.com"))
	res := serve(p, newUserRequest(http.MethodPost, "/disconnect", "user1", nil))
	if res.Code != http.StatusNoContent {
		t.Fatalf("got %d", res.Code)
	}
	if tokens, _ := p.loadUserTokens("user1", "https://parabol.example.com"); tokens != nil {
		t.Error("tokens kept after disconnect")
	}
}
