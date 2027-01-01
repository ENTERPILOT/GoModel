package chatgpt

import (
	"encoding/base64"
	"strings"
	"time"

	"github.com/goccy/go-json"
)

// accountIDClaim is the JWT claim the ChatGPT access token carries the
// subscription's account ID in. Codex sends that ID as chatgpt-account-id, so
// deriving it from the token keeps the provider single-credential.
const accountIDClaim = "https://api.openai.com/auth"

// accountIDFromToken extracts the ChatGPT account ID from an access token.
// It returns "" for anything that is not a JWT with that claim; the header is
// optional, so an unreadable token is not an error here.
// expFromToken reads the JWT expiry of a ChatGPT access token. The zero time
// means the token has no readable expiry, so callers treat it as usable until
// the backend rejects it.
func expFromToken(token string) time.Time {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return time.Time{}
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}
	}
	var claims struct {
		Exp int64 `json:"exp"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return time.Time{}
	}
	if claims.Exp == 0 {
		return time.Time{}
	}
	return time.Unix(claims.Exp, 0)
}

func accountIDFromToken(token string) string {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var claims map[string]json.RawMessage
	if err := json.Unmarshal(payload, &claims); err != nil {
		return ""
	}
	var auth struct {
		AccountID string `json:"chatgpt_account_id"`
	}
	if err := json.Unmarshal(claims[accountIDClaim], &auth); err != nil {
		return ""
	}
	return auth.AccountID
}
