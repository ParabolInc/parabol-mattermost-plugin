package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/mattermost/mattermost/server/public/model"
	"github.com/mattermost/mattermost/server/public/plugin/plugintest"
)

const testSiteURL = "https://mattermost.example.com"

type kvEntry struct {
	value     []byte
	expiresAt time.Time
}

type fakeAPI struct {
	*plugintest.API
	mu             sync.Mutex
	kv             map[string]kvEntry
	channelMembers map[string]bool
	posts          []*model.Post
}

func newFakeAPI() *fakeAPI {
	return &fakeAPI{
		API:            &plugintest.API{},
		kv:             map[string]kvEntry{},
		channelMembers: map[string]bool{},
	}
}

func (f *fakeAPI) liveValue(key string) []byte {
	entry, found := f.kv[key]
	if !found {
		return nil
	}
	if !entry.expiresAt.IsZero() && time.Now().After(entry.expiresAt) {
		delete(f.kv, key)
		return nil
	}
	return entry.value
}

func (f *fakeAPI) KVGet(key string) ([]byte, *model.AppError) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.liveValue(key), nil
}

func (f *fakeAPI) KVSet(key string, value []byte) *model.AppError {
	_, appErr := f.KVSetWithOptions(key, value, model.PluginKVSetOptions{})
	return appErr
}

func (f *fakeAPI) KVSetWithExpiry(key string, value []byte, expireInSeconds int64) *model.AppError {
	_, appErr := f.KVSetWithOptions(key, value, model.PluginKVSetOptions{ExpireInSeconds: expireInSeconds})
	return appErr
}

func (f *fakeAPI) KVSetWithOptions(key string, value []byte, options model.PluginKVSetOptions) (bool, *model.AppError) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if options.Atomic && !bytes.Equal(f.liveValue(key), options.OldValue) {
		return false, nil
	}
	if value == nil {
		delete(f.kv, key)
		return true, nil
	}
	entry := kvEntry{value: value}
	if options.ExpireInSeconds > 0 {
		entry.expiresAt = time.Now().Add(time.Duration(options.ExpireInSeconds) * time.Second)
	}
	f.kv[key] = entry
	return true, nil
}

func (f *fakeAPI) KVCompareAndSet(key string, oldValue, newValue []byte) (bool, *model.AppError) {
	return f.KVSetWithOptions(key, newValue, model.PluginKVSetOptions{Atomic: true, OldValue: oldValue})
}

func (f *fakeAPI) KVCompareAndDelete(key string, oldValue []byte) (bool, *model.AppError) {
	return f.KVSetWithOptions(key, nil, model.PluginKVSetOptions{Atomic: true, OldValue: oldValue})
}

func (f *fakeAPI) KVDelete(key string) *model.AppError {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.kv, key)
	return nil
}

func (f *fakeAPI) GetConfig() *model.Config {
	config := &model.Config{}
	config.SetDefaults()
	siteURL := testSiteURL
	config.ServiceSettings.SiteURL = &siteURL
	return config
}

func (f *fakeAPI) GetPluginID() string {
	return manifest.Id
}

func (f *fakeAPI) GetUser(userID string) (*model.User, *model.AppError) {
	return &model.User{Id: userID}, nil
}

func (f *fakeAPI) GetChannelMember(channelID, userID string) (*model.ChannelMember, *model.AppError) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.channelMembers[channelID+":"+userID] {
		return nil, model.NewAppError("GetChannelMember", "not_found", nil, "", http.StatusNotFound)
	}
	return &model.ChannelMember{ChannelId: channelID, UserId: userID}, nil
}

func (f *fakeAPI) CreatePost(post *model.Post) (*model.Post, *model.AppError) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.posts = append(f.posts, post)
	return post, nil
}

func (f *fakeAPI) postCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.posts)
}

func (f *fakeAPI) LogError(string, ...any) {}
func (f *fakeAPI) LogWarn(string, ...any)  {}

func newTestPlugin(api *fakeAPI, parabolURL, parabolToken string) *Plugin {
	p := &Plugin{}
	p.SetAPI(api)
	p.setConfiguration(&configuration{ParabolURL: parabolURL, ParabolToken: parabolToken})
	p.router = p.initRouter()
	return p
}

func serve(p *Plugin, req *http.Request) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	p.router.ServeHTTP(recorder, req)
	return recorder
}

func newUserRequest(method, target, userID string, body []byte) *http.Request {
	req := httptest.NewRequest(method, target, bytes.NewReader(body))
	if userID != "" {
		req.Header.Set("Mattermost-User-ID", userID)
	}
	return req
}

func storeTestTokens(t *testing.T, p *Plugin, userID string, tokens *userTokens) {
	t.Helper()
	if err := p.storeUserTokens(userID, tokens); err != nil {
		t.Fatal(err)
	}
}
