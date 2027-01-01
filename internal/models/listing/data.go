// Package listing downloads, normalizes and stores the model lists that providers publish. It is a separate package because it knows nothing about capability records: it only turns a provider's listing into validated fields and keeps them on disk, while the models package decides what those fields mean for a run. A listing is never treated as a complete capability contract: it supplies limits only from Anthropic, Google's Gemini listing, the official OpenRouter listing and self-hosted servers that state the window they were started with.
package listing

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/baseurl"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// MaxBytes bounds the total size of the metadata downloaded for one provider, so a misbehaving service cannot exhaust memory.
const MaxBytes = 8 << 20

// MaxModels bounds how many models one listing may contain.
const MaxModels = 10000

// MaxIDBytes bounds one model identity.
const MaxIDBytes = 512

// MaxPages bounds how many pages one listing download may follow.
const MaxPages = 16

// FreshFor is how long a downloaded listing counts as current before evidence marks it stale.
const FreshFor = 24 * time.Hour

// Source names the service a listing came from. A listing is only ever applied to the same source, so metadata of one service never describes another.
type Source struct {
	Provider string `json:"provider"`
	URL      string `json:"base_url"`
	Protocol string `json:"protocol"`
	Profile  string `json:"profile_kind"`
	// Listing is the provider's model_listing setting, which names the layout of the service's listing when it has one of its own, such as gemini or openrouter.
	Listing string `json:"model_listing"`
}

// Model is one entry of a listing: its identity and the capability fields the provider reported. An entry without fields only says that the model exists.
type Model struct {
	ID     string                     `json:"id"`
	Fields map[string]json.RawMessage `json:"fields,omitempty"`
}

// Generation is one complete download of a provider's listing with the time it was observed.
type Generation struct {
	Version  int       `json:"schema_version"`
	Source   Source    `json:"source"`
	Observed time.Time `json:"observed_at"`
	Models   []Model   `json:"models"`
	// Skipped names the entries left out because they were invalid, such as a repeated ID or a limit of zero, with the reason. One bad entry does not cost the rest of the listing, but the person refreshing it should know. It is not stored.
	Skipped []string `json:"-"`
}

// Identity is a stable hash of the source, used to name its cache file.
func (source Source) Identity() string {
	encoded, _ := json.Marshal(source)
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:])
}

// Stale reports whether the listing is older than its freshness period at the given time.
func (generation Generation) Stale(now time.Time) bool {
	return now.Sub(generation.Observed) > FreshFor
}

// Fetch uses the selected service and never follows redirects carrying account credentials.
func Fetch(ctx context.Context, source Source, key string, supplied *http.Client) (Generation, error) {
	generation := Generation{Version: 1, Source: source, Observed: time.Now().UTC(), Models: []Model{}}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	client := http.Client{Timeout: 15 * time.Second}
	if supplied != nil {
		client = *supplied
	}
	client.Jar = nil
	client.Timeout = 15 * time.Second
	client.CheckRedirect = sameOriginRedirect
	address, err := baseurl.Parse(source.URL)
	if err != nil {
		return generation, errors.New("invalid model endpoint")
	}
	socketClient := address.Client(&client)
	seen := map[string]bool{}
	cursor := ""
	total := 0
	for page := 0; page < MaxPages; page++ {
		target := address.Base + "/models"
		gemini := source.native()
		if gemini {
			// The compatible listing names the models without their limits, so the native listing beside it is read instead. It pages with an opaque token and takes the key only in its own header.
			values := url.Values{"pageSize": {"1000"}}
			if cursor != "" {
				values.Set("pageToken", cursor)
			}
			target = strings.TrimSuffix(address.Base, "/openai") + "/models?" + values.Encode()
		}
		if source.Protocol == "anthropic" {
			values := url.Values{"limit": {"1000"}}
			if cursor != "" {
				values.Set("after_id", cursor)
			}
			target += "?" + values.Encode()
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return generation, errors.New("invalid model endpoint")
		}
		request.Header.Set("Accept", "application/json")
		if source.Protocol == "anthropic" {
			request.Header.Set("anthropic-version", "2023-06-01")
			if key != "" {
				request.Header.Set("x-api-key", key)
			}
		} else if gemini {
			if key != "" {
				request.Header.Set("x-goog-api-key", key)
			}
		} else if key != "" {
			request.Header.Set("Authorization", "Bearer "+key)
		}
		response, err := socketClient.Do(request)
		if err != nil {
			// Explain returns the same value when it has nothing to add, so identity, not equivalence, tells the two apart.
			if explained := address.Explain(err); explained != err { //nolint:errorlint
				return generation, &TemporaryError{explained}
			}
			return generation, &TemporaryError{transportFailure(err, key)}
		}
		body, readErr := io.ReadAll(io.LimitReader(response.Body, int64(MaxBytes-total)+1))
		closeErr := response.Body.Close()
		total += len(body)
		if status := response.StatusCode; status != http.StatusOK {
			failure := fmt.Errorf("model metadata HTTP %d", status)
			if status == http.StatusNotFound || status == http.StatusMethodNotAllowed || status == http.StatusNotImplemented {
				return generation, failure
			}
			return generation, &TemporaryError{failure}
		}
		if (readErr != nil || closeErr != nil) && total <= MaxBytes {
			return generation, &TemporaryError{errors.New("model metadata body failed")}
		}
		if total > MaxBytes {
			return generation, errors.New("model metadata exceeds byte limit")
		}
		models, next, skipped, err := parse(body, source)
		if err != nil {
			return generation, err
		}
		generation.Skipped = append(generation.Skipped, skipped...)
		for _, model := range models {
			if seen[model.ID] {
				generation.Skipped = append(generation.Skipped, model.ID+": listed more than once")
				continue
			}
			seen[model.ID] = true
			generation.Models = append(generation.Models, model)
			if len(generation.Models) > MaxModels {
				return generation, errors.New("model metadata exceeds record limit")
			}
		}
		if next == "" {
			sort.Slice(generation.Models, func(i, j int) bool { return generation.Models[i].ID < generation.Models[j].ID })
			return generation, generation.Validate()
		}
		if next == cursor || !gemini && !seen[next] {
			return generation, errors.New("invalid model pagination cursor")
		}
		cursor = next
	}
	return generation, errors.New("model metadata exceeds page limit")
}

// native reports a Gemini listing, whose limits come from Google's native model listing rather than from an OpenAI-compatible listing.
func (source Source) native() bool {
	return source.Listing == "gemini" || source.Protocol == "gemini" && source.Listing == ""
}

// parse reads one page of a provider response into models and returns the cursor of the next page, or an empty cursor on the last page, and the entries it left out because their fields were invalid, each with the reason. Only fields with a known meaning are kept, and each provider family has its own layout. An output limit above the window is lowered to the window, because no request can use more.
func parse(body []byte, source Source) ([]Model, string, []string, error) {
	models, next, skipped, err := parseEntries(body, source)
	for index := range models {
		clampOutput(models[index].Fields)
	}
	return models, next, skipped, err
}

// parseEntries is parse without the clamp of the output limit.
func parseEntries(body []byte, source Source) ([]Model, string, []string, error) {
	if err := validateJSON(body); err != nil {
		return nil, "", nil, err
	}
	var list struct {
		Data     json.RawMessage `json:"data"`
		Models   json.RawMessage `json:"models"`
		HasMore  bool            `json:"has_more"`
		LastID   string          `json:"last_id"`
		NextPage string          `json:"nextPageToken"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, "", nil, errors.New("invalid model metadata")
	}
	if source.native() {
		return geminiModels(list.Models, list.NextPage)
	}
	var skipped []string
	raw := list.Data
	subscription := source.Profile == "subscription"
	if subscription {
		raw = list.Models
	}
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, "", nil, errors.New("model metadata has no list")
	}
	var rows []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, "", nil, errors.New("invalid model metadata list")
	}
	result := make([]Model, 0, len(rows))
	for _, row := range rows {
		var id string
		if subscription {
			var visibility string
			if err := json.Unmarshal(row["visibility"], &visibility); err != nil {
				return nil, "", nil, errors.New("invalid subscription model visibility")
			}
			if visibility != "list" {
				continue
			}
			_ = json.Unmarshal(row["slug"], &id)
		} else {
			_ = json.Unmarshal(row["id"], &id)
		}
		model := Model{ID: id, Fields: map[string]json.RawMessage{}}
		var fieldErr error
		if source.Protocol == "anthropic" {
			fieldErr = anthropicFields(row, model.Fields)
			// Anthropic's Models API has no field for PDF input, and Anthropic documents PDF support for every active model. Other servers that speak the protocol, such as a local model server, may not read PDFs, so only Anthropic's own listing says so.
			if source.Listing == "anthropic" {
				put(model.Fields, "pdf_input", "supported")
			}
		} else if source.Listing == "openrouter" {
			fieldErr = routerFields(row, model.Fields)
		}
		// A custom endpoint's Anthropic-compatible API can answer with the OpenAI listing shape, so the deployed window is read whatever the protocol.
		if fieldErr == nil && source.Profile == "custom" && model.Fields["context_window"] == nil {
			fieldErr = deployedFields(row, model.Fields)
		}
		if fieldErr != nil {
			skipped = append(skipped, id+": "+fieldErr.Error())
			continue
		}
		result = append(result, model)
	}
	next := ""
	if list.HasMore {
		if source.Protocol != "anthropic" || list.LastID == "" {
			return nil, "", nil, errors.New("unsupported model pagination")
		}
		next = list.LastID
	}
	return result, next, skipped, nil
}

// geminiModels reads one page of Google's native model listing. Only models that answer generateContent can serve a chat request, so embedding, live and music models are left out. Google names each model "models/ID", and the chat endpoint takes the bare ID.
func geminiModels(raw json.RawMessage, next string) ([]Model, string, []string, error) {
	var rows []struct {
		Name    string          `json:"name"`
		Input   json.RawMessage `json:"inputTokenLimit"`
		Output  json.RawMessage `json:"outputTokenLimit"`
		Methods []string        `json:"supportedGenerationMethods"`
	}
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, "", nil, errors.New("model metadata has no list")
	}
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, "", nil, errors.New("invalid model metadata list")
	}
	result := make([]Model, 0, len(rows))
	var skipped []string
	for _, row := range rows {
		if !slices.Contains(row.Methods, "generateContent") {
			continue
		}
		model := Model{ID: strings.TrimPrefix(row.Name, "models/"), Fields: map[string]json.RawMessage{}}
		// inputTokenLimit bounds the input alone, so using it as the window leaves the output room on top unused, which errs on the safe side.
		err := positive(row.Input, model.Fields, "context_window")
		if err == nil {
			err = positive(row.Output, model.Fields, "max_output_tokens")
		}
		if err != nil {
			skipped = append(skipped, model.ID+": "+err.Error())
			continue
		}
		result = append(result, model)
	}
	return result, next, skipped, nil
}

// clampOutput lowers an output limit above the context window to the window. A listing can state more output than input, as speech models do, and no request can use more output than the window holds.
func clampOutput(fields map[string]json.RawMessage) {
	var window, output int64
	if json.Unmarshal(fields["context_window"], &window) != nil || json.Unmarshal(fields["max_output_tokens"], &output) != nil {
		return
	}
	if window > 0 && output > window {
		fields["max_output_tokens"] = fields["context_window"]
	}
}

// sameOriginRedirect follows a permanent redirect (301 or 308) to another path of the same scheme, host and port, such as a listing that moved below a new API root, at most three times. A redirect elsewhere is not followed, because the request carries the provider's key.
func sameOriginRedirect(request *http.Request, via []*http.Request) error {
	if len(via) == 0 || len(via) > 3 || request.Response == nil {
		return http.ErrUseLastResponse
	}
	status := request.Response.StatusCode
	first := via[0].URL
	if status != http.StatusMovedPermanently && status != http.StatusPermanentRedirect || request.URL.Scheme != first.Scheme || request.URL.Host != first.Host {
		return http.ErrUseLastResponse
	}
	return nil
}

// TemporaryError reports a failure that can be gone at the next attempt, such as a server that is off or busy, or a wrong key. Any other error of Fetch means that the server has no list uio can use.
type TemporaryError struct{ Err error }

// Error gives the reason without the address or the key.
func (temporary *TemporaryError) Error() string { return temporary.Err.Error() }

// Unwrap exposes the reason to errors.Is and errors.As.
func (temporary *TemporaryError) Unwrap() error { return temporary.Err }

// transportFailure says why the listing could not be downloaded, such as a refused certificate, a failed name lookup or a proxy error, without the address, which can carry a credential, or the key.
func transportFailure(err error, key string) error {
	var request *url.Error
	if errors.As(err, &request) {
		err = request.Err
	}
	message := err.Error()
	if key != "" {
		message = strings.ReplaceAll(message, key, "[redacted]")
	}
	return errors.New("model metadata transport failed: " + textutil.Redact(message))
}

// put stores a value under key in its JSON form, the shape a cached record keeps.
func put(fields map[string]json.RawMessage, key string, value any) {
	fields[key], _ = json.Marshal(value)
}

// positive copies a provider limit into fields when present. A limit must fit a 32-bit signed integer and be above zero, because the run budgets tokens with it.
func positive(raw json.RawMessage, fields map[string]json.RawMessage, key string) error {
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil
	}
	var limit int64
	if json.Unmarshal(raw, &limit) != nil || limit <= 0 || limit > 2147483647 {
		return errors.New("invalid provider model limit")
	}
	put(fields, key, limit)
	return nil
}

// anthropicFields extracts limits, effort levels and the thinking mode from one entry of the Anthropic listing.
func anthropicFields(row map[string]json.RawMessage, fields map[string]json.RawMessage) error {
	if err := positive(row["max_input_tokens"], fields, "context_window"); err != nil {
		return err
	}
	if err := positive(row["max_tokens"], fields, "max_output_tokens"); err != nil {
		return err
	}
	if raw := row["capabilities"]; len(raw) != 0 && !bytes.Equal(raw, []byte("null")) {
		var capabilities struct {
			Effort *struct {
				Supported                     bool `json:"supported"`
				Low, Medium, High, Xhigh, Max struct {
					Supported bool `json:"supported"`
				}
			} `json:"effort"`
			ImageInput *struct {
				Supported bool `json:"supported"`
			} `json:"image_input"`
			Thinking *struct {
				Supported bool `json:"supported"`
				Types     struct {
					Adaptive struct {
						Supported bool `json:"supported"`
					} `json:"adaptive"`
				} `json:"types"`
			} `json:"thinking"`
		}
		if err := json.Unmarshal(raw, &capabilities); err != nil {
			return errors.New("invalid provider capabilities")
		}
		if capabilities.Effort != nil {
			efforts := []string{}
			if capabilities.Effort.Supported {
				for _, item := range []struct {
					name      string
					supported bool
				}{{"low", capabilities.Effort.Low.Supported}, {"medium", capabilities.Effort.Medium.Supported}, {"high", capabilities.Effort.High.Supported}, {"xhigh", capabilities.Effort.Xhigh.Supported}, {"max", capabilities.Effort.Max.Supported}} {
					if item.supported {
						efforts = append(efforts, item.name)
					}
				}
			}
			put(fields, "efforts", efforts)
			put(fields, "effort_map", map[string]string{})
		}
		if capabilities.ImageInput != nil {
			put(fields, "image_input", supported(capabilities.ImageInput.Supported))
		}
		if capabilities.Thinking != nil {
			if capabilities.Thinking.Types.Adaptive.Supported {
				put(fields, "thinking", "adaptive")
			} else {
				put(fields, "thinking", "disabled")
			}
		}
	}
	return nil
}

// deployedFields reads the context window a self-hosted server was started with. max_model_len is the field vLLM and oMLX use for that window, and context_length and context_window are what other servers call it. The server refuses a request that does not fit it, so it bounds input and output together and serves as both limits. Fields that state what the model was trained for, such as llama.cpp's meta.n_ctx_train, stay unread: the server may have been started with a smaller window, and a run budgeted with the trained one would overflow it.
func deployedFields(row map[string]json.RawMessage, fields map[string]json.RawMessage) error {
	for _, name := range []string{"max_model_len", "context_length", "context_window"} {
		if row[name] == nil {
			continue
		}
		if err := positive(row[name], fields, "context_window"); err != nil {
			return err
		}
		break
	}
	if window := fields["context_window"]; window != nil {
		fields["max_output_tokens"] = window
	}
	if raw := row["capabilities"]; len(raw) != 0 && !bytes.Equal(raw, []byte("null")) {
		var capabilities struct {
			Vision    *bool `json:"vision"`
			Tools     *bool `json:"tools"`
			Reasoning *bool `json:"reasoning"`
		}
		if err := json.Unmarshal(raw, &capabilities); err == nil {
			if capabilities.Vision != nil {
				put(fields, "image_input", supported(*capabilities.Vision))
			}
			if capabilities.Tools != nil {
				put(fields, "tool_support", supported(*capabilities.Tools))
			}
			if capabilities.Reasoning != nil {
				if *capabilities.Reasoning {
					put(fields, "thinking", "adaptive")
				} else {
					put(fields, "thinking", "disabled")
				}
			}
		}
	}
	return nil
}

// routerFields extracts limits, prices and tool support from one entry of the OpenRouter listing. Prices arrive as per-token strings and are converted to the per-million-token numbers records use.
func routerFields(row map[string]json.RawMessage, fields map[string]json.RawMessage) error {
	if err := positive(row["context_length"], fields, "context_window"); err != nil {
		return err
	}
	var top struct {
		Context json.RawMessage `json:"context_length"`
		Output  json.RawMessage `json:"max_completion_tokens"`
	}
	if len(row["top_provider"]) != 0 {
		if err := json.Unmarshal(row["top_provider"], &top); err != nil {
			return errors.New("invalid routed model limits")
		}
		if err := positive(top.Context, fields, "context_window"); err != nil {
			return err
		}
		if err := positive(top.Output, fields, "max_output_tokens"); err != nil {
			return err
		}
	}
	if raw := row["pricing"]; len(raw) != 0 && !bytes.Equal(raw, []byte("null")) {
		var prices map[string]json.RawMessage
		if err := json.Unmarshal(raw, &prices); err != nil {
			return errors.New("invalid provider prices")
		}
		for providerField, field := range map[string]string{"prompt": "input_price", "completion": "output_price", "input_cache_read": "cache_read_price", "input_cache_write": "cache_write_price", "input_cache_write_1h": "cache_write_1h_price"} {
			value, present := prices[providerField]
			if !present || bytes.Equal(value, []byte("null")) {
				continue
			}
			var text string
			if json.Unmarshal(value, &text) != nil {
				return errors.New("invalid provider price format")
			}
			price, err := strconv.ParseFloat(text, 64)
			// Routing models can report a negative sentinel instead of a fixed price. It must stay unknown rather than becoming a free or negative-cost model.
			if err == nil && price == -1 {
				continue
			}
			price *= 1000000
			if err != nil || price < 0 || math.IsNaN(price) || math.IsInf(price, 0) {
				return errors.New("invalid provider price")
			}
			put(fields, field, price)
		}
	}
	if raw := row["supported_parameters"]; len(raw) != 0 && !bytes.Equal(raw, []byte("null")) {
		var supportedParameters []string
		if json.Unmarshal(raw, &supportedParameters) != nil {
			return errors.New("invalid supported parameters")
		}
		support := "unsupported"
		for _, parameter := range supportedParameters {
			if parameter == "tools" {
				support = "supported"
			}
		}
		put(fields, "tool_support", support)
		// The parameter name does not specify the accepted reasoning effort vocabulary.
	}
	if raw := row["architecture"]; len(raw) != 0 && !bytes.Equal(raw, []byte("null")) {
		var architecture struct {
			InputModalities []string `json:"input_modalities"`
		}
		if json.Unmarshal(raw, &architecture) != nil {
			return errors.New("invalid model architecture")
		}
		if architecture.InputModalities != nil {
			put(fields, "image_input", supported(slices.Contains(architecture.InputModalities, "image")))
			// OpenRouter lists "file" for models that read documents themselves, the only ones uio sends PDFs to.
			put(fields, "pdf_input", supported(slices.Contains(architecture.InputModalities, "file")))
		}
	}
	return nil
}

// supported spells a listing's yes or no the way capability records do.
func supported(yes bool) string {
	if yes {
		return "supported"
	}
	return "unsupported"
}

// Validate checks a whole generation: its header, the identity of every model and every record on its own.
func (generation Generation) Validate() error {
	if generation.Models == nil || len(generation.Models) > MaxModels {
		return errors.New("invalid model cache generation")
	}
	if err := generation.validateHeader(); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, model := range generation.Models {
		if seen[model.ID] {
			return errors.New("invalid model cache identity")
		}
		seen[model.ID] = true
		if err := model.validate(); err != nil {
			return err
		}
	}
	return nil
}

// validateHeader checks what a generation states about itself apart from its records.
func (generation Generation) validateHeader() error {
	if generation.Version != 1 || generation.Observed.IsZero() || generation.Observed.After(time.Now().Add(5*time.Minute)) {
		return errors.New("invalid model cache generation")
	}
	if _, err := baseurl.Parse(generation.Source.URL); err != nil || generation.Source.Provider == "" {
		return errors.New("invalid model cache source")
	}
	return nil
}

// validate checks one record on its own. Identity uniqueness needs the whole generation, so Validate checks it.
func (model Model) validate() error {
	if model.ID == "" || len(model.ID) > MaxIDBytes || strings.ContainsAny(model.ID, " \t\r\n\x00") {
		return errors.New("invalid model cache identity")
	}
	for field, raw := range model.Fields {
		switch field {
		case "context_window", "max_output_tokens":
			if err := positive(raw, map[string]json.RawMessage{}, field); err != nil || bytes.Equal(raw, []byte("null")) {
				return errors.New("invalid cached limit")
			}
		case "input_price", "output_price", "cache_read_price", "cache_write_price", "cache_write_1h_price":
			var price float64
			if bytes.Equal(raw, []byte("null")) || json.Unmarshal(raw, &price) != nil || price < 0 || math.IsNaN(price) || math.IsInf(price, 0) {
				return errors.New("invalid cached price")
			}
		case "tool_support", "image_input", "pdf_input":
			var value string
			if json.Unmarshal(raw, &value) != nil || (value != "supported" && value != "unsupported") {
				return errors.New("invalid cached " + strings.ReplaceAll(field, "_", " "))
			}
		case "thinking":
			var value string
			if json.Unmarshal(raw, &value) != nil || (value != "adaptive" && value != "disabled") {
				return errors.New("invalid cached thinking")
			}
		case "efforts":
			var values []string
			if json.Unmarshal(raw, &values) != nil || values == nil {
				return errors.New("invalid cached efforts")
			}
			levels := map[string]bool{}
			for _, level := range values {
				if !strings.Contains(" low medium high xhigh max ", " "+level+" ") || levels[level] {
					return errors.New("invalid cached effort")
				}
				levels[level] = true
			}
		case "effort_map":
			var values map[string]string
			if json.Unmarshal(raw, &values) != nil || values == nil || len(values) != 0 {
				return errors.New("invalid cached effort map")
			}
		default:
			return errors.New("unsupported cached model field")
		}
	}
	var contextWindow, output int64
	_ = json.Unmarshal(model.Fields["context_window"], &contextWindow)
	_ = json.Unmarshal(model.Fields["max_output_tokens"], &output)
	if contextWindow != 0 && output > contextWindow {
		return errors.New("cached output exceeds context")
	}
	return nil
}
