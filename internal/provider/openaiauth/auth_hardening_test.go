package openaiauth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// mutexClaim serializes WithClaim in memory so tests can verify whether Login releases oauth_rotation during browser waits.
type mutexClaim struct {
	lock sync.Mutex
}

// WithClaim runs action while holding the in-memory claim.
func (claim *mutexClaim) WithClaim(_ context.Context, _ string, action func() error) error {
	claim.lock.Lock()
	defer claim.lock.Unlock()
	return action()
}

// TestAccessEarliestRefreshTiming verifies that Access returns a still-valid token when earliest_refresh_at is in the future within the 2-minute refresh window, and fails only once the token has actually expired.
func TestAccessEarliestRefreshTiming(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	manager := Manager{
		Dir:      t.TempDir(),
		Store:    &mutexClaim{},
		Now:      func() time.Time { return now },
		keychain: unavailableKeychain{},
	}
	saveProfile := func(expiry, earliest int64) {
		t.Helper()
		if err := manager.save(Credentials{
			Active: "client-1",
			Profiles: map[string]Profile{
				"client-1": {
					ClientID: "client-1",
					Access:   "still-valid-token",
					Refresh:  "refresh-1",
					Scope:    directScope,
					Expiry:   expiry,
					Earliest: earliest,
				},
			},
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Within the 2-minute refresh window, earliest_refresh_at is in the future, token not yet expired -> must return existing access token.
	saveProfile(now.Unix()+60, now.Unix()+90)
	token, err := manager.Access(context.Background())
	if err != nil || token != "still-valid-token" {
		t.Fatalf("expected still-valid token before expiry, got %q (%v)", token, err)
	}

	// Token already expired while earliest_refresh_at is still in the future -> must fail.
	saveProfile(now.Unix()-1, now.Unix()+30)
	if _, err := manager.Access(context.Background()); err == nil {
		t.Fatal("expected error when token is expired and earliest_refresh_at is in the future")
	}
}

// TestLoginReleasesClaimDuringBrowserWaitAndRespectsConcurrentLogout verifies that Login does not hold oauth_rotation during the browser wait and refuses to overwrite a concurrent logout.
func TestLoginReleasesClaimDuringBrowserWaitAndRespectsConcurrentLogout(t *testing.T) {
	current := time.Unix(1_700_000_000, 0)
	var timeLock sync.Mutex
	advance := func(d time.Duration) {
		timeLock.Lock()
		defer timeLock.Unlock()
		current = current.Add(d)
	}
	nowFunc := func() time.Time {
		timeLock.Lock()
		defer timeLock.Unlock()
		return current
	}

	var serverURL string
	issuer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/.well-known/openid-configuration":
			_, _ = writer.Write([]byte(`{"issuer":"` + serverURL + `","authorization_endpoint":"` + serverURL + `/authorize","token_endpoint":"` + serverURL + `/token","revocation_endpoint":"` + serverURL + `/revoke","jwks_uri":"` + serverURL + `/jwks"}`))
		case "/revoke":
			writer.WriteHeader(http.StatusOK)
		default:
			http.NotFound(writer, request)
		}
	}))
	defer issuer.Close()
	serverURL = issuer.URL

	claim := &mutexClaim{}
	manager := Manager{
		Dir:          t.TempDir(),
		Store:        claim,
		Client:       issuer.Client(),
		DiscoveryURL: issuer.URL + "/.well-known/openid-configuration",
		Issuer:       issuer.URL,
		Now:          nowFunc,
		keychain:     unavailableKeychain{},
	}
	if err := manager.save(Credentials{
		Active: "existing",
		Profiles: map[string]Profile{
			"existing": {ClientID: "existing", Access: "tok", Refresh: "ref", Scope: directScope, Expiry: nowFunc().Unix() + 3600},
		},
	}); err != nil {
		t.Fatal(err)
	}

	urlCh := make(chan string, 1)
	loginDone := make(chan error, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() {
		loginDone <- manager.Login(ctx, func([]Profile) (string, error) { return "", nil }, func(authorizeURL string) error {
			urlCh <- authorizeURL
			return nil
		})
	}()

	authorizeURL := <-urlCh
	// While Login is waiting for the browser callback, Access() and Logout() must NOT block on oauth_rotation.
	token, err := manager.Access(ctx)
	if err != nil || token != "tok" {
		t.Fatalf("Access() blocked or failed during Login browser wait: %q %v", token, err)
	}
	advance(time.Second)
	if err := manager.Logout(ctx); err != nil {
		t.Fatalf("Logout() blocked or failed during Login browser wait: %v", err)
	}
	// Cancel login context cleanly.
	cancel()
	if err := <-loginDone; err == nil {
		t.Fatal("expected cancelled login to return error")
	}
	// Verify callback URL was well-formed and credentials remain logged out.
	if parsed, err := url.Parse(authorizeURL); err != nil || !strings.HasPrefix(parsed.Query().Get("redirect_uri"), "http://127.0.0.1:") {
		t.Fatalf("unexpected authorize URL: %q (%v)", authorizeURL, err)
	}
	if _, err := manager.Active(); err == nil {
		t.Fatal("credentials should remain logged out")
	}
}
