package apiaccess

import (
	"errors"
	"slices"
	"strings"
)

// A user path may carry a list too. There it is a limit, not a grant: a
// request must pass the list of its credential and the list of every user
// path between its own and the root, so a list can narrow what the paths
// above it permit and never widen it.

// NormalizeLimit validates the list of a user path and returns it in
// canonical form; see Normalize. A list without entries stays empty: the
// path sets no limit. The Admin group cannot be named, because a path never
// limits the admin API.
func NormalizeLimit(entries []string) ([]string, error) {
	if !slices.ContainsFunc(entries, func(entry string) bool { return strings.TrimSpace(entry) != "" }) {
		return nil, nil
	}
	limit, err := Normalize(entries)
	if err != nil {
		return nil, err
	}
	if slices.Contains(limit, string(Admin)) {
		return nil, errors.New(`a user path cannot limit the "admin" group: access to the admin API is granted to each key`)
	}
	return limit, nil
}

// WithinLimit reports whether limit, the list of a user path, lets a request
// through to a route of group. An empty limit lets every request through.
// So does the admin API: what a credential may do there is a matter of its
// own access and its admin permissions, and a limit on the root path would
// otherwise lock every dashboard user out.
func WithinLimit(limit []string, group Group, method, escapedPath string) bool {
	return len(limit) == 0 || group == Admin || Allows(limit, group, method, escapedPath)
}
