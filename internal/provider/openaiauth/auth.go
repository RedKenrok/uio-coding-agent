// Package openaiauth implements the documented public-client Sign in with ChatGPT flow.
package openaiauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// Resource is the API the access token is requested for, so the token is only valid there.
const Resource = "https://api.openai.com/v1"

// directScope is the scope that allows direct inference calls with the sign-in. A token without it is refused, because it could not run a model.
const directScope = "chatgpt.tokens.use.direct"

// Metadata is what the sign-in needs from the conversation store: a claim that serializes token rotation across processes.
type Metadata interface {
	WithClaim(context.Context, string, func() error) error
}

// Profile is one registered sign-in with its tokens. Earliest is the first time the provider allows a refresh, when it states one.
type Profile struct {
	ClientID string `json:"client_id"`
	Subject  string `json:"sub"`
	Email    string `json:"email"`
	IDToken  string `json:"id_token"`
	Access   string `json:"access_token"`
	Refresh  string `json:"refresh_token"`
	Scope    string `json:"scope"`
	Expiry   int64  `json:"expiry"`
	Earliest int64  `json:"earliest_refresh_at"`
}

// Credentials is the content of the credentials file: every profile and which one is active. Version is the file's format; a file without it was written before formats were numbered and reads as version 1.
type Credentials struct {
	Version int    `json:"version"`
	Active  string `json:"active"`
	// SavedAt is when this copy was stored, in Unix nanoseconds, so the newer of two copies can be used.
	SavedAt  int64              `json:"saved_at,omitempty"`
	Profiles map[string]Profile `json:"profiles"`
}

// Discovery holds the endpoints the issuer publishes. Every endpoint must belong to the issuer, so a tampered document cannot send tokens elsewhere.
type Discovery struct {
	Issuer    string `json:"issuer"`
	Authorize string `json:"authorization_endpoint"`
	Token     string `json:"token_endpoint"`
	Revoke    string `json:"revocation_endpoint"`
	JWKS      string `json:"jwks_uri"`
}

// ErrNotSignedIn reports that no ChatGPT sign-in is stored. The caller adds the remedy, because a person can sign in but an agent can only ask the user to.
var ErrNotSignedIn = errors.New("not signed in")

// defaultLoginTimeout bounds how long Login waits for the OAuth callback before giving up.
const defaultLoginTimeout = 10 * time.Minute

// refreshTimeout bounds a token refresh that an interruption can no longer stop.
const refreshTimeout = 10 * time.Second

// Manager runs the sign-in, token refresh and logout flows. Dir holds the credentials file, Store the shared state, and the remaining fields exist so tests can point it at a fake issuer or control time.
type Manager struct {
	Dir          string
	Store        Metadata
	Client       *http.Client
	DiscoveryURL string
	Issuer       string
	Now          func() time.Time
	// Port binds the OAuth callback listener to 127.0.0.1:Port when positive, so an SSH user can forward that port ahead of time. Zero picks an ephemeral port.
	Port int
	// Timeout bounds how long Login waits for the callback; zero defaults to 10 minutes.
	Timeout time.Duration
	// Paste reads a callback URL pasted by the user (for SSH or --no-browser sign-in) concurrently with the local callback server.
	Paste func(context.Context) (string, error)
	// Obtained receives the tokens of each Access call, so a run can remove them from command output. It may be nil.
	Obtained func(access, refresh string)
	keychain keychainBackend
}

// storeBackend returns the OS Keychain backend, defaulting to the platform Keychain.
func (manager Manager) storeBackend() keychainBackend {
	if manager.keychain != nil {
		return manager.keychain
	}
	return defaultKeychain()
}

// currentTime returns the current time using Manager.Now when configured.
func (manager Manager) currentTime() time.Time {
	if manager.Now != nil {
		return manager.Now()
	}
	return time.Now()
}

// client returns the configured HTTP client, or one that never follows redirects, since a redirect could carry tokens to another host.
func (manager Manager) client() *http.Client {
	if manager.Client != nil {
		return manager.Client
	}
	return &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// discovery fetches the issuer's published endpoints and checks that the issuer and the origin of every endpoint match the expected issuer.
func (manager Manager) discovery(ctx context.Context) (Discovery, error) {
	address := manager.DiscoveryURL
	if address == "" {
		address = "https://auth.openai.com/.well-known/openid-configuration"
	}
	body, err := manager.get(ctx, address)
	if err != nil {
		return Discovery{}, err
	}
	var endpoints Discovery
	if err = json.Unmarshal(body, &endpoints); err != nil {
		return endpoints, errors.New("invalid OAuth discovery")
	}
	issuer := manager.Issuer
	if issuer == "" {
		issuer = "https://auth.openai.com"
	}
	if endpoints.Issuer != issuer {
		return endpoints, errors.New("OAuth issuer mismatch")
	}
	for _, endpoint := range []string{endpoints.Authorize, endpoints.Token, endpoints.Revoke, endpoints.JWKS} {
		parsed, err := url.Parse(endpoint)
		if err != nil || parsed.Scheme+"://"+parsed.Host != issuer {
			return endpoints, errors.New("OAuth discovery endpoint has unexpected origin")
		}
	}
	return endpoints, nil
}

// get fetches a small document from the issuer. The body is bounded to 1 MiB, and errors carry only the status because bodies can echo secrets.
func (manager Manager) get(ctx context.Context, address string) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	response, err := manager.client().Do(request)
	if err != nil {
		return nil, errors.New("OAuth transport failed")
	}
	// The operation's result is already determined; closing this handle is cleanup only.
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil || response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("OAuth HTTP %d", response.StatusCode)
	}
	return body, nil
}

// read loads the newest stored credentials from the OS Keychain and credentials.json. The file is normally only used without a Keychain, but a sign-in made while the Keychain was locked leaves a newer file beside an older Keychain item.
func (manager Manager) read() (Credentials, error) {
	if manager.Dir != "" {
		stored, err := manager.readKeychain()
		if err == nil {
			if file, fileErr := manager.readFile(); fileErr == nil && file.SavedAt > stored.SavedAt {
				return file, nil
			}
			return stored, nil
		}
		if !errors.Is(err, errKeychainNotFound) && !errors.Is(err, errKeychainUnavailable) {
			return stored, err
		}
	}
	return manager.readFile()
}

// readKeychain loads the credentials that the OS Keychain holds.
func (manager Manager) readKeychain() (Credentials, error) {
	content, err := manager.storeBackend().Read(keychainAccount(manager.Dir))
	if err != nil {
		return Credentials{}, err
	}
	return decodeCredentials(content)
}

// readFile loads credentials.json. A missing file means nobody is signed in, but a file that other users can access, or that is not a regular file, is refused because it holds secrets.
func (manager Manager) readFile() (Credentials, error) {
	path := filepath.Join(manager.Dir, "credentials.json")
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return Credentials{Profiles: map[string]Profile{}}, nil
	}
	if err != nil {
		return Credentials{}, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() > 1<<20 {
		return Credentials{}, errors.New("unsafe credentials file")
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return Credentials{}, err
	}
	return decodeCredentials(content)
}

// decodeCredentials reads the stored form of credentials and refuses one that this uio cannot read.
func decodeCredentials(content []byte) (Credentials, error) {
	var credentials Credentials
	if json.Unmarshal(content, &credentials) != nil || credentials.Profiles == nil || credentials.Version > credentialsVersion {
		return Credentials{Profiles: map[string]Profile{}}, errUnreadableCredentials
	}
	return credentials, nil
}

// credentialsVersion is the format of credentials.json that this uio writes. Raise it only for a change an older uio would misread.
const credentialsVersion = 1

// errUnreadableCredentials is a credentials file that this uio cannot read, such as one a newer uio wrote. It counts as no sign-in, so the user is asked to sign in again instead of every request failing, and a new sign-in replaces the file.
var errUnreadableCredentials = fmt.Errorf("the stored ChatGPT sign-in has a form this uio cannot read: %w", ErrNotSignedIn)

// save stores credentials in the OS Keychain when available (removing any legacy credentials.json file after migrating), or falls back to replacing credentials.json atomically with mode 0600.
func (manager Manager) save(credentials Credentials) error {
	credentials.Version = credentialsVersion
	credentials.SavedAt = manager.currentTime().UnixNano()
	encoded, err := textutil.EncodeJSON(credentials)
	if err != nil {
		return err
	}
	if manager.Dir != "" {
		if err := manager.storeBackend().Write(keychainAccount(manager.Dir), encoded); err == nil {
			if removeErr := os.Remove(filepath.Join(manager.Dir, "credentials.json")); removeErr != nil && !os.IsNotExist(removeErr) {
				return removeErr
			}
			return nil
		}
	}
	return manager.writePrivate("credentials.json", encoded)
}

// writePrivate replaces a file in the data directory atomically with owner-only permissions and syncs the folder, so a crash never leaves a half-written or world-readable file.
func (manager Manager) writePrivate(name string, content []byte) error {
	file, err := os.CreateTemp(manager.Dir, "."+name+"-*")
	if err != nil {
		return err
	}
	// The temporary file may already have been renamed on success.
	defer func() { _ = os.Remove(file.Name()) }()
	if err = file.Chmod(0600); err == nil {
		_, err = file.Write(content)
	}
	if err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(file.Name(), filepath.Join(manager.Dir, name)); err != nil {
		return err
	}
	directory, err := os.Open(manager.Dir)
	if err != nil {
		return err
	}
	// The operation's result is already determined; closing this handle is cleanup only.
	defer func() { _ = directory.Close() }()
	return directory.Sync()
}

// random returns 32 random bytes in URL-safe text, for the state, nonce and PKCE verifier of a sign-in.
func random() (string, error) {
	buffer := make([]byte, 32)
	_, err := rand.Read(buffer)
	return base64.RawURLEncoding.EncodeToString(buffer), err
}

// hasScope reports whether a space-separated scope list grants direct inference.
func hasScope(scopes string) bool {
	for _, scope := range strings.Fields(scopes) {
		if scope == directScope {
			return true
		}
	}
	return false
}

// exchange posts a token request (a code exchange or a refresh) and returns the profile updated with the new tokens. A response that does not grant direct inference is refused, an ID token is validated when present, and the account must not change between sign-ins. received, when set, gets the new refresh token before those checks: the issuer has already replaced the old one, so a check that fails must not lose it.
func (manager Manager) exchange(ctx context.Context, endpoints Discovery, form url.Values, profile Profile, nonce string, received func(refresh string) error) (Profile, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoints.Token, strings.NewReader(form.Encode()))
	if err != nil {
		return profile, err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := manager.client().Do(request)
	if err != nil {
		return profile, errors.New("OAuth token exchange failed")
	}
	// The operation's result is already determined; closing this handle is cleanup only.
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil || response.StatusCode != http.StatusOK {
		return profile, fmt.Errorf("OAuth token HTTP %d; sign in again if registration expired", response.StatusCode)
	}
	var token struct {
		Access   string `json:"access_token"`
		Refresh  string `json:"refresh_token"`
		ID       string `json:"id_token"`
		Type     string `json:"token_type"`
		Scope    string `json:"scope"`
		Expires  int64  `json:"expires_in"`
		Earliest int64  `json:"earliest_refresh_at"`
	}
	decodeErr := json.Unmarshal(body, &token)
	if decodeErr == nil && token.Refresh != "" && received != nil {
		if err = received(token.Refresh); err != nil {
			return profile, err
		}
	}
	if decodeErr != nil || token.Access == "" || token.Refresh == "" || !strings.EqualFold(token.Type, "Bearer") || token.Expires <= 0 {
		return profile, errors.New("invalid OAuth token response")
	}
	if !hasScope(token.Scope) {
		return profile, ErrPlanNotGranted
	}
	if token.ID != "" {
		keys, err := manager.get(ctx, endpoints.JWKS)
		if err != nil {
			return profile, err
		}
		subject, email, err := ValidateID(token.ID, string(keys), endpoints.Issuer, profile.ClientID, nonce)
		if err != nil {
			return profile, err
		}
		if profile.Subject != "" && profile.Subject != subject {
			return profile, errors.New("OAuth account changed; create a separate registration")
		}
		profile.Subject = subject
		profile.Email = email
		profile.IDToken = token.ID
	} else if nonce != "" {
		return profile, errors.New("ID token missing from sign-in")
	}
	profile.Access = token.Access
	profile.Refresh = token.Refresh
	profile.Scope = token.Scope
	profile.Expiry = manager.currentTime().Unix() + token.Expires
	profile.Earliest = token.Earliest
	return profile, nil
}

// parseCallbackInput extracts OAuth query parameters from a pasted callback URL or query string and verifies that its state matches expectedState.
func parseCallbackInput(raw, expectedState string) (url.Values, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("empty callback URL")
	}
	var query url.Values
	if parsed, err := url.Parse(trimmed); err == nil && parsed.RawQuery != "" {
		query = parsed.Query()
	} else {
		parsedQuery, err := url.ParseQuery(strings.TrimPrefix(trimmed, "?"))
		if err != nil {
			return nil, errors.New("invalid callback URL")
		}
		query = parsedQuery
	}
	if query.Get("state") != expectedState {
		return nil, errors.New("callback state mismatch")
	}
	if query.Get("code") == "" && query.Get("error") == "" {
		return nil, errors.New("callback URL is missing the authorization code")
	}
	return query, nil
}

// awaitLoginCallback waits for the OAuth callback from either the local HTTP listener or the optional terminal paste reader.
func (manager Manager) awaitLoginCallback(ctx context.Context, state string, callback chan url.Values, serveErr <-chan error) (url.Values, error) {
	pasteErr := make(chan error, 1)
	if manager.Paste != nil {
		go func() {
			for {
				pasted, readErr := manager.Paste(ctx)
				if readErr != nil {
					pasteErr <- readErr
					return
				}
				parsedQuery, parseErr := parseCallbackInput(pasted, state)
				if parseErr != nil {
					continue
				}
				select {
				case callback <- parsedQuery:
				default:
				}
				return
			}
		}()
	}
	select {
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, errors.New("ChatGPT sign-in timed out")
		}
		return nil, ctx.Err()
	case err := <-serveErr:
		return nil, fmt.Errorf("sign-in callback server: %w", err)
	case err := <-pasteErr:
		return nil, err
	case query := <-callback:
		return query, nil
	}
}

// Login runs the browser sign-in. choose picks the registration to use (or a new one) from the known profiles, and show tells the user which address to open. The oauth_rotation claim is held only while reading initial state and while saving the result, so concurrent token refreshes are never blocked during the browser wait and a late callback cannot overwrite a concurrent logout or refresh.
func (manager Manager) Login(ctx context.Context, choose func([]Profile) (string, error), show func(string) error) error {
	timeout := manager.Timeout
	if timeout <= 0 {
		timeout = defaultLoginTimeout
	}
	loginCtx, cancelLogin := context.WithTimeout(ctx, timeout)
	defer cancelLogin()
	ctx = loginCtx
	loginStartedAt := manager.currentTime().UnixNano()
	var profiles []Profile
	var knownProfiles map[string]Profile
	var hostIdentifier string
	if err := manager.Store.WithClaim(ctx, "oauth_rotation", func() error {
		credentials, err := manager.read()
		// A sign-in replaces a file this uio cannot read, which is how the user recovers from one.
		if err != nil && !errors.Is(err, errUnreadableCredentials) {
			return err
		}
		identity, err := manager.readHost()
		if err != nil {
			return err
		}
		for id, registration := range identity.Registrations {
			if _, ok := credentials.Profiles[id]; !ok {
				credentials.Profiles[id] = Profile{ClientID: id, Subject: registration["sub"], Email: registration["email"]}
			}
		}
		knownProfiles = credentials.Profiles
		for _, known := range credentials.Profiles {
			profiles = append(profiles, known)
		}
		hostIdentifier, err = manager.hostID()
		return err
	}); err != nil {
		return err
	}
	selected, err := choose(profiles)
	if err != nil {
		return err
	}
	profile := knownProfiles[selected]
	endpoints, err := manager.discovery(ctx)
	if err != nil {
		return err
	}
	state, err := random()
	if err != nil {
		return err
	}
	nonce, err := random()
	if err != nil {
		return err
	}
	verifier, err := random()
	if err != nil {
		return err
	}
	challenge := sha256.Sum256([]byte(verifier))
	listenAddress := fmt.Sprintf("127.0.0.1:%d", manager.Port)
	listener, err := net.Listen("tcp4", listenAddress)
	if err != nil {
		return err
	}
	// The operation's result is already determined; closing this handle is cleanup only.
	defer func() { _ = listener.Close() }()
	redirect := "http://" + listener.Addr().String() + "/auth/callback"
	callback := make(chan url.Values, 1)
	requestMux := http.NewServeMux()
	requestMux.HandleFunc("/auth/callback", func(writer http.ResponseWriter, request *http.Request) {
		query := request.URL.Query()
		if request.Method != http.MethodGet || query.Get("state") != state {
			http.Error(writer, "Invalid sign-in callback", http.StatusBadRequest)
			return
		}
		select {
		case callback <- query:
			// The callback is already queued; a disconnected browser cannot undo sign-in.
			_, _ = fmt.Fprintln(writer, "Sign-in received. Return to your terminal.")
		default:
			http.Error(writer, "Callback already received", http.StatusConflict)
		}
	})
	server := &http.Server{Handler: requestMux, ReadHeaderTimeout: 5 * time.Second}
	// The operation's result is already determined; closing this handle is cleanup only.
	defer func() { _ = server.Close() }()
	serveErr := make(chan error, 1)
	go func() { serveErr <- server.Serve(listener) }()
	client := profile.ClientID
	if client == "" {
		client = "dynamic_agent_client"
	}
	authorizeQuery := url.Values{
		"response_type":         {"code"},
		"client_id":             {client},
		"redirect_uri":          {redirect},
		"scope":                 {"openid profile email offline_access resource.invoke " + directScope},
		"resource":              {Resource},
		"ext_agent_host_id":     {hostIdentifier},
		"state":                 {state},
		"nonce":                 {nonce},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(challenge[:])},
		"code_challenge_method": {"S256"},
	}
	if profile.ClientID == "" {
		authorizeQuery.Set("agent_name_hint", "uio")
	}
	if err = show(endpoints.Authorize + "?" + authorizeQuery.Encode()); err != nil {
		return err
	}
	query, err := manager.awaitLoginCallback(ctx, state, callback, serveErr)
	if err != nil {
		return err
	}
	if query.Get("error") != "" {
		return errors.New("ChatGPT sign-in was denied")
	}
	issued := query.Get("client_id")
	if profile.ClientID == "" {
		if issued == "" || issued == "dynamic_agent_client" {
			return errors.New("issued OAuth client ID missing")
		}
		profile.ClientID = issued
	} else if issued != "" && issued != profile.ClientID {
		return errors.New("callback client ID mismatch")
	}
	if query.Get("code") == "" {
		return errors.New("authorization code missing")
	}
	form := url.Values{"grant_type": {"authorization_code"}, "client_id": {profile.ClientID}, "code": {query.Get("code")}, "code_verifier": {verifier}, "redirect_uri": {redirect}, "resource": {Resource}}
	profile, err = manager.exchange(ctx, endpoints, form, profile, nonce, nil)
	if err != nil {
		return err
	}
	return manager.Store.WithClaim(ctx, "oauth_rotation", func() error {
		identity, err := manager.readHost()
		if err != nil {
			return err
		}
		if identity.LoggedOutAt > loginStartedAt {
			return errors.New("ChatGPT sign-in cancelled by a concurrent logout")
		}
		credentials, err := manager.read()
		if err != nil && !errors.Is(err, errUnreadableCredentials) {
			return err
		}
		if credentials.Profiles == nil {
			credentials.Profiles = map[string]Profile{}
		}
		credentials.Profiles[profile.ClientID] = profile
		credentials.Active = profile.ClientID
		if err = manager.save(credentials); err != nil {
			return err
		}
		identity.ID = hostIdentifier
		// The registration is kept outside the credentials too, so a later sign-in with the same account reuses it even after the credentials file is gone.
		identity.Registrations[profile.ClientID] = map[string]string{"sub": profile.Subject, "email": profile.Email}
		return manager.saveHost(identity)
	})
}

// Active returns the active profile as stored, without refreshing it, or ErrNotSignedIn.
func (manager Manager) Active() (Profile, error) {
	credentials, err := manager.read()
	if err != nil {
		return Profile{}, err
	}
	profile, ok := credentials.Profiles[credentials.Active]
	if !ok {
		return Profile{}, ErrNotSignedIn
	}
	return profile, nil
}

// Access returns a valid access token for the active profile, refreshing it first when it expires within two minutes. It runs under the rotation claim, because refresh tokens are single use and two processes refreshing at once would invalidate each other.
func (manager Manager) Access(ctx context.Context) (string, error) {
	var key string
	err := manager.Store.WithClaim(ctx, "oauth_rotation", func() error {
		credentials, err := manager.read()
		if err != nil {
			return err
		}
		profile, ok := credentials.Profiles[credentials.Active]
		if !ok {
			return ErrNotSignedIn
		}
		if !hasScope(profile.Scope) {
			return ErrPlanNotGranted
		}
		now := manager.currentTime().Unix()
		if profile.Expiry <= now+120 {
			if profile.Earliest > now {
				if profile.Expiry > now {
					key = profile.Access
					if manager.Obtained != nil {
						manager.Obtained(profile.Access, profile.Refresh)
					}
					return nil
				}
				return errors.New("access token refresh is not yet allowed")
			}
			endpoints, err := manager.discovery(ctx)
			if err != nil {
				return err
			}
			// The old access token and its expiry stay until the new ones are checked, so the next call refreshes again.
			keepRefresh := func(refresh string) error {
				kept := profile
				kept.Refresh = refresh
				credentials.Profiles[kept.ClientID] = kept
				return manager.save(credentials)
			}
			// An interruption between the exchange and the save would lose the only valid refresh token, so both run to their end within their own limit.
			exchangeContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), refreshTimeout)
			defer cancel()
			profile, err = manager.exchange(exchangeContext, endpoints, url.Values{"grant_type": {"refresh_token"}, "client_id": {profile.ClientID}, "refresh_token": {profile.Refresh}, "resource": {Resource}}, profile, "", keepRefresh)
			if err != nil {
				return err
			}
			credentials.Profiles[profile.ClientID] = profile
			if err = manager.save(credentials); err != nil {
				return err
			}
		}
		key = profile.Access
		if manager.Obtained != nil {
			manager.Obtained(profile.Access, profile.Refresh)
		}
		return nil
	})
	return key, err
}

// storedProfiles returns every sign-in to revoke: those of credentials, and those of the other stored copy when a sign-in without the Keychain left two.
func (manager Manager) storedProfiles(credentials Credentials) []Profile {
	copies := []Credentials{credentials}
	if manager.Dir != "" {
		if stored, err := manager.readKeychain(); err == nil {
			copies = append(copies, stored)
		}
		if file, err := manager.readFile(); err == nil {
			copies = append(copies, file)
		}
	}
	var profiles []Profile
	seen := map[string]bool{}
	for _, stored := range copies {
		for id, profile := range stored.Profiles {
			if !seen[profile.Refresh] {
				seen[profile.Refresh] = true
				if profile.ClientID == "" {
					profile.ClientID = id
				}
				profiles = append(profiles, profile)
			}
		}
	}
	return profiles
}

// keychainRemainder reports a sign-in that Logout could not remove, because the Keychain is locked or cannot be used in this session. It would count again once the Keychain is back. When the Keychain cannot even tell whether it holds one, a sign-in found in credentials.json shows that this system keeps its sign-in there.
func (manager Manager) keychainRemainder(foundInFile bool) error {
	exists, err := manager.storeBackend().Exists(keychainAccount(manager.Dir))
	if exists {
		return errors.New("the login Keychain is locked or unavailable and still holds a ChatGPT sign-in, which was not revoked; unlock it with \"security unlock-keychain\" and run uio logout chatgpt again")
	}
	if err != nil && !foundInFile {
		return errors.New("the login Keychain could not be read, so uio cannot tell whether it holds a ChatGPT sign-in; run uio logout chatgpt again in a session that can use it")
	}
	return nil
}

// Logout revokes every refresh token at the issuer, retrying server errors a few times, and then removes the local credentials whatever the outcome. It reports when revocation could not be confirmed, so the user knows a token may still be valid remotely.
func (manager Manager) Logout(ctx context.Context) error {
	return manager.Store.WithClaim(ctx, "oauth_rotation", func() error {
		credentials, err := manager.read()
		var remote error
		if errors.Is(err, errUnreadableCredentials) {
			remote = errors.New("the stored sign-in could not be read, so its tokens were not revoked")
		} else if err != nil {
			return err
		}
		profiles := manager.storedProfiles(credentials)
		if len(profiles) > 0 {
			endpoints, err := manager.discovery(ctx)
			if err != nil {
				remote = err
			} else {
				for _, profile := range profiles {
					form := url.Values{"token": {profile.Refresh}, "token_type_hint": {"refresh_token"}, "client_id": {profile.ClientID}}
					revoked := false
					for attempt := 0; attempt < 3; attempt++ {
						request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoints.Revoke, strings.NewReader(form.Encode()))
						if err != nil {
							break
						}
						request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
						response, err := manager.client().Do(request)
						if err == nil {
							// Only the logout response status matters; draining permits connection reuse.
							_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 65536))
							// The operation's result is already determined; closing this handle is cleanup only.
							_ = response.Body.Close()
							if response.StatusCode == http.StatusOK {
								revoked = true
								break
							}
							if response.StatusCode < 500 {
								break
							}
						}
						select {
						case <-ctx.Done():
							attempt = 3
						case <-time.After(time.Duration(attempt+1) * time.Second):
						}
					}
					if !revoked {
						remote = errors.New("remote token revocation could not be confirmed")
					}
				}
			}
		}
		// Registration identifiers and host identity survive logout; all secret material is removed.
		identity, err := manager.readHost()
		if err != nil {
			return err
		}
		for _, profile := range profiles {
			identity.Registrations[profile.ClientID] = map[string]string{"sub": profile.Subject, "email": profile.Email}
		}
		identity.LoggedOutAt = manager.currentTime().UnixNano()
		if err = manager.saveHost(identity); err != nil {
			return err
		}
		var remaining error
		if manager.Dir != "" {
			if delErr := manager.storeBackend().Delete(keychainAccount(manager.Dir)); delErr != nil && !errors.Is(delErr, errKeychainNotFound) && !errors.Is(delErr, errKeychainUnavailable) {
				return delErr
			} else if errors.Is(delErr, errKeychainUnavailable) {
				remaining = manager.keychainRemainder(len(profiles) > 0)
			}
		}
		if err = os.Remove(filepath.Join(manager.Dir, "credentials.json")); err != nil && !os.IsNotExist(err) {
			return err
		}
		if remaining != nil {
			return remaining
		}
		if remote != nil {
			return fmt.Errorf("local credentials removed; %w", remote)
		}
		return nil
	})
}
