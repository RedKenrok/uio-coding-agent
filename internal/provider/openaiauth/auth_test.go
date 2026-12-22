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
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// memory is an in-memory Metadata implementation. Its claim is a real mutex, so tests can check that token rotation is serialized.
type memory struct {
	claim sync.Mutex
}

// WithClaim runs operation while holding the claim mutex, standing in for the cross-process claim of the real store.
func (store *memory) WithClaim(_ context.Context, _ string, operation func() error) error {
	store.claim.Lock()
	defer store.claim.Unlock()
	return operation()
}

// sign builds an ID token for the given client and nonce, signed with key, and returns it with the matching key set as the issuer would publish it.
func sign(t *testing.T, key *rsa.PrivateKey, client, nonce string) (string, string) {
	t.Helper()
	encode := base64.RawURLEncoding.EncodeToString
	header, _ := textutil.EncodeJSON(map[string]string{"alg": "RS256", "kid": "test"})
	body, _ := textutil.EncodeJSON(map[string]any{"iss": "https://auth.openai.com", "aud": client, "sub": "subject", "email": "test@example.invalid", "nonce": nonce, "exp": time.Now().Add(time.Hour).Unix()})
	prefix := encode(header) + "." + encode(body)
	digest := sha256.Sum256([]byte(prefix))
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	jwks, _ := textutil.EncodeJSON(map[string]any{"keys": []any{map[string]string{"kty": "RSA", "kid": "test", "alg": "RS256", "n": encode(key.N.Bytes()), "e": "AQAB"}}})
	return prefix + "." + encode(signature), string(jwks)
}

// TestValidateID protects that a valid ID token is accepted and that a wrong issuer, audience, nonce or signature is refused.
func TestValidateID(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	token, keys := sign(t, key, "issued", "nonce")
	if subject, _, err := ValidateID(token, keys, "https://auth.openai.com", "issued", "nonce"); err != nil || subject != "subject" {
		t.Fatal(err)
	}
	for _, bad := range []struct {
		token  string
		issuer string
		client string
		nonce  string
	}{{token, "https://evil.invalid", "issued", "nonce"}, {token, "https://auth.openai.com", "wrong", "nonce"}, {token, "https://auth.openai.com", "issued", "wrong"}, {token + "x", "https://auth.openai.com", "issued", "nonce"}} {
		if _, _, err := ValidateID(bad.token, keys, bad.issuer, bad.client, bad.nonce); err == nil {
			t.Fatal("accepted invalid token")
		}
	}
}

// TestRefreshRotationAndPermissions protects that concurrent refreshes use the single-use refresh token once, that the credentials file stays private, and that logout revokes and removes the credentials.
func TestRefreshRotationAndPermissions(t *testing.T) {
	var server *httptest.Server
	var mutex sync.Mutex
	refreshes := 0
	server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/discovery":
			if err := json.NewEncoder(writer).Encode(Discovery{Issuer: server.URL, Authorize: server.URL + "/authorize", Token: server.URL + "/token", Revoke: server.URL + "/revoke", JWKS: server.URL + "/jwks"}); err != nil {
				t.Fatal(err)
			}
		case "/token":
			if err := request.ParseForm(); err != nil {
				t.Fatal(err)
			}
			if request.Form.Get("client_id") != "issued" || request.Form.Get("refresh_token") != "refresh-old" || request.Form.Get("resource") != Resource || request.Form.Get("scope") != "" {
				t.Errorf("wrong refresh form %v", request.Form)
			}
			mutex.Lock()
			refreshes++
			mutex.Unlock()
			if err := json.NewEncoder(writer).Encode(map[string]any{"access_token": "access-new", "refresh_token": "refresh-new", "token_type": "Bearer", "expires_in": 3600, "scope": directScope}); err != nil {
				t.Fatal(err)
			}
		case "/revoke":
			writer.WriteHeader(http.StatusOK)
		}
	}))
	defer server.Close()
	manager := Manager{Dir: t.TempDir(), Store: &memory{}, DiscoveryURL: server.URL + "/discovery", Issuer: server.URL, keychain: unavailableKeychain{}}
	if err := manager.save(Credentials{Active: "issued", Profiles: map[string]Profile{"issued": {ClientID: "issued", Subject: "subject", Access: "access-old", Refresh: "refresh-old", Scope: directScope, Expiry: time.Now().Unix()}}}); err != nil {
		t.Fatal(err)
	}
	var waitGroup sync.WaitGroup
	for i := 0; i < 8; i++ {
		waitGroup.Add(1)
		go func() {
			defer waitGroup.Done()
			key, err := manager.Access(context.Background())
			if err != nil || key != "access-new" {
				t.Errorf("%s %v", key, err)
			}
		}()
	}
	waitGroup.Wait()
	mutex.Lock()
	count := refreshes
	mutex.Unlock()
	if count != 1 {
		t.Fatal("refresh token reused", count)
	}
	credentials, err := manager.read()
	if err != nil || credentials.Profiles["issued"].Refresh != "refresh-new" {
		t.Fatal(err, credentials)
	}
	info, _ := os.Stat(filepath.Join(manager.Dir, "credentials.json"))
	if info.Mode().Perm() != 0600 {
		t.Fatal(info.Mode())
	}
	if err = manager.Logout(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Join(manager.Dir, "credentials.json")); !os.IsNotExist(err) {
		t.Fatal("logout kept credentials")
	}
}

// TestLoginPKCEAndState protects the sign-in flow: the authorization request carries the expected parameters, a callback with the wrong state is refused, the PKCE verifier matches the challenge, and the issued client and subject are stored.
func TestLoginPKCEAndState(t *testing.T) {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	var server *httptest.Server
	var nonce, challenge, redirect string
	server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/discovery":
			if err := json.NewEncoder(writer).Encode(Discovery{Issuer: server.URL, Authorize: server.URL + "/authorize", Token: server.URL + "/token", Revoke: server.URL + "/revoke", JWKS: server.URL + "/jwks"}); err != nil {
				t.Fatal(err)
			}
		case "/token":
			if err := request.ParseForm(); err != nil {
				t.Fatal(err)
			}
			digest := sha256.Sum256([]byte(request.Form.Get("code_verifier")))
			if base64.RawURLEncoding.EncodeToString(digest[:]) != challenge || request.Form.Get("client_id") != "issued" || request.Form.Get("redirect_uri") != redirect {
				t.Error("PKCE or issued client mismatch")
			}
			token, _ := sign(t, key, "issued", nonce)
			parts := strings.Split(token, ".")
			body, _ := base64.RawURLEncoding.DecodeString(parts[1])
			var claims map[string]any
			if err := json.Unmarshal(body, &claims); err != nil {
				t.Fatal(err)
			}
			claims["iss"] = server.URL
			body, _ = textutil.EncodeJSON(claims)
			prefix := parts[0] + "." + base64.RawURLEncoding.EncodeToString(body)
			hash := sha256.Sum256([]byte(prefix))
			signature, _ := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, hash[:])
			token = prefix + "." + base64.RawURLEncoding.EncodeToString(signature)
			if err := json.NewEncoder(writer).Encode(map[string]any{"access_token": "access", "refresh_token": "refresh", "id_token": token, "token_type": "Bearer", "expires_in": 3600, "scope": directScope}); err != nil {
				t.Fatal(err)
			}
		case "/jwks":
			_, keys := sign(t, key, "issued", nonce)
			if _, err := writer.Write([]byte(keys)); err != nil {
				t.Fatal(err)
			}
		}
	}))
	defer server.Close()
	metadataStore := &memory{}
	manager := Manager{Dir: t.TempDir(), Store: metadataStore, DiscoveryURL: server.URL + "/discovery", Issuer: server.URL, keychain: unavailableKeychain{}}
	err := manager.Login(context.Background(), func([]Profile) (string, error) { return "", nil }, func(link string) error {
		parsed, err := url.Parse(link)
		if err != nil {
			return err
		}
		query := parsed.Query()
		nonce = query.Get("nonce")
		challenge = query.Get("code_challenge")
		redirect = query.Get("redirect_uri")
		if query.Get("client_id") != "dynamic_agent_client" || query.Get("ext_agent_host_id") == "" || query.Get("resource") != Resource || query.Get("agent_name_hint") != "uio" {
			return errors.New("wrong authorization query")
		}
		bad, err := http.Get(redirect + "?state=wrong&code=bad")
		if err != nil {
			return err
		}
		// The operation's result is already determined; closing this handle is cleanup only.
		_ = bad.Body.Close()
		if bad.StatusCode != http.StatusBadRequest {
			return errors.New("accepted bad state")
		}
		value := url.Values{"state": {query.Get("state")}, "code": {"code"}, "client_id": {"issued"}}
		response, err := http.Get(redirect + "?" + value.Encode())
		if err == nil {
			// The operation's result is already determined; closing this handle is cleanup only.
			_ = response.Body.Close()
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	credentials, err := manager.read()
	if err != nil || credentials.Active != "issued" || credentials.Profiles["issued"].Subject != "subject" {
		t.Fatal(err, credentials)
	}
	// The host identity and the registration live outside the database, so a new database keeps them.
	identity, err := manager.readHost()
	if err != nil || !strings.HasPrefix(identity.ID, "urn:uuid:") || identity.Registrations["issued"]["sub"] != "subject" {
		t.Fatal(err, identity)
	}
	if again, err := manager.hostID(); err != nil || again != identity.ID {
		t.Fatal("host ID changed", again, err)
	}
}

// TestUnsafeCredentialFile protects that a symlinked credentials file is never followed.
func TestUnsafeCredentialFile(t *testing.T) {
	manager := Manager{Dir: t.TempDir(), keychain: unavailableKeychain{}}
	target := filepath.Join(t.TempDir(), "tokens")
	if err := os.WriteFile(target, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(manager.Dir, "credentials.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.read(); err == nil {
		t.Fatal("followed credentials symlink")
	}
}

// TestCredentialsFromNewerVersion protects a user who goes back to an older uio: a credentials file in a newer format reads as no sign-in, so the run asks for "uio login chatgpt" instead of failing, and logout still removes the file.
func TestCredentialsFromNewerVersion(t *testing.T) {
	manager := Manager{Dir: t.TempDir(), Store: &memory{}, keychain: unavailableKeychain{}}
	path := filepath.Join(manager.Dir, "credentials.json")
	if err := os.WriteFile(path, []byte(`{"version":2,"active":"a","profiles":{"a":{"access_token":"x"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Active(); !errors.Is(err, ErrNotSignedIn) {
		t.Fatal(err)
	}
	if err := manager.Logout(context.Background()); err == nil || !strings.Contains(err.Error(), "could not be read") {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("logout kept the unreadable file", err)
	}
}
