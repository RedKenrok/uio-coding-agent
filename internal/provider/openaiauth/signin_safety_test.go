package openaiauth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// issuerServer is a fake issuer whose token endpoint replaces the refresh token on each exchange. An exchange returns an ID token while failKeys is set, and the signing keys then answer HTTP 503.
type issuerServer struct {
	*httptest.Server
	failKeys  bool
	refreshes []string
	revoked   []string
}

// newIssuer starts an issuerServer that stops when the test ends.
func newIssuer(t *testing.T) *issuerServer {
	issuer := &issuerServer{}
	issuer.Server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_ = request.ParseForm()
		switch request.URL.Path {
		case "/discovery":
			_ = json.NewEncoder(writer).Encode(Discovery{Issuer: issuer.URL, Authorize: issuer.URL + "/authorize", Token: issuer.URL + "/token", Revoke: issuer.URL + "/revoke", JWKS: issuer.URL + "/jwks"})
		case "/token":
			issuer.refreshes = append(issuer.refreshes, request.Form.Get("refresh_token"))
			answer := map[string]any{"access_token": "access-new", "refresh_token": "refresh-new", "token_type": "Bearer", "expires_in": 3600, "scope": directScope}
			if issuer.failKeys {
				answer["id_token"] = "unchecked"
			}
			_ = json.NewEncoder(writer).Encode(answer)
		case "/jwks":
			writer.WriteHeader(http.StatusServiceUnavailable)
		case "/revoke":
			issuer.revoked = append(issuer.revoked, request.Form.Get("token"))
		}
	}))
	t.Cleanup(issuer.Close)
	return issuer
}

// signIn returns credentials with one profile that holds the given refresh token and expires after lifetime.
func signIn(refresh string, lifetime time.Duration) Credentials {
	return Credentials{Active: "issued", Profiles: map[string]Profile{"issued": {ClientID: "issued", Subject: "subject", Access: "access-" + refresh, Refresh: refresh, Scope: directScope, Expiry: time.Now().Add(lifetime).Unix()}}}
}

// TestFailedCheckKeepsTheNewRefreshToken protects the sign-in when a step after the token exchange fails: the issuer replaced the refresh token already, so the next call must send the new one.
func TestFailedCheckKeepsTheNewRefreshToken(t *testing.T) {
	issuer := newIssuer(t)
	issuer.failKeys = true
	manager := Manager{Dir: t.TempDir(), Store: &memory{}, DiscoveryURL: issuer.URL + "/discovery", Issuer: issuer.URL, keychain: &memoryKeychain{}}
	if err := manager.save(signIn("refresh-old", 0)); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Access(context.Background()); err == nil {
		t.Fatal("an unchecked ID token was accepted")
	}
	if profile, err := manager.Active(); err != nil || profile.Access != "access-refresh-old" {
		t.Fatal("the unchecked access token was stored", profile.Access, err)
	}
	issuer.failKeys = false
	var obtained []string
	manager.Obtained = func(access, refresh string) { obtained = append(obtained, access, refresh) }
	if access, err := manager.Access(context.Background()); err != nil || access != "access-new" {
		t.Fatal(access, err)
	}
	if strings.Join(issuer.refreshes, " ") != "refresh-old refresh-new" || strings.Join(obtained, " ") != "access-new refresh-new" {
		t.Fatal(issuer.refreshes, obtained)
	}
}

// TestLogoutWithLockedKeychain protects logout in a session that cannot use the Keychain: it reports the sign-in that stays there, and a system without a Keychain item still signs out normally.
func TestLogoutWithLockedKeychain(t *testing.T) {
	issuer := newIssuer(t)
	keychain := &memoryKeychain{}
	manager := Manager{Dir: t.TempDir(), Store: &memory{}, DiscoveryURL: issuer.URL + "/discovery", Issuer: issuer.URL, keychain: keychain}
	if err := manager.save(signIn("first", time.Hour)); err != nil {
		t.Fatal(err)
	}
	keychain.unavailable = true
	if err := manager.Logout(context.Background()); err == nil || !strings.Contains(err.Error(), "still holds a ChatGPT sign-in") {
		t.Fatal(err)
	}
	// A sign-in made while the Keychain is locked goes to the file and wins after the unlock.
	if err := manager.save(signIn("second", time.Hour)); err != nil {
		t.Fatal(err)
	}
	keychain.unavailable = false
	if access, err := manager.Access(context.Background()); err != nil || access != "access-second" {
		t.Fatal(access, err)
	}
	if err := manager.Logout(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(issuer.revoked) != 2 {
		t.Fatal("logout must revoke both stored sign-ins:", issuer.revoked)
	}
	if _, err := manager.Active(); err == nil {
		t.Fatal("logout kept a sign-in")
	}
	keychain.unavailable = true
	if err := manager.save(signIn("third", time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := manager.Logout(context.Background()); err != nil {
		t.Fatal(err)
	}
}
