package users

import (
	"slices"

	"github.com/enterpilot/gomodel/internal/apiaccess"
)

// APIAccessLimit is the API access list one user path sets.
type APIAccessLimit struct {
	UserPath  string   `json:"user_path"`
	APIAccess []string `json:"api_access"`
}

// APIAccessLimits returns the API access lists in force on userPath, root
// first: its own and every ancestor's. A request without a user path answers
// to the root; see DeniedAPIAccess.
func (s *Service) APIAccessLimits(userPath string) []APIAccessLimit {
	snap := s.snapshot()
	if !snap.apiAccess {
		return nil
	}
	var limits []APIAccessLimit
	for _, ancestor := range slices.Backward(policyAncestors(userPath)) {
		if user, ok := snap.byPath[ancestor]; ok && len(user.APIAccess) > 0 {
			limits = append(limits, APIAccessLimit{UserPath: ancestor, APIAccess: slices.Clone(user.APIAccess)})
		}
	}
	return limits
}

// DeniedAPIAccess returns the user path whose API access list keeps a
// request on userPath from a route of group, or "" when none does. The list
// of the path and of every ancestor must each let the request through, so a
// child can narrow but never widen what its group permits; the nearest path
// that refuses is the one returned. A request without a user path answers to
// the root, as it does for the request policy: a key bound to no path would
// otherwise step around every limit by sending no path. A path limits the
// model and passthrough endpoints, never the admin API; see
// apiaccess.WithinLimit.
func (s *Service) DeniedAPIAccess(userPath string, group apiaccess.Group, method, escapedPath string) string {
	snap := s.snapshot()
	if !snap.apiAccess {
		return ""
	}
	for _, ancestor := range policyAncestors(userPath) {
		user, ok := snap.byPath[ancestor]
		if ok && !apiaccess.WithinLimit(user.APIAccess, group, method, escapedPath) {
			return ancestor
		}
	}
	return ""
}

// normalizeAPIAccess validates the API access list of one row.
func normalizeAPIAccess(entries []string) ([]string, error) {
	limit, err := apiaccess.NormalizeLimit(entries)
	if err != nil {
		return nil, newValidationError("invalid api_access: "+err.Error(), err)
	}
	return limit, nil
}
