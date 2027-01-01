// Package apiaccess decides which gateway endpoints a managed API key may
// call. A key holds a list of entries. An entry is a group of routes, named
// after the protocol it serves, or a manual endpoint pattern such as
// "POST /p/openrouter/v1/chat/completions".
package apiaccess

import (
	"fmt"
	"net/url"
	"slices"
	"strings"
)

// Group names the set of routes one entry opens. Every route that takes a
// credential belongs to exactly one group, declared where it is registered.
type Group string

const (
	// OpenAI is the OpenAI-compatible /v1 routes that no other group holds.
	OpenAI Group = "openai"
	// Anthropic is the Messages API under /v1/messages.
	Anthropic Group = "anthropic"
	// Gemini is the Gemini API under /v1beta.
	Gemini Group = "gemini"
	// MCP is the MCP gateway under /mcp.
	MCP Group = "mcp"
	// Info is what a key may read about the gateway and itself: /v1/models,
	// /v1/usage and /v1/auth/verify. OpenAI, Anthropic, Gemini and MCP each
	// open it too, because their clients list models; the entry itself is
	// for a key that holds patterns only.
	Info Group = "info"
	// Passthrough is the provider passthrough routes under /p.
	Passthrough Group = "passthrough"
	// Admin is the admin API, and with it the dashboard.
	Admin Group = "admin"
	// Extension holds routes an extension registers outside the admin API.
	// No entry names it; Standard covers it.
	Extension Group = "extension"

	// Standard is the entry for every group except Passthrough and Admin,
	// including groups added later. It is what a key without a list holds.
	Standard = "standard"
)

// entryNames lists the entries that are not patterns, in canonical order.
var entryNames = []string{
	Standard, string(OpenAI), string(Anthropic), string(Gemini), string(MCP), string(Info),
	string(Passthrough), string(Admin),
}

// Groups returns the groups an entry can name, in canonical order.
func Groups() []Group {
	groups := make([]Group, 0, len(entryNames)-1)
	for _, name := range entryNames[1:] {
		groups = append(groups, Group(name))
	}
	return groups
}

// Normalize validates entries and returns the canonical list: names first, in
// a fixed order, then patterns as given, without duplicates. Names are
// lowercased and a pattern's method is uppercased. A list without entries is
// [Standard]. Standard drops the groups it already covers, and Info is
// dropped beside a group that opens it.
func Normalize(entries []string) ([]string, error) {
	named := map[string]bool{}
	var patterns []string
	for _, raw := range entries {
		entry := strings.TrimSpace(raw)
		if entry == "" {
			continue
		}
		if name := strings.ToLower(entry); slices.Contains(entryNames, name) {
			named[name] = true
			continue
		}
		if !strings.Contains(entry, "/") {
			return nil, fmt.Errorf("unknown API access group %q: use one of %s, or an endpoint pattern such as \"POST /v1/embeddings\"",
				entry, strings.Join(entryNames, ", "))
		}
		pattern, err := normalizePattern(entry)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(patterns, pattern) {
			patterns = append(patterns, pattern)
		}
	}
	opensInfo := slices.ContainsFunc(entryNames, func(name string) bool { return named[name] && impliesInfo(name) })
	result := make([]string, 0, len(named)+len(patterns))
	for _, name := range entryNames {
		covered := (named[Standard] && name != Standard && !Privileged(name)) || (name == string(Info) && opensInfo)
		if named[name] && !covered {
			result = append(result, name)
		}
	}
	result = append(result, patterns...)
	if len(result) == 0 {
		return []string{Standard}, nil
	}
	return result, nil
}

// Allows reports whether a key holding access may call a route of group with
// method on escapedPath, the request path as the client sent it. A name is
// matched against the route's group and a pattern against the path; a route
// that declared no group is reachable by pattern only. An entry that is
// neither is ignored, and a key without entries may call nothing: the
// default for a key that never got a list is applied where it is stored.
func Allows(access []string, group Group, method, escapedPath string) bool {
	for _, entry := range access {
		if group != "" && covers(entry, group) {
			return true
		}
		// Admin access is all or nothing: what a key may do there is a
		// matter of admin permissions, never of a path.
		if group != Admin && matchPattern(entry, method, escapedPath) {
			return true
		}
	}
	return false
}

// covers reports whether a named entry opens the routes of group.
func covers(entry string, group Group) bool {
	if entry == Standard {
		return group != Passthrough && group != Admin
	}
	if group == Info && impliesInfo(entry) {
		return true
	}
	return entry == string(group) && group != Extension
}

// impliesInfo reports whether a named entry also opens the Info routes.
func impliesInfo(entry string) bool {
	switch Group(entry) {
	case OpenAI, Anthropic, Gemini, MCP:
		return true
	}
	return false
}

// Privileged reports whether entry reaches past the model endpoints: the
// admin API, or the provider account through a passthrough route. Adding or
// removing such an entry takes more than the right to edit a key.
func Privileged(entry string) bool {
	return entry == string(Admin) || ReachesPassthrough(entry)
}

// Covers reports whether caller grants every route and group capability that
// target grants.
func Covers(caller, target []string) bool {
	for _, entry := range target {
		if !coversEntry(caller, entry) {
			return false
		}
	}
	return true
}

func coversEntry(caller []string, target string) bool {
	if slices.Contains(entryNames, target) {
		if target == Standard {
			return slices.Contains(caller, Standard)
		}
		return coversGroup(caller, Group(target))
	}
	if _, segments, ok := parseValidPattern(target); ok {
		if slices.ContainsFunc(caller, func(entry string) bool { return patternCovers(entry, target) }) {
			return true
		}
		groups, ok := patternGroups(segments)
		if !ok {
			return false
		}
		for _, group := range groups {
			if !coversGroup(caller, group) {
				return false
			}
		}
		return true
	}
	return slices.Contains(caller, target)
}

func coversGroup(caller []string, group Group) bool {
	return slices.ContainsFunc(caller, func(entry string) bool {
		return covers(entry, group)
	})
}

// ReachesPassthrough reports whether entry opens a passthrough route: the
// Passthrough group, or a pattern under /p.
func ReachesPassthrough(entry string) bool {
	if entry == string(Passthrough) {
		return true
	}
	_, path := splitPattern(entry)
	if !strings.HasPrefix(path, "/") {
		return false
	}
	first, _, _ := strings.Cut(path[1:], "/")
	decoded, err := url.PathUnescape(first)
	return err == nil && decoded == "p"
}

// PrivilegedChange returns the privileged entries after holds that before
// does not, and whether before holds one that after does not.
func PrivilegedChange(before, after []string) (added []string, removed bool) {
	for _, entry := range after {
		if Privileged(entry) && !slices.Contains(before, entry) {
			added = append(added, entry)
		}
	}
	removed = slices.ContainsFunc(before, func(entry string) bool {
		return Privileged(entry) && !slices.Contains(after, entry)
	})
	return added, removed
}
