package authkeys

import (
	"fmt"
	"strings"
)

// DeletionPolicy decides what deleting a managed auth key does.
type DeletionPolicy string

const (
	// DeletionPolicySoft deactivates the key and keeps it listed. It is the
	// default: every key ever issued stays on record.
	DeletionPolicySoft DeletionPolicy = "soft"
	// DeletionPolicySoftAndHide deactivates the key and hides it from the
	// dashboard and the default admin listing. The record stays in storage.
	DeletionPolicySoftAndHide DeletionPolicy = "soft-and-hide"
	// DeletionPolicyHard removes the record from storage. Only a key that can
	// no longer authenticate may be removed.
	DeletionPolicyHard DeletionPolicy = "hard"

	// DefaultDeletionPolicy is the policy used when none is configured.
	DefaultDeletionPolicy = DeletionPolicySoft
)

// ParseDeletionPolicy trims and lowercases value and returns the policy it
// names. Empty selects DefaultDeletionPolicy.
func ParseDeletionPolicy(value string) (DeletionPolicy, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return DefaultDeletionPolicy, nil
	}
	switch policy := DeletionPolicy(value); policy {
	case DeletionPolicySoft, DeletionPolicySoftAndHide, DeletionPolicyHard:
		return policy, nil
	}
	return "", fmt.Errorf("must be one of %s, %s, %s; got %q",
		DeletionPolicySoft, DeletionPolicySoftAndHide, DeletionPolicyHard, value)
}
