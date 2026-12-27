package apiaccess

import (
	"slices"
	"strings"
)

// Before a key had a list it had two flags: dashboard access, now the Admin
// group, and passthrough access, now the Passthrough group. Both stay in the
// API and in storage, derived from the list.

// Flags returns the two flags a list stands for. Each is true only for its
// whole group: a key narrowed to some /p paths has no passthrough flag, so a
// reader that knows only the flags keeps it off the passthrough routes.
func Flags(access []string) (dashboard, passthrough bool) {
	return slices.Contains(access, string(Admin)), slices.Contains(access, string(Passthrough))
}

// FromFlags returns the list a key without one holds: Standard, plus what
// its flags grant.
func FromFlags(dashboard, passthrough bool) []string {
	access := []string{Standard}
	if passthrough {
		access = append(access, string(Passthrough))
	}
	if dashboard {
		access = append(access, string(Admin))
	}
	return access
}

// Stored returns the access of a record as storage holds it. A record
// without a list is read from its flags. A record with one keeps it, except
// that a group whose flag is stored as false is revoked: only a version that
// does not know the list writes a flag alone, and what it revoked stays
// revoked, the patterns under /p included. A list that never held the
// Passthrough group has no flag to lose, so its patterns stay. The result is
// empty when nothing is left.
func Stored(access []string, dashboard, passthrough bool) []string {
	if len(access) == 0 {
		return FromFlags(dashboard, passthrough)
	}
	if !dashboard && slices.Contains(access, string(Admin)) {
		access = Revoke(access, Admin)
	}
	if !passthrough && slices.Contains(access, string(Passthrough)) {
		access = Revoke(access, Passthrough)
	}
	return access
}

// Grant returns access with group added, in canonical order. It is how the
// two flags are set, so group is Admin or Passthrough.
func Grant(access []string, group Group) []string {
	if slices.Contains(access, string(group)) {
		return access
	}
	// Names come before patterns, and Passthrough before Admin.
	at := slices.IndexFunc(access, func(entry string) bool {
		_, path := splitPattern(entry)
		return strings.HasPrefix(path, "/") || (group == Passthrough && entry == string(Admin))
	})
	if at < 0 {
		at = len(access)
	}
	return slices.Insert(slices.Clone(access), at, string(group))
}

// Revoke returns access without group. Revoking Passthrough also removes the
// patterns under /p, so the key reaches no passthrough route afterwards. The
// result is empty when the key held nothing else.
func Revoke(access []string, group Group) []string {
	return slices.DeleteFunc(slices.Clone(access), func(entry string) bool {
		return entry == string(group) || (group == Passthrough && ReachesPassthrough(entry))
	})
}
