package server

import (
	"bytes"
	"context"
	"errors"
	"strconv"
	"strings"

	"github.com/goccy/go-json"
	"github.com/tidwall/gjson"

	"github.com/enterpilot/gomodel/internal/anthropicapi"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers/anthropic"
	"github.com/enterpilot/gomodel/internal/requestparams"
)

// nativeMessagesCeilingOptions derives NativeCeilingOptions from the resolved
// model's runtime traits (with fallback to model-name classification).
func nativeMessagesCeilingOptions(ctx context.Context, workflow *core.Workflow, ceilings requestparams.Ceilings) anthropicapi.NativeCeilingOptions {
	opts := anthropicapi.NativeCeilingOptions{
		CapDefault: ceilings.CapDefaultReasoningEffort,
	}
	if workflow == nil || workflow.Resolution == nil {
		return opts
	}
	model := workflow.Resolution.ResolvedSelector.Model
	traits := core.ResolveModelTraits(ctx, anthropicProviderType, model)
	opts.AlwaysThinks = anthropic.AlwaysThinksWithContext(ctx, model)
	opts.DefaultThinks = traits.ThinkingMode == core.ThinkingDefaultOn || traits.ThinkingMode == core.ThinkingAlwaysOn
	opts.UseBudgetStyle = traits.ThinkingStyle == core.ThinkingStyleBudget
	opts.DefaultEffort = core.EffortLevelForRank(traits.DefaultEffortRank)
	if traits.AcceptedEfforts != 0 {
		opts.MinPositiveEffort = traits.AcceptedEfforts.LowestPositive()
	}
	return opts
}

// nativeMessagesCeilings returns ceilings as a native body for the model
// workflow resolved to can carry them: an effort ceiling the model rejects as
// a level ("xhigh" on Claude Opus 4.6 and Sonnet 4.6) is the next level down
// it takes, as the anthropic provider sends it on the translated pipeline.
func nativeMessagesCeilings(ctx context.Context, workflow *core.Workflow, ceilings requestparams.Ceilings) requestparams.Ceilings {
	if workflow != nil && workflow.Resolution != nil {
		ceilings.ReasoningEffort = anthropic.SupportedEffortWithContext(ctx, workflow.Resolution.ResolvedSelector.Model, ceilings.ReasoningEffort)
	}
	return ceilings
}

// messagesExceedCeilingsForModel reports whether a Messages request forwarded
// as it was sent would be above the ceilings.
func messagesExceedCeilingsForModel(req *anthropicapi.MessagesRequest, ceilings requestparams.Ceilings, opts anthropicapi.NativeCeilingOptions) bool {
	_, exceeds := anthropicapi.WithinCeilingsForModel(req, ceilings.ReasoningEffort, ceilings.OutputTokens, opts)
	return exceeds
}

// messagesBodyWithinCeilingsForModel returns a native Messages body its caller's
// ceilings hold for, whichever decoder reads it. The body first gets a single
// member for each limit (see withSingleLimits); then max_tokens, the thinking
// config and output_config.effort are lowered where they stand, and so is
// every effort a message sets for the turns after it (see
// withMessageEffortsWithin). A body under no ceiling, or one within them that
// spells each limit once, is returned as it is. Lowering a value keeps every other byte; folding a repeated or
// re-cased member keeps every other member's bytes but rewrites the object,
// without the whitespace between its members. req is the body as decoded and
// opts carries the model's thinking contract. A body the edits
// cannot bring within the ceilings is refused, never forwarded above them.
func messagesBodyWithinCeilingsForModel(body []byte, req *anthropicapi.MessagesRequest, ceilings requestparams.Ceilings, opts anthropicapi.NativeCeilingOptions) ([]byte, error) {
	if ceilings.IsZero() {
		return body, nil
	}
	body, err := lowerMessagesBody(body, req, ceilings, opts)
	if err != nil {
		return nil, core.NewInvalidRequestError("the request exceeds the limits of its user path and could not be lowered to them", err)
	}
	return body, nil
}

// lowerMessagesBody folds and lowers body, then reads the result back the
// way the gateway decodes it: an edit that did not take fails here.
func lowerMessagesBody(body []byte, req *anthropicapi.MessagesRequest, ceilings requestparams.Ceilings, opts anthropicapi.NativeCeilingOptions) ([]byte, error) {
	body, folded := withSingleLimits(body)
	if folded {
		var err error
		if req, err = anthropicapi.DecodeMessagesRequest(body); err != nil {
			return nil, err
		}
	}
	body, efforts := withMessageEffortsWithin(body, ceilings.ReasoningEffort)
	lowered, exceeds := anthropicapi.WithinCeilingsForModel(req, ceilings.ReasoningEffort, ceilings.OutputTokens, opts)
	if !exceeds && !efforts {
		return body, nil
	}
	if exceeds {
		var err error
		if body, err = writeMessagesLimits(body, req, lowered); err != nil {
			return nil, err
		}
	}
	sent, err := anthropicapi.DecodeMessagesRequest(body)
	if err != nil {
		return nil, err
	}
	_, folded = withSingleLimits(body)
	_, efforts = withMessageEffortsWithin(body, ceilings.ReasoningEffort)
	if folded || efforts || messagesExceedCeilingsForModel(sent, ceilings, opts) {
		return nil, errors.New("the lowered body is still above the ceilings")
	}
	return body, nil
}

// withMessageEffortsWithin returns body with every per-message effort above
// ceiling lowered to it, and whether that changed body. Anthropic lets a
// "system" entry of messages set the effort of the turns after it
// (output_config.effort, behind a beta header the gateway forwards), so the
// top-level effort is not the only one a body carries. The gateway does not
// decode these, so each is lowered where it stands, in every occurrence of a
// repeated member and in any letter case: whichever one a decoder keeps is
// within the ceiling. An effort that is not a string is left for Anthropic
// to refuse.
func withMessageEffortsWithin(body []byte, ceiling string) ([]byte, bool) {
	root := gjson.ParseBytes(body)
	if strings.TrimSpace(ceiling) == "" || !root.IsObject() {
		return body, false
	}
	// Parse drops leading whitespace from Raw without counting it in Index.
	root.Index = len(body) - len(bytes.TrimLeft(body, " \t\r\n"))
	var out []byte
	at := 0
	eachMember(root, "messages", func(messages gjson.Result) {
		if !messages.IsArray() {
			return
		}
		messages.ForEach(func(_, message gjson.Result) bool {
			eachMember(message, "output_config", func(config gjson.Result) {
				eachMember(config, "effort", func(effort gjson.Result) {
					within := anthropicapi.EffortWithinCeiling(effort.String(), ceiling)
					if effort.Type != gjson.String || within == effort.String() {
						return
					}
					out = append(append(out, body[at:effort.Index]...), strconv.Quote(within)...)
					at = effort.Index + len(effort.Raw)
				})
			})
			return true
		})
	})
	if at == 0 {
		return body, false
	}
	return append(out, body[at:]...), true
}

// eachMember calls visit with the value of every member of object named
// name, in any letter case, in document order.
func eachMember(object gjson.Result, name string, visit func(value gjson.Result)) {
	if !object.IsObject() {
		return
	}
	object.ForEach(func(key, value gjson.Result) bool {
		if strings.EqualFold(key.String(), name) {
			visit(value)
		}
		return true
	})
}

// writeMessagesLimits writes the members in which lowered differs from req
// into body, which spells each of them once at most.
func writeMessagesLimits(body []byte, req, lowered *anthropicapi.MessagesRequest) ([]byte, error) {
	var err error
	if lowered.MaxTokens != req.MaxTokens {
		if body, err = replaceTopLevelMember(body, "max_tokens", []byte(strconv.Itoa(lowered.MaxTokens))); err != nil {
			return nil, err
		}
	}
	if thinking := lowered.Thinking; thinking != req.Thinking {
		// Lowering leaves thinking on with a smaller budget, or replaces it:
		// by "disabled", or by "adaptive" on a model that cannot stop thinking.
		if thinking.Type == "enabled" {
			if req.Thinking == nil || req.Thinking.Type != "enabled" {
				body, err = spliceTopLevelMember(body, "thinking", []byte(`{"type":"enabled","budget_tokens":`+strconv.Itoa(thinking.BudgetTokens)+`}`), true)
			} else {
				body, err = setObjectMember(body, "thinking", "budget_tokens", []byte(strconv.Itoa(thinking.BudgetTokens)))
			}
		} else {
			body, err = spliceTopLevelMember(body, "thinking", []byte(`{"type":"`+thinking.Type+`"}`), true)
		}
		if err != nil {
			return nil, err
		}
	}
	if lowered.OutputConfig != req.OutputConfig {
		effort, err := json.Marshal(lowered.OutputConfig.Effort)
		if err != nil {
			return nil, err
		}
		if body, err = setObjectMember(body, "output_config", "effort", effort); err != nil {
			return nil, err
		}
	}
	return body, nil
}

// setObjectMember returns body with member of its top-level key object set
// to value, keeping the object's other members. The object is added when
// body has none.
func setObjectMember(body []byte, key, member string, value []byte) ([]byte, error) {
	return editTopLevelMember(body, key, true, func(object []byte) ([]byte, error) {
		if trimmed := bytes.TrimSpace(object); len(trimmed) == 0 || trimmed[0] != '{' {
			object = []byte(`{}`)
		}
		return spliceTopLevelMember(object, member, value, true)
	})
}

// withSingleLimits returns a Messages body in which each member a ceiling
// bounds stands once, under the name Anthropic reads, and whether that
// changed it. A body may repeat a member or spell it in another letter case
// (MAX_TOKENS): the gateway's decoder reads the last of them, in any case,
// while an upstream may read the first, or only the exact name, so a limit
// checked in one could be forwarded in the other. One member is left for
// both to read: the lowest max_tokens, so a limit the client sent is never
// raised, and the last thinking and output_config, with the last type,
// budget_tokens and effort inside them.
func withSingleLimits(body []byte) ([]byte, bool) {
	body, folded := withSingleMember(body, "max_tokens", lowestTokenLimit)
	for _, control := range []struct {
		key     string
		members []string
	}{
		{"thinking", []string{"type", "budget_tokens"}},
		{"output_config", []string{"effort"}},
	} {
		var changed bool
		body, changed = withSingleMember(body, control.key, func(values []string) string {
			object := []byte(lastValue(values))
			for _, member := range control.members {
				object, _ = withSingleMember(object, member, lastValue)
			}
			return string(object)
		})
		folded = folded || changed
	}
	return body, folded
}

// withSingleMember returns object with the members that spell key, in any
// letter case and every occurrence, folded into one member named key where
// the last of them stood. pick chooses its value from theirs, in document
// order. object is returned as it is, with false, when key already stands
// once at most, under its own name and with the value pick chooses.
func withSingleMember(object []byte, key string, pick func(values []string) string) ([]byte, bool) {
	root := gjson.ParseBytes(object)
	if !root.IsObject() {
		return object, false
	}
	var values []string
	named := true
	root.ForEach(func(name, value gjson.Result) bool {
		if strings.EqualFold(name.String(), key) {
			values = append(values, value.Raw)
			named = named && name.String() == key
		}
		return true
	})
	if len(values) == 0 {
		return object, false
	}
	picked := pick(values)
	if len(values) == 1 && named && picked == values[0] {
		return object, false
	}
	buf := bytes.NewBuffer(make([]byte, 0, len(object)))
	buf.WriteByte('{')
	left := len(values)
	root.ForEach(func(name, value gjson.Result) bool {
		member, raw := name.Raw, value.Raw
		if strings.EqualFold(name.String(), key) {
			if left--; left > 0 {
				return true
			}
			member, raw = strconv.Quote(key), picked
		}
		if buf.Len() > 1 {
			buf.WriteByte(',')
		}
		buf.WriteString(member)
		buf.WriteByte(':')
		buf.WriteString(raw)
		return true
	})
	buf.WriteByte('}')
	return buf.Bytes(), true
}

// lowestTokenLimit returns the lowest of values that is a whole number of at
// least 1, or the last of them when none is: Anthropic takes nothing else
// for a limit.
func lowestTokenLimit(values []string) string {
	lowest, limit := lastValue(values), 0
	for _, value := range values {
		if n, err := strconv.Atoi(value); err == nil && n >= 1 && (limit == 0 || n < limit) {
			lowest, limit = value, n
		}
	}
	return lowest
}

func lastValue(values []string) string {
	return values[len(values)-1]
}
