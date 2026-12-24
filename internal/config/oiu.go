package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/baseurl"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// OIUProviderName is the built-in provider name populated from oiu's discovery file.
const OIUProviderName = "oiu"

// OIUDiscoveryVersion is the only endpoint.json schema version this build supports.
const OIUDiscoveryVersion = 1

// oiuDiscoveryMaxBytes bounds how many bytes uio reads from endpoint.json so a corrupted or hostile file cannot exhaust memory.
const oiuDiscoveryMaxBytes = 64 * 1024

// OIUDiscovery describes what uio found in oiu's endpoint.json discovery file.
type OIUDiscovery struct {
	Path     string
	Found    bool
	Version  int
	Endpoint Endpoint
	Err      error
}

// oiuEndpointDocument mirrors the versioned JSON schema written by oiu into endpoint.json.
type oiuEndpointDocument struct {
	Version *int             `json:"version"`
	Socket  string           `json:"socket"`
	APIs    []string         `json:"apis"`
	HTTPS   *oiuHTTPEndpoint `json:"https"`
	HTTP    *oiuHTTPEndpoint `json:"http"`
}

// oiuHTTPEndpoint describes an optional HTTP or HTTPS listener entry in endpoint.json.
type oiuHTTPEndpoint struct {
	URL        string `json:"url"`
	APIKeyFile string `json:"api_key_file"`
}

// OIUDiscoveryPath returns the path where oiu writes its discovery file (~/Library/Application Support/oiu/endpoint.json), unless a uio_test hook overrides it for test isolation.
func OIUDiscoveryPath() (string, error) {
	if overridden, ok := oiuTestDiscoveryPath(); ok {
		return overridden, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "Library", "Application Support", "oiu", "endpoint.json"), nil
}

// DiscoverOIU reads oiu's default discovery file. When the file is missing, Found is false and Err is nil so oiu simply counts as having no credentials.
func DiscoverOIU() OIUDiscovery {
	path, err := OIUDiscoveryPath()
	if err != nil || path == "" {
		return OIUDiscovery{}
	}
	return DiscoverOIUAt(path)
}

// DiscoverOIUAt reads and validates an oiu endpoint.json discovery file at path. It selects the Unix socket first because it requires no API key, falling back to HTTPS and then HTTP.
func DiscoverOIUAt(path string) OIUDiscovery {
	result := OIUDiscovery{Path: path}
	file, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return result
		}
		result.Found = true
		result.Err = fmt.Errorf("oiu discovery file %s cannot be read: %w", path, err)
		return result
	}
	defer func() { _ = file.Close() }()
	result.Found = true
	info, err := file.Stat()
	if err != nil {
		result.Err = fmt.Errorf("oiu discovery file %s cannot be read: %w", path, err)
		return result
	}
	if !info.Mode().IsRegular() {
		result.Err = fmt.Errorf("oiu discovery file %s must be a regular file", path)
		return result
	}
	content, err := io.ReadAll(io.LimitReader(file, oiuDiscoveryMaxBytes+1))
	if err != nil {
		result.Err = fmt.Errorf("oiu discovery file %s cannot be read: %w", path, err)
		return result
	}
	if len(content) > oiuDiscoveryMaxBytes {
		result.Err = fmt.Errorf("oiu discovery file %s exceeds %s", path, textutil.Size(oiuDiscoveryMaxBytes))
		return result
	}
	var document oiuEndpointDocument
	if err := json.Unmarshal(content, &document); err != nil {
		result.Err = fmt.Errorf("oiu discovery file %s is invalid JSON: %w", path, err)
		return result
	}
	if document.Version == nil {
		result.Err = fmt.Errorf("oiu discovery file %s is missing a version field", path)
		return result
	}
	result.Version = *document.Version
	if *document.Version != OIUDiscoveryVersion {
		result.Err = fmt.Errorf("oiu discovery file %s has unsupported version %d (supported: %d)", path, *document.Version, OIUDiscoveryVersion)
		return result
	}
	protocol, chatSettings, err := selectOIUProtocol(document.APIs)
	if err != nil {
		result.Err = fmt.Errorf("oiu discovery file %s: %w", path, err)
		return result
	}
	baseURL, keyFile, err := selectOIUEndpoint(document)
	if err != nil {
		result.Err = fmt.Errorf("oiu discovery file %s: %w", path, err)
		return result
	}
	if _, err := baseurl.Parse(baseURL); err != nil {
		result.Err = fmt.Errorf("oiu discovery file %s has invalid endpoint %q: %w", path, baseURL, err)
		return result
	}
	result.Endpoint = Endpoint{
		Protocol: protocol,
		URL:      baseURL,
		KeyFile:  keyFile,
		Chat:     chatSettings,
	}
	return result
}

// selectOIUProtocol picks the protocol uio speaks to oiu from the advertised API list, preferring Chat Completions with standard prompt_cache_key support so oiu's turn cache stays warm without requiring a dummy API key.
func selectOIUProtocol(apis []string) (core.Protocol, ChatSettings, error) {
	if len(apis) == 0 || slices.Contains(apis, "openai-chat") {
		return core.ProtocolChat, ChatSettings{CacheKey: "standard"}, nil
	}
	if slices.Contains(apis, "openai-responses") {
		return core.ProtocolResponses, ChatSettings{}, nil
	}
	if slices.Contains(apis, "anthropic-messages") {
		return core.ProtocolAnthropic, ChatSettings{}, nil
	}
	return "", ChatSettings{}, errors.New("lists no supported API")
}

// selectOIUEndpoint chooses the Unix socket first because socket permissions control access without an API key, falling back to HTTPS and then loopback HTTP.
func selectOIUEndpoint(document oiuEndpointDocument) (string, string, error) {
	if socket := strings.TrimSpace(document.Socket); socket != "" {
		return "unix://" + socket, "", nil
	}
	if document.HTTPS != nil {
		if rawURL := strings.TrimSpace(document.HTTPS.URL); rawURL != "" {
			return normalizeOIUHTTPBaseURL(rawURL), strings.TrimSpace(document.HTTPS.APIKeyFile), nil
		}
	}
	if document.HTTP != nil {
		if rawURL := strings.TrimSpace(document.HTTP.URL); rawURL != "" {
			return normalizeOIUHTTPBaseURL(rawURL), strings.TrimSpace(document.HTTP.APIKeyFile), nil
		}
	}
	return "", "", errors.New("contains no usable endpoint")
}

// normalizeOIUHTTPBaseURL appends the /v1 API root when an HTTP or HTTPS URL from endpoint.json carries no path.
func normalizeOIUHTTPBaseURL(rawURL string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(rawURL), "/")
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return trimmed
	}
	if parsed.Path == "" {
		return trimmed + baseurl.DefaultRoot
	}
	return trimmed
}

// OIUMissingMessage explains why the built-in oiu provider is unavailable when endpoint.json is missing.
func OIUMissingMessage() string {
	path, err := OIUDiscoveryPath()
	if err != nil || path == "" {
		return "provider oiu is not configured and no oiu discovery file was found; start or install oiu, or configure providers.oiu.base_url"
	}
	return fmt.Sprintf("provider oiu is not configured and discovery file %s was not found; start or install oiu, or configure providers.oiu.base_url", path)
}
