package openaiauth

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// memoryKeychain is an in-memory keychainBackend for verifying Keychain sign-in, file migration on refresh, logout, and unavailable fallback.
type memoryKeychain struct {
	mutex       sync.Mutex
	items       map[string][]byte
	unavailable bool
}

// Read returns stored bytes or errKeychainNotFound / errKeychainUnavailable.
func (backend *memoryKeychain) Read(account string) ([]byte, error) {
	backend.mutex.Lock()
	defer backend.mutex.Unlock()
	if backend.unavailable {
		return nil, errKeychainUnavailable
	}
	data, ok := backend.items[account]
	if !ok {
		return nil, errKeychainNotFound
	}
	return append([]byte(nil), data...), nil
}

// Write stores bytes in memory unless unavailable is set.
func (backend *memoryKeychain) Write(account string, data []byte) error {
	backend.mutex.Lock()
	defer backend.mutex.Unlock()
	if backend.unavailable {
		return errKeychainUnavailable
	}
	if backend.items == nil {
		backend.items = map[string][]byte{}
	}
	backend.items[account] = append([]byte(nil), data...)
	return nil
}

// Delete removes account from memory unless unavailable is set.
func (backend *memoryKeychain) Delete(account string) error {
	backend.mutex.Lock()
	defer backend.mutex.Unlock()
	if backend.unavailable {
		return errKeychainUnavailable
	}
	if _, ok := backend.items[account]; !ok {
		return errKeychainNotFound
	}
	delete(backend.items, account)
	return nil
}

// Exists reports whether account is stored in memory, also while the Keychain is unavailable, as macOS does for a locked one.
func (backend *memoryKeychain) Exists(account string) (bool, error) {
	backend.mutex.Lock()
	defer backend.mutex.Unlock()
	_, ok := backend.items[account]
	return ok, nil
}

// TestKeychainMigrationRefreshLogoutAndFallback verifies Plan 1 Item 5: credentials migrate from credentials.json into the Keychain on refresh (removing the file), logout leaves no file or Keychain entry, and an unavailable Keychain falls back to credentials.json.
func TestKeychainMigrationRefreshLogoutAndFallback(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/discovery":
			_ = json.NewEncoder(writer).Encode(Discovery{Issuer: server.URL, Authorize: server.URL + "/authorize", Token: server.URL + "/token", Revoke: server.URL + "/revoke", JWKS: server.URL + "/jwks"})
		case "/token":
			_ = json.NewEncoder(writer).Encode(map[string]any{"access_token": "fresh-access", "refresh_token": "fresh-refresh", "token_type": "Bearer", "expires_in": 3600, "scope": directScope})
		case "/revoke":
			writer.WriteHeader(http.StatusOK)
		}
	}))
	defer server.Close()

	dir := t.TempDir()
	keychain := &memoryKeychain{}
	// Seed a legacy credentials.json file on disk.
	legacyManager := Manager{Dir: dir, Store: &memory{}, DiscoveryURL: server.URL + "/discovery", Issuer: server.URL, keychain: unavailableKeychain{}}
	if err := legacyManager.save(Credentials{
		Active:   "issued",
		Profiles: map[string]Profile{"issued": {ClientID: "issued", Subject: "sub", Access: "old-access", Refresh: "old-refresh", Scope: directScope, Expiry: time.Now().Unix()}},
	}); err != nil {
		t.Fatal(err)
	}
	credFile := filepath.Join(dir, "credentials.json")
	if _, err := os.Stat(credFile); err != nil {
		t.Fatal("expected legacy credentials.json before migration", err)
	}

	// Token refresh reads the legacy file, writes into the Keychain, and removes credentials.json.
	manager := Manager{Dir: dir, Store: &memory{}, DiscoveryURL: server.URL + "/discovery", Issuer: server.URL, keychain: keychain}
	access, err := manager.Access(context.Background())
	if err != nil || access != "fresh-access" {
		t.Fatalf("Access() = %q, %v", access, err)
	}
	if _, err := os.Stat(credFile); !os.IsNotExist(err) {
		t.Fatalf("expected credentials.json to be removed after migrating to Keychain, stat err=%v", err)
	}
	if exists, _ := keychain.Exists(keychainAccount(dir)); !exists {
		t.Fatal("expected credentials to be stored in Keychain")
	}

	// Logout removes Keychain entry and leaves no credentials.json.
	if err := manager.Logout(context.Background()); err != nil {
		t.Fatal(err)
	}
	if exists, _ := keychain.Exists(keychainAccount(dir)); exists {
		t.Fatal("expected Keychain entry removed on logout")
	}

	// When Keychain is unavailable, save/read fall back to credentials.json.
	keychain.unavailable = true
	if err := manager.save(Credentials{
		Active:   "issued",
		Profiles: map[string]Profile{"issued": {ClientID: "issued", Subject: "sub", Access: "file-access", Refresh: "file-refresh", Scope: directScope, Expiry: time.Now().Unix() + 3600}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(credFile); err != nil {
		t.Fatal("expected credentials.json fallback when Keychain is unavailable", err)
	}
	profile, err := manager.Active()
	if err != nil || profile.Access != "file-access" {
		t.Fatalf("Active() fallback = %+v, %v", profile, err)
	}
}

// TestLoginFixedPortPasteAndTimeout verifies Plan 1 Item 4: --port binds a fixed localhost callback port, pasted callback URLs complete sign-in without hitting HTTP, and abandoned logins time out cleanly.
func TestLoginFixedPortPasteAndTimeout(t *testing.T) {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	var server *httptest.Server
	var nonce string
	_, jwksJSON := sign(t, key, "issued", "init")
	server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/discovery":
			_ = json.NewEncoder(writer).Encode(Discovery{Issuer: server.URL, Authorize: server.URL + "/authorize", Token: server.URL + "/token", Revoke: server.URL + "/revoke", JWKS: server.URL + "/jwks"})
		case "/token":
			encode := base64.RawURLEncoding.EncodeToString
			headerJSON, _ := json.Marshal(map[string]string{"alg": "RS256", "kid": "test"})
			bodyJSON, _ := json.Marshal(map[string]any{"iss": server.URL, "aud": "issued", "sub": "subject", "email": "test@example.invalid", "nonce": nonce, "exp": time.Now().Add(time.Hour).Unix()})
			prefix := encode(headerJSON) + "." + encode(bodyJSON)
			sum := sha256.Sum256([]byte(prefix))
			sig, _ := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
			token := prefix + "." + encode(sig)
			_ = json.NewEncoder(writer).Encode(map[string]any{"id_token": token, "access_token": "pasted-access", "refresh_token": "pasted-refresh", "token_type": "Bearer", "expires_in": 3600, "scope": directScope})
		case "/jwks":
			_, _ = writer.Write([]byte(jwksJSON))
		}
	}))
	defer server.Close()

	// Pick an unused local TCP port to pass as Manager.Port.
	probe, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	fixedPort := probe.Addr().(*net.TCPAddr).Port
	_ = probe.Close()

	pasted := make(chan string, 1)
	keychain := &memoryKeychain{}
	manager := Manager{
		Dir:          t.TempDir(),
		Store:        &memory{},
		DiscoveryURL: server.URL + "/discovery",
		Issuer:       server.URL,
		Port:         fixedPort,
		Timeout:      5 * time.Second,
		Paste: func(ctx context.Context) (string, error) {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case value := <-pasted:
				return value, nil
			}
		},
		keychain: keychain,
	}

	if err := manager.Login(context.Background(), func([]Profile) (string, error) { return "", nil }, func(authorizeURL string) error {
		parsed, parseErr := url.Parse(authorizeURL)
		if parseErr != nil {
			return parseErr
		}
		redirectURI := parsed.Query().Get("redirect_uri")
		if !strings.Contains(redirectURI, ":"+strings.Split(probe.Addr().String(), ":")[1]+"/auth/callback") {
			t.Errorf("expected fixed port %d in redirect_uri %q", fixedPort, redirectURI)
		}
		nonce = parsed.Query().Get("nonce")
		state := parsed.Query().Get("state")
		// Deliver the callback by pasting the URL rather than hitting the HTTP listener.
		pasted <- redirectURI + "?code=auth-code&client_id=issued&state=" + url.QueryEscape(state)
		return nil
	}); err != nil {
		t.Fatalf("pasted SSH login failed: %v", err)
	}
	profile, err := manager.Active()
	if err != nil || profile.Access != "pasted-access" {
		t.Fatalf("unexpected active profile: %+v, %v", profile, err)
	}

	// Verify abandoned login stops after Manager.Timeout.
	timeoutManager := Manager{
		Dir:          t.TempDir(),
		Store:        &memory{},
		DiscoveryURL: server.URL + "/discovery",
		Issuer:       server.URL,
		Timeout:      120 * time.Millisecond,
		keychain:     &memoryKeychain{},
	}
	err = timeoutManager.Login(context.Background(), func([]Profile) (string, error) { return "", nil }, func(string) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("expected timeout error for abandoned login, got: %v", err)
	}
	if errors.Is(err, context.Canceled) {
		t.Fatalf("expected deadline timeout, got cancel: %v", err)
	}
}
