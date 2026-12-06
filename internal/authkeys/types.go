package authkeys

import (
	"fmt"
	"strings"
	"time"
)

const (
	// DefaultTokenPrefix is the managed API key prefix used when none is
	// configured.
	DefaultTokenPrefix = "sk_gom_"
	// MaxTokenPrefixLength bounds a configured prefix. Authentication applies
	// the same bound to the prefix of a presented token, so never lower it:
	// keys issued under a longer prefix would stop authenticating.
	MaxTokenPrefixLength = 32
	secretBytes          = 32
	// secretLength is the length of the base64url (unpadded) secret every
	// issued key ends with. It is what lets authentication find the secret
	// without knowing which prefix the key was issued under.
	secretLength = (secretBytes*8 + 5) / 6

	// ImportedFromLiteLLM marks a key imported from a LiteLLM proxy. Its
	// SecretHash is the SHA-256 of the whole "sk-..." token, as LiteLLM stores
	// it, so the old token keeps working without GoModel ever seeing it.
	ImportedFromLiteLLM = "litellm"
	liteLLMTokenPrefix  = "sk-"
)

// DeletionPolicy decides what deleting a managed key does to its record.
type DeletionPolicy string

const (
	// DeletionPolicySoft deactivates the key and keeps its record, so the
	// dashboard still lists it as inactive. The default.
	DeletionPolicySoft DeletionPolicy = "soft"
	// DeletionPolicySoftAndHide deactivates the key and keeps its record, but
	// the dashboard no longer lists it. The admin API still returns it.
	DeletionPolicySoftAndHide DeletionPolicy = "soft-and-hide"
	// DeletionPolicyHard removes the record from storage.
	DeletionPolicyHard DeletionPolicy = "hard"
)

// ParseDeletionPolicy trims and lowercases value and checks it names a
// policy. Empty means DeletionPolicySoft.
func ParseDeletionPolicy(value string) (DeletionPolicy, error) {
	switch policy := DeletionPolicy(strings.ToLower(strings.TrimSpace(value))); policy {
	case "":
		return DeletionPolicySoft, nil
	case DeletionPolicySoft, DeletionPolicySoftAndHide, DeletionPolicyHard:
		return policy, nil
	default:
		return "", fmt.Errorf("must be one of: %s, %s, %s", DeletionPolicySoft, DeletionPolicySoftAndHide, DeletionPolicyHard)
	}
}

// AuthKey is the persisted auth key record.
type AuthKey struct {
	ID          string   `json:"id" bson:"_id"`
	Name        string   `json:"name" bson:"name"`
	Description string   `json:"description,omitempty" bson:"description,omitempty"`
	UserPath    string   `json:"user_path,omitempty" bson:"user_path,omitempty"`
	Labels      []string `json:"labels,omitempty" bson:"labels,omitempty"`
	// AllowedModels restricts the key to the listed model selectors (exact
	// "provider/model", provider-wide "provider/", or model-wide "model").
	// Empty means the key alone imposes no model restriction.
	AllowedModels []string `json:"allowed_models,omitempty" bson:"allowed_models,omitempty"`
	// DashboardAccess grants the key access to the admin API and dashboard.
	// Keys without it can still call every model endpoint and /v1/usage.
	DashboardAccess bool `json:"dashboard_access" bson:"dashboard_access,omitempty"`
	// PassthroughAccess lets the key call the provider passthrough routes
	// (/p/{provider}/...), which reach the provider account directly. Keys
	// issued before the flag existed keep it; new keys start without it.
	PassthroughAccess bool       `json:"passthrough_access" bson:"passthrough_access"`
	RedactedValue     string     `json:"redacted_value" bson:"redacted_value"`
	SecretHash        string     `json:"-" bson:"secret_hash"`
	Enabled           bool       `json:"enabled" bson:"enabled"`
	ExpiresAt         *time.Time `json:"expires_at,omitempty" bson:"expires_at,omitempty"`
	DeactivatedAt     *time.Time `json:"deactivated_at,omitempty" bson:"deactivated_at,omitempty"`
	CreatedAt         time.Time  `json:"created_at" bson:"created_at"`
	UpdatedAt         time.Time  `json:"updated_at" bson:"updated_at"`
	// ImportedFrom names the gateway an imported key came from, such as
	// ImportedFromLiteLLM. Empty for keys GoModel issued.
	ImportedFrom string `json:"imported_from,omitempty" bson:"imported_from,omitempty"`
}

// View is the admin-facing representation of a managed auth key.
type View struct {
	AuthKey
	Active bool `json:"active"`
	// LastUsedAt is the key's newest request-log activity, overlaid by the admin
	// list handler; presentation-only and never persisted.
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
}

// IssuedKey is returned once on create and includes the plaintext token value.
type IssuedKey struct {
	View
	Value string `json:"value"`
}

// CreateInput captures the admin request for issuing a new auth key.
type CreateInput struct {
	Name              string
	Description       string
	UserPath          string
	Labels            []string
	AllowedModels     []string
	DashboardAccess   bool
	PassthroughAccess bool
	ExpiresAt         *time.Time
}

// ImportInput captures the admin request for importing a key another gateway
// issued. Only the token's hash is imported, never the token.
type ImportInput struct {
	CreateInput
	ImportedFrom  string
	SecretHash    string
	RedactedValue string
	// Disabled marks a key the source gateway blocked or expired: an
	// existing import is deactivated, and a missing one is not created.
	Disabled bool
	// AuthorizeUpdate, when set, is asked before an import rewrites a key
	// that already exists, with that key as stored. An error stops the
	// import and is returned as is. The caller cannot ask beforehand: the
	// key may be one another instance imported, which this one learns of
	// only when its own insert is refused.
	AuthorizeUpdate func(existing AuthKey) error
}

// ImportOutcome reports what Import did with a key.
type ImportOutcome int

const (
	// ImportCreated means the key was new and is now stored.
	ImportCreated ImportOutcome = iota
	// ImportUpdated means an earlier import of the key was brought up to date.
	ImportUpdated
	// ImportSkipped means a disabled key had never been imported, so nothing
	// was stored.
	ImportSkipped
)

// Active reports whether the key can currently authenticate requests.
func (k AuthKey) Active(now time.Time) bool {
	if !k.Enabled {
		return false
	}
	if k.DeactivatedAt != nil {
		return false
	}
	if k.ExpiresAt != nil && !k.ExpiresAt.After(now) {
		return false
	}
	return true
}
