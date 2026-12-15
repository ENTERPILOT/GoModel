package ext

import (
	"context"
	"time"
)

// KeyRequest describes a managed auth key creation request evaluated by a KeyPolicy.
type KeyRequest struct {
	Name          string
	Description   string
	UserPath      string
	Labels        []string
	AllowedModels []string
	APIAccess     []string
	ExpiresAt     *time.Time
}

// KeyInfo summarizes an existing auth key owned by a principal for policy checks.
type KeyInfo struct {
	ID               string
	Name             string
	UserPath         string
	OwnerPrincipalID string
	Enabled          bool
	ExpiresAt        *time.Time
}

// KeyPolicy governs managed auth key creation for extension-authenticated callers.
// AuthorizeKey may return a modified KeyRequest (for example applying a default TTL)
// or an error to deny creation.
type KeyPolicy interface {
	AuthorizeKey(ctx context.Context, who Authentication, req KeyRequest, owned []KeyInfo) (KeyRequest, error)
}
