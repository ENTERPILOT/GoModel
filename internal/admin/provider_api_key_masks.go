package admin

import (
	"strconv"
	"strings"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers"
)

const (
	// apiKeyMaskSlotSeparator splits a masked API key from the 1-based
	// position of the stored key it stands for: "...#2" is the second key.
	apiKeyMaskSlotSeparator = "#"
	// A masked API key shows its first and last few characters so operators
	// can tell keys apart; the prefix usually names the key type ("sk-pr").
	apiKeyHintPrefixLength = 5
	apiKeyHintSuffixLength = 3
	// apiKeyHintMinLength is the shortest key that shows a hint; a shorter
	// key would reveal too much of itself, so it is fully masked.
	apiKeyHintMinLength = 20
)

// redactAPIKeys keeps the entry count (so operators can see how many keys are
// configured) but masks every literal value; secret references are kept. A
// mask shows the key's first and last few characters and names its stored
// position ("sk-pr***********7Qa#2"), so a client that removes or reorders
// masked entries still keeps the keys it meant to.
func redactAPIKeys(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	redacted := make([]string, len(values))
	for i, value := range values {
		redacted[i] = redactCredentialValue(value)
		if redacted[i] == redactedCredentialValue {
			redacted[i] = apiKeyHint(value) + apiKeyMaskSlotSeparator + strconv.Itoa(i+1)
		}
	}
	return redacted
}

// apiKeyHint masks the middle of a key behind a fixed-width run of asterisks,
// so the mask does not reveal the key's length.
func apiKeyHint(value string) string {
	runes := []rune(value)
	if len(runes) < apiKeyHintMinLength {
		return redactedCredentialValue
	}
	return string(runes[:apiKeyHintPrefixLength]) + redactedCredentialValue + string(runes[len(runes)-apiKeyHintSuffixLength:])
}

// mergeRedactedAPIKeys resolves masked entries in api_keys against the stored
// list at save time and also returns the stored keys it resolved that way. A
// mask naming a position ("sk-pr***********7Qa#2") keeps that stored key
// wherever it now sits. A bare all-asterisk mask, as older clients send,
// keeps the stored key at its own index. A mask with no stored key behind it
// is rejected, and so is one whose visible characters no longer match that
// key because the list changed since it was read. The check is best effort:
// a fully masked short key, or another key with the same visible characters,
// still resolves by slot alone.
func mergeRedactedAPIKeys(incoming, stored []string) (merged, kept []string, err error) {
	if incoming == nil {
		return nil, nil, nil
	}
	merged = make([]string, len(incoming))
	for i, value := range incoming {
		slot, masked := maskedAPIKeySlot(value, i)
		if !masked {
			merged[i] = value
			continue
		}
		if slot < 0 || slot >= len(stored) {
			return nil, nil, core.NewInvalidRequestError("api_keys entry is redacted but has no stored value to preserve; provide the real value", nil).
				WithParam(providers.CredentialFieldAPIKeys)
		}
		if staleAPIKeyHint(value, stored[slot]) {
			return nil, nil, core.NewInvalidRequestError("api_keys entry no longer matches its stored key; reload the provider and try again", nil).
				WithParam(providers.CredentialFieldAPIKeys)
		}
		merged[i] = stored[slot]
		kept = append(kept, stored[slot])
	}
	return merged, kept, nil
}

// mergeAPIKeyDescriptions returns the description of each API key of a save,
// entry i for incomingKeys entry i, without trailing empty entries. A request
// without the list keeps every stored description on its key, which a masked
// key names by its number and a key sent in full by its value: a client that
// does not send descriptions neither drops them nor leaves one on another key
// when it removes or reorders keys.
func mergeAPIKeyDescriptions(incoming, incomingKeys []string, current *providers.ManagedProviderCredential) []string {
	descriptions := make([]string, len(incoming))
	for i, description := range incoming {
		descriptions[i] = strings.TrimSpace(description)
	}
	if incoming == nil && current != nil {
		descriptions = make([]string, len(incomingKeys))
		for i := range incomingKeys {
			if slot := storedAPIKeySlot(incomingKeys, i, current.APIKeys); slot >= 0 && slot < len(current.APIKeyDescriptions) {
				descriptions[i] = current.APIKeyDescriptions[slot]
			}
		}
	}
	for len(descriptions) > 0 && descriptions[len(descriptions)-1] == "" {
		descriptions = descriptions[:len(descriptions)-1]
	}
	if len(descriptions) == 0 {
		return nil
	}
	return descriptions
}

// maskedAPIKeySlot reports whether value is a mask and, if so, the 0-based
// stored index it stands for. A bare all-asterisk mask, as older clients
// send, stands for its own index. Any other value holding the view's fixed
// run of asterisks is a generated mask and must be exactly "<mask>#N"; an
// edited one returns -1, which matches no stored key, instead of being saved
// as a key. A real key with a shorter run of asterisks is kept as sent.
func maskedAPIKeySlot(value string, index int) (int, bool) {
	if isRedactedCredentialValue(value) {
		return index, true
	}
	if !strings.Contains(value, redactedCredentialValue) {
		return 0, false
	}
	sep := strings.LastIndex(value, apiKeyMaskSlotSeparator)
	if sep < 0 {
		return -1, true
	}
	if mask := value[:sep]; mask != redactedCredentialValue && !isAPIKeyHint(mask) {
		return -1, true
	}
	n, err := strconv.Atoi(value[sep+1:])
	if err != nil || n < 1 {
		return -1, true
	}
	return n - 1, true
}

// isAPIKeyHint reports whether value has the hinted shape apiKeyHint emits:
// the prefix, the fixed run of asterisks, then the suffix. Checking the
// asterisks at their fixed position keeps a "#" among the visible characters
// from being read as the slot separator.
func isAPIKeyHint(value string) bool {
	runes := []rune(value)
	if len(runes) != apiKeyHintPrefixLength+len(redactedCredentialValue)+apiKeyHintSuffixLength {
		return false
	}
	return string(runes[apiKeyHintPrefixLength:len(runes)-apiKeyHintSuffixLength]) == redactedCredentialValue
}

// staleAPIKeyHint reports whether a hinted slot mask shows characters other
// than those of the stored key it names. A mask without visible characters
// cannot be checked and is never stale.
func staleAPIKeyHint(mask, stored string) bool {
	hint := mask[:max(strings.LastIndex(mask, apiKeyMaskSlotSeparator), 0)]
	return isAPIKeyHint(hint) && hint != apiKeyHint(stored)
}
