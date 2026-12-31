package requestparams

import (
	"bytes"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/goccy/go-json"

	"github.com/enterpilot/gomodel/internal/core"
)

// Ceilings are upper bounds on what one provider attempt may ask for. A
// ceiling lowers a request's value and never raises it. The token ceiling
// also fills in a limit a request leaves out, since an omitted limit is no
// limit at all; the effort ceiling adds nothing, so it never switches
// reasoning on. Zero values mean no ceiling.
type Ceilings struct {
	// ReasoningEffort is the highest level of ReasoningEffortLevels allowed.
	ReasoningEffort string
	// CapDefaultReasoningEffort enforces ReasoningEffort when the client omits
	// reasoning on models that think by default.
	CapDefaultReasoningEffort bool
	// OutputTokens is the highest output token limit allowed, in any of the
	// token-limit spellings.
	OutputTokens int
	// ModelOutputTokens is the most output tokens the attempt's model
	// produces, when the catalogue knows it. It is no ceiling: a request that
	// sends no limit gets the lower of it and OutputTokens, because a ceiling
	// above what the model takes would be refused upstream as a limit.
	ModelOutputTokens int
}

// filledOutputTokens is the limit given to a request that sends none.
func (c Ceilings) filledOutputTokens() int {
	if c.ModelOutputTokens > 0 && c.ModelOutputTokens < c.OutputTokens {
		return c.ModelOutputTokens
	}
	return c.OutputTokens
}

// IsZero reports whether no ceiling is set.
func (c Ceilings) IsZero() bool {
	return c.ReasoningEffort == "" && c.OutputTokens <= 0
}

// Tighten returns the lower of each ceiling in c and other, so combining
// ceilings can only narrow them.
func (c Ceilings) Tighten(other Ceilings) Ceilings {
	if other.ReasoningEffort != "" && (c.ReasoningEffort == "" || EffortRank(other.ReasoningEffort) < EffortRank(c.ReasoningEffort)) {
		c.ReasoningEffort = other.ReasoningEffort
	}
	if other.CapDefaultReasoningEffort {
		c.CapDefaultReasoningEffort = true
	}
	if other.OutputTokens > 0 && (c.OutputTokens <= 0 || other.OutputTokens < c.OutputTokens) {
		c.OutputTokens = other.OutputTokens
	}
	return c
}

// CapChatTokens returns req with its output token limit within the token
// ceiling. Adapters read max_tokens and, where that is unset,
// max_completion_tokens, so a request that sets neither gets max_tokens: its
// own max_output_tokens when that is within the ceiling (chat has no such
// member, so alone it would limit nothing upstream), otherwise the ceiling,
// or the model's own maximum when that is lower. Every spelling the request
// does carry is lowered to the ceiling in place, one inside extra_body
// included. The request is never mutated: the result is req itself when it
// is already within the ceiling and spells no limit in another letter case.
func CapChatTokens(req *core.ChatRequest, ceilings Ceilings) (*core.ChatRequest, error) {
	limit := ceilings.OutputTokens
	if req == nil || limit <= 0 {
		return req, nil
	}
	if respelled := req.ExtraFields.Respelled(tokenLimitSpellings...); len(respelled) > 0 {
		limit = lowestTokenLimit(req.ExtraFields, limit, respelled)
		cloned := *req
		cloned.ExtraFields = req.ExtraFields.Without(respelled...)
		req = &cloned
	}
	if fields, capped := capExtraBodyTokens(req.ExtraFields, limit); capped {
		cloned := *req
		cloned.ExtraFields = fields
		req = &cloned
	}
	if req.MaxTokens == nil && !carriesTokenLimit(req.ExtraFields, "max_completion_tokens") {
		return ApplyChat(req, nil, forcedTokenLimit("max_tokens", filledTokenLimit(req.ExtraFields, limit, ceilings, chatTokenLimitExtras)))
	}
	maxTokens, fields, changed, err := capTokens(req.MaxTokens, req.ExtraFields, limit, chatTokenLimitExtras)
	if err != nil || !changed {
		return req, err
	}
	cloned := *req
	cloned.MaxTokens, cloned.ExtraFields = maxTokens, fields
	return &cloned, nil
}

// CapResponsesTokens is CapChatTokens for the Responses API, whose only
// limit is max_output_tokens: a request that sets it in a chat spelling
// alone gets it there.
func CapResponsesTokens(req *core.ResponsesRequest, ceilings Ceilings) (*core.ResponsesRequest, error) {
	limit := ceilings.OutputTokens
	if req == nil || limit <= 0 {
		return req, nil
	}
	if respelled := req.ExtraFields.Respelled(tokenLimitSpellings...); len(respelled) > 0 {
		limit = lowestTokenLimit(req.ExtraFields, limit, respelled)
		cloned := *req
		cloned.ExtraFields = req.ExtraFields.Without(respelled...)
		req = &cloned
	}
	if fields, capped := capExtraBodyTokens(req.ExtraFields, limit); capped {
		cloned := *req
		cloned.ExtraFields = fields
		req = &cloned
	}
	if req.MaxOutputTokens == nil {
		return ApplyResponses(req, nil, forcedTokenLimit("max_output_tokens", filledTokenLimit(req.ExtraFields, limit, ceilings, responsesTokenLimitExtras)))
	}
	maxTokens, fields, changed, err := capTokens(req.MaxOutputTokens, req.ExtraFields, limit, responsesTokenLimitExtras)
	if err != nil || !changed {
		return req, err
	}
	cloned := *req
	cloned.MaxOutputTokens, cloned.ExtraFields = maxTokens, fields
	return &cloned, nil
}

// tokenLimitSpellings are the members a cap bounds. One spelled in another
// letter case (MAX_TOKENS) is dropped from a capped request, since an
// upstream that matches names case-insensitively would read it over the
// capped member. A limit it carries within the cap tightens the cap for the
// request first, so dropping it never raises the limit the client asked for.
var tokenLimitSpellings = slices.Collect(maps.Keys(tokenLimitKeys))

// carriesTokenLimit reports whether fields set key to anything but null,
// which is no limit.
func carriesTokenLimit(fields core.UnknownJSONFields, key string) bool {
	for _, raw := range fields.LookupAll(key) {
		if !core.IsJSONNull(bytes.TrimSpace(raw)) {
			return true
		}
	}
	return false
}

// lowestTokenLimit returns the lowest limit within limit that fields carry
// under keys, or limit when they carry none.
func lowestTokenLimit(fields core.UnknownJSONFields, limit int, keys []string) int {
	for _, key := range keys {
		if value, _ := boundedTokenLimit(fields.LookupAll(key), limit); value > 0 {
			limit = value
		}
	}
	return limit
}

// filledTokenLimit returns the limit written to a request that sets none in
// its endpoint's own member: the lowest it carries under keys within limit,
// or, when it carries none there, what the ceilings fill in. limit is the
// token ceiling, lowered already by a limit the request spells in another
// letter case.
func filledTokenLimit(fields core.UnknownJSONFields, limit int, ceilings Ceilings, keys []string) int {
	if carriesTokenLimitWithin(fields, limit, keys) {
		return lowestTokenLimit(fields, limit, keys)
	}
	return min(limit, ceilings.filledOutputTokens())
}

// carriesTokenLimitWithin reports whether fields carry a limit within limit
// under one of keys: a whole number from 1 to limit, which is the client's
// own limit and stays. Anything else there is no limit (see
// boundedTokenLimit).
func carriesTokenLimitWithin(fields core.UnknownJSONFields, limit int, keys []string) bool {
	for _, key := range keys {
		if slices.ContainsFunc(fields.LookupAll(key), func(raw json.RawMessage) bool { return isTokenLimitWithin(raw, limit) }) {
			return true
		}
	}
	return false
}

// isTokenLimitWithin reports whether raw is a whole number from 1 to limit.
func isTokenLimitWithin(raw json.RawMessage, limit int) bool {
	n, err := strconv.Atoi(string(bytes.TrimSpace(raw)))
	return err == nil && n >= 1 && n <= limit
}

// extraBodyField is the member a client library folds into the request it
// sends. One that arrives as a member of its own is forwarded as it is, and
// an upstream that is itself a proxy merges it into the body it sends on, so
// a token limit inside it is one more spelling of the limit.
const extraBodyField = "extra_body"

// capExtraBodyTokens returns fields with every token limit inside an
// extra_body member within limit, in any letter case and every occurrence
// of a repeated member. A whole number above limit is lowered to it. A
// value that is no limit (null, a string, a fraction, a number below 1) is
// dropped: merged over the capped member it would lift the limit, and
// writing limit there could raise a lower one the request sets. capped is
// false when nothing changed.
func capExtraBodyTokens(fields core.UnknownJSONFields, limit int) (_ core.UnknownJSONFields, capped bool) {
	rewritten := fields.Rewritten(func(name string, value json.RawMessage) json.RawMessage {
		if !strings.EqualFold(name, extraBodyField) {
			return value
		}
		body, changed := core.RewriteJSONObject(value, func(member string, raw json.RawMessage) json.RawMessage {
			if !isTokenLimitSpelling(member) || isTokenLimitWithin(raw, limit) {
				return raw
			}
			if n, err := strconv.Atoi(string(bytes.TrimSpace(raw))); err != nil || n < 1 {
				return nil
			}
			return json.RawMessage(strconv.Itoa(limit))
		})
		capped = capped || changed
		return body
	})
	return rewritten, capped
}

// isTokenLimitSpelling reports whether name spells a token limit in any
// letter case.
func isTokenLimitSpelling(name string) bool {
	return slices.ContainsFunc(tokenLimitSpellings, func(key string) bool { return strings.EqualFold(key, name) })
}

// forcedTokenLimit is the parameter set that writes limit as the request's
// only token limit: forcing it strips every other spelling the client sent.
func forcedTokenLimit(key string, limit int) Set {
	return Set{key: json.RawMessage(strconv.Itoa(limit))}
}

// capTokens brings the typed token limit and every spelling of it among keys
// in fields within limit. It returns the values a capped copy of the request
// carries, and whether anything changed.
func capTokens(typed *int, fields core.UnknownJSONFields, limit int, keys []string) (*int, core.UnknownJSONFields, bool, error) {
	changed := typed != nil && (*typed < 1 || *typed > limit)
	if changed {
		typed = &limit
	}
	var dropped []string
	var replaced map[string]json.RawMessage
	for _, key := range keys {
		value, rewrite := boundedTokenLimit(fields.LookupAll(key), limit)
		switch {
		case !rewrite:
		case value == 0:
			dropped = append(dropped, key)
		default:
			if replaced == nil {
				replaced = make(map[string]json.RawMessage, len(keys))
			}
			replaced[key] = json.RawMessage(strconv.Itoa(value))
		}
	}
	if len(dropped) == 0 && len(replaced) == 0 {
		return typed, fields, changed, nil
	}
	merged, err := core.MergeUnknownJSONFields(fields.Without(dropped...), replaced)
	if err != nil {
		return nil, fields, false, err
	}
	return typed, merged, true, nil
}

// boundedTokenLimit returns what one token-limit spelling carries once
// capped. Only a whole number from 1 to limit is within the cap: adapters
// and upstreams read anything else (a number below 1, a fraction, a string)
// as no limit, or as unlimited. rewrite is false when every occurrence of
// the member is within the cap. Otherwise value replaces them all: the
// lowest occurrence within the cap, limit when there is none, or 0, which
// drops a member that is only null (no limit) so no adapter prefers it to
// the spelling that is set.
func boundedTokenLimit(values []json.RawMessage, limit int) (value int, rewrite bool) {
	set := false
	for _, raw := range values {
		raw = bytes.TrimSpace(raw)
		if core.IsJSONNull(raw) {
			rewrite = true
			continue
		}
		set = true
		n, err := strconv.Atoi(string(raw))
		if err != nil || n < 1 || n > limit {
			rewrite = true
			continue
		}
		if value == 0 || n < value {
			value = n
		}
	}
	if set && value == 0 {
		value = limit
	}
	return value, rewrite
}
