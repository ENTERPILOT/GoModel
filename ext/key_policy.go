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

// KeyInfo summarizes an existing auth key within the caller's user_path subtree
// for policy checks.
type KeyInfo struct {
	ID        string
	Name      string
	UserPath  string
	Enabled   bool
	ExpiresAt *time.Time
}

// KeyPolicy governs managed auth key creation (POST /admin/auth-keys) for
// extension-authenticated callers. Gateway-admin key imports
// (POST /admin/auth-keys/import) are outside this contract.
// AuthorizeKey receives the existing keys within who.UserPath's subtree and may
// return a modified KeyRequest (for example applying a default TTL) or an error
// to deny creation.
type KeyPolicy interface {
	AuthorizeKey(ctx context.Context, who Authentication, req KeyRequest, existing []KeyInfo) (KeyRequest, error)
}
