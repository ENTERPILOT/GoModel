package providers

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/enterpilot/gomodel/config"
	"github.com/enterpilot/gomodel/internal/httpclient"
)

// CredentialFieldError reports a credential row the operator has to fix,
// naming the credential field at fault so the admin API can point the
// dashboard at that input instead of at the form as a whole.
type CredentialFieldError struct {
	Field   string
	Message string
	// Err is the underlying cause, when there is one: a *config.SecretError
	// for a secret reference that did not resolve.
	Err error
}

func (e *CredentialFieldError) Error() string { return e.Message }

func (e *CredentialFieldError) Unwrap() error { return e.Err }

// credentialFieldError is a small constructor keeping call sites readable.
func credentialFieldError(field, format string, args ...any) *CredentialFieldError {
	return &CredentialFieldError{Field: field, Message: fmt.Sprintf(format, args...)}
}

// validateCredential checks one row against its provider type's credential
// form before anything is persisted or registered, so an incomplete provider
// is rejected with a precise, field-scoped message rather than saved and then
// silently unroutable.
func validateCredential(cred ManagedProviderCredential, schema CredentialSchema) error {
	if err := validateCredentialAPIKeys(cred, schema); err != nil {
		return err
	}
	if err := validateCredentialProxyURL(cred); err != nil {
		return err
	}
	if err := validateCredentialAPIKeyProxyURLs(cred); err != nil {
		return err
	}
	if err := validateCredentialAPIKeyDescriptions(cred); err != nil {
		return err
	}
	if err := validateModelsMode(CredentialFieldModelsMode, config.ConfiguredProviderModelsMode(cred.ModelsMode)); err != nil {
		return credentialFieldError(CredentialFieldModelsMode, "%s", err.Error())
	}
	// Google's project/service-account auth replaces the "one required field
	// per row" shape with a choice between several valid combinations, so it
	// gets its own rules.
	if raw := cred.toRawProviderConfig(); isVertexProviderConfig(raw) {
		return validateGoogleCredential(cred)
	}
	if err := validateGoogleBackendIsExplicit(cred, schema); err != nil {
		return err
	}
	if err := validateHostAWSCredentialDestination(cred); err != nil {
		return err
	}
	for _, field := range schema.Fields {
		if !field.Required || field.Name == CredentialFieldAPIKeys {
			continue
		}
		if strings.TrimSpace(credentialFieldValue(cred, field.Name)) == "" {
			return credentialFieldError(field.Name, "%s is required for provider type %q", credentialFieldNoun(field.Name), cred.Type)
		}
	}
	return nil
}

// credentialFieldNoun reads a required field's name as prose. Unknown fields
// fall back to the wire name, which is still the clearest thing to say about
// a field this code has no words for.
func credentialFieldNoun(name string) string {
	switch name {
	case CredentialFieldBaseURL:
		return "a base URL"
	case CredentialFieldAPIVersion:
		return "an API version"
	default:
		return name
	}
}

// unappliableCredentialError explains a credential that passed the form's
// rules but still did not resolve into a routable provider — the combinations
// only the resolution pipeline knows about, such as a Gemini row whose Vertex
// fields are set without a backend to match. That is bad input, not a server
// fault, so it stays a field-scoped rejection: the API key is what resolution
// asks for whenever a type takes one.
func unappliableCredentialError(cred ManagedProviderCredential, schema CredentialSchema, err error) error {
	message := fmt.Sprintf("provider %q could not be applied: %v", cred.Name, err)
	if schema.Accepts(CredentialFieldAPIKeys) {
		return &CredentialFieldError{Field: CredentialFieldAPIKeys, Message: message}
	}
	return &CredentialFieldError{Message: message}
}

// validateCredentialAPIKeys enforces the rotation list's own rules: no blank
// entries (a blank key would silently send unauthenticated requests), and at
// least one key when the provider type has no other way to authenticate.
func validateCredentialAPIKeys(cred ManagedProviderCredential, schema CredentialSchema) error {
	field, accepted := schema.Field(CredentialFieldAPIKeys)
	if !accepted {
		return nil
	}
	for _, key := range cred.APIKeys {
		if strings.TrimSpace(key) == "" {
			return credentialFieldError(CredentialFieldAPIKeys, "API key entries cannot be blank")
		}
	}
	if field.Required && len(cred.APIKeys) == 0 {
		return credentialFieldError(CredentialFieldAPIKeys, "at least one API key is required for provider type %q", cred.Type)
	}
	return nil
}

// backendVertex is the backend value that routes an adapter at Vertex.
const backendVertex = "vertex"

// validateGoogleBackendIsExplicit covers the one row shape the credential form
// and the resolution pipeline read differently. A Gemini adapter infers the
// Vertex backend from the project/location fields alone, but resolution only
// recognizes an explicit `backend` and so still demands an API key: the row is
// rejected further down, blaming the key when what the operator meant was
// Vertex. Saying so against `backend` is the difference between "provide a
// key you do not have" and "finish choosing the backend".
//
// A row that does carry a key resolves and runs — the adapter's own inference
// takes it from there — so only where it may send the host's Google
// credentials is checked.
func validateGoogleBackendIsExplicit(cred ManagedProviderCredential, schema CredentialSchema) error {
	backend, offered := schema.Field(CredentialFieldBackend)
	if !offered || !slices.Contains(backend.Options, backendVertex) {
		return nil
	}
	if len(cred.APIKeys) > 0 {
		// The adapter infers Vertex from either field being non-empty.
		if strings.TrimSpace(cred.Backend) == "" &&
			(strings.TrimSpace(cred.VertexProject) != "" || strings.TrimSpace(cred.VertexLocation) != "") {
			return validateHostGoogleCredentialDestination(cred)
		}
		return nil
	}
	if !HasResolvedProviderValue(cred.VertexProject) && !HasResolvedProviderValue(cred.VertexLocation) {
		return nil
	}
	return credentialFieldError(CredentialFieldBackend,
		"set backend to %q to authenticate with the Vertex project and location, or provide an API key", backendVertex)
}

// validateGoogleCredential covers Vertex and Vertex-backed Gemini: the
// endpoint comes from either an explicit base URL or the project/location
// pair, and a service-account auth type needs a key to read.
func validateGoogleCredential(cred ManagedProviderCredential) error {
	if !HasResolvedProviderValue(cred.BaseURL) {
		if !HasResolvedProviderValue(cred.VertexProject) {
			return credentialFieldError(CredentialFieldVertexProject, "vertex_project is required unless a base URL is set")
		}
		if !HasResolvedProviderValue(cred.VertexLocation) {
			return credentialFieldError(CredentialFieldVertexLocation, "vertex_location is required unless a base URL is set")
		}
	}
	// An API key does not authenticate against Vertex, so "api_key" is valid
	// on a Gemini row only while it talks to AI Studio — which is not this
	// code path.
	switch strings.ToLower(strings.TrimSpace(cred.AuthType)) {
	case "", "gcp_adc", "adc", "google_adc":
	case "gcp_service_account", "service_account":
		if !HasResolvedProviderValue(cred.ServiceAccountFile) &&
			!HasResolvedProviderValue(cred.ServiceAccountJSON) &&
			!HasResolvedProviderValue(cred.ServiceAccountJSONBase64) {
			return credentialFieldError(CredentialFieldServiceAccountJSON, "a service account file, JSON, or base64 JSON is required when auth_type is gcp_service_account")
		}
	default:
		return credentialFieldError(CredentialFieldAuthType, "auth_type %q cannot authenticate against Vertex; use gcp_adc or gcp_service_account", cred.AuthType)
	}
	return validateHostGoogleCredentialDestination(cred)
}

// validateHostGoogleCredentialDestination rejects a row that would send the
// host's Google credentials (ADC, or a key file on the host) to a base URL
// other than Google's own Vertex AI endpoints; see ProviderConfig.Managed.
// The adapters refuse the same rows, so one stored before this check never
// sends them either.
func validateHostGoogleCredentialDestination(cred ManagedProviderCredential) error {
	if !HasResolvedProviderValue(cred.BaseURL) || IsVertexEndpoint(cred.BaseURL) {
		return nil
	}
	ownJSON := HasResolvedProviderValue(cred.ServiceAccountJSON) || HasResolvedProviderValue(cred.ServiceAccountJSONBase64)
	switch strings.ToLower(strings.TrimSpace(cred.AuthType)) {
	case "gcp_adc", "adc", "google_adc":
	case "", "gcp_service_account", "service_account":
		if ownJSON {
			return nil
		}
	default:
		return nil
	}
	return credentialFieldError(CredentialFieldBaseURL, "a base URL that is not a Google Vertex AI endpoint needs auth_type gcp_service_account with service_account_json saved with the provider: the host's Google credentials are only sent to Google's Vertex AI endpoints")
}

// validateHostAWSCredentialDestination rejects a Bedrock or Bedrock Mantle
// row that would send the host's AWS credentials (AWS_BEARER_TOKEN_BEDROCK or
// the SDK credential chain) to a base URL other than AWS's own Bedrock
// endpoints; see ProviderConfig.Managed. A row with an API key of its own
// authenticates with that key wherever it points. The adapters refuse the
// same rows, so one stored before this check never sends them either.
func validateHostAWSCredentialDestination(cred ManagedProviderCredential) error {
	providerType := strings.ToLower(strings.TrimSpace(cred.Type))
	if providerType != "bedrock" && providerType != "bedrock-mantle" {
		return nil
	}
	if IsBedrockDestination(cred.BaseURL) || slices.ContainsFunc(cred.APIKeys, HasResolvedProviderValue) {
		return nil
	}
	return credentialFieldError(CredentialFieldBaseURL, "%s", ErrHostAWSCredentialsWithheld.Error())
}

// validateCredentialProxyURL rejects a malformed outbound proxy before the
// row is stored, naming the field so the form can point at it. The message
// never includes the value, which may carry proxy credentials.
func validateCredentialProxyURL(cred ManagedProviderCredential) error {
	if strings.TrimSpace(cred.ProxyURL) == "" {
		return nil
	}
	if _, err := httpclient.ParseProxyURL(cred.ProxyURL); err != nil {
		return credentialFieldError(CredentialFieldProxyURL, "%s", err.Error())
	}
	return nil
}

// maxAPIKeyDescriptionLength bounds a description to a short label, in
// characters.
const maxAPIKeyDescriptionLength = 200

// validateCredentialAPIKeyDescriptions checks the descriptions of single API
// keys: none without a key to pair with, and each one a short label.
func validateCredentialAPIKeyDescriptions(cred ManagedProviderCredential) error {
	if len(cred.APIKeyDescriptions) > len(cred.APIKeys) {
		return credentialFieldError(CredentialFieldAPIKeyDescriptions, "%d descriptions for %d API keys; each description belongs to the API key at the same position", len(cred.APIKeyDescriptions), len(cred.APIKeys))
	}
	for i, description := range cred.APIKeyDescriptions {
		if utf8.RuneCountInString(description) > maxAPIKeyDescriptionLength {
			return credentialFieldError(CredentialFieldAPIKeyDescriptions, "description of API key %d is longer than %d characters", i+1, maxAPIKeyDescriptionLength)
		}
	}
	return nil
}

// validateCredentialAPIKeyProxyURLs checks the proxies of single API keys:
// none without a key to pair with, each one a valid proxy URL, and no key
// listed twice with two different proxies. Messages name the entry by
// position, never its value, which may carry credentials.
func validateCredentialAPIKeyProxyURLs(cred ManagedProviderCredential) error {
	if len(cred.APIKeyProxyURLs) > len(cred.APIKeys) {
		return credentialFieldError(CredentialFieldProxyURL, "%d proxies for %d API keys; each proxy belongs to the API key at the same position", len(cred.APIKeyProxyURLs), len(cred.APIKeys))
	}
	for i, proxy := range cred.APIKeyProxyURLs {
		if strings.TrimSpace(proxy) == "" {
			continue
		}
		if _, err := httpclient.ParseProxyURL(proxy); err != nil {
			return credentialFieldError(CredentialFieldProxyURL, "proxy of API key %d: %s", i+1, err.Error())
		}
	}
	keys := make([]sourcedKey, len(cred.APIKeys))
	for i, key := range cred.APIKeys {
		keys[i] = sourcedKey{Value: key}
		if i < len(cred.APIKeyProxyURLs) && strings.TrimSpace(cred.APIKeyProxyURLs[i]) != "" {
			keys[i].ProxyURL = strings.TrimSpace(cred.APIKeyProxyURLs[i])
			keys[i].ProxySource = "the proxy of API key " + strconv.Itoa(i+1)
		}
	}
	if err := checkKeyProxies(keys); err != nil {
		return credentialFieldError(CredentialFieldProxyURL, "%s", err.Error())
	}
	return nil
}
