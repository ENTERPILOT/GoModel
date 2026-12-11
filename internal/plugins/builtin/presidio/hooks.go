package presidio

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/enterpilot/gomodel/pluginapi"
)

// Decision codes recorded in the request log.
const (
	// Code marks a detection when the action is block, respond, or warn.
	Code = "presidio_pii"
	// CodeBlocked marks a detection of a block_entities type.
	CodeBlocked = "presidio_blocked_entity"
	// CodeScopeMismatch marks a request whose allocating presidio instances
	// disagree on id_salt or id_salt_scope: a configuration error, refused
	// whatever fail_mode says.
	CodeScopeMismatch = "presidio_scope_mismatch"
	// CodeUnmapped marks a placeholder the restore could not resolve when
	// unmapped is warn or block.
	CodeUnmapped = "presidio_unmapped"
)

// mappingKey is the Exchange.Values key of the request's placeholder table.
// It is shared by every presidio instance of the request, so one instance
// can anonymize in the prompt phase and another restore in the response
// phase.
const mappingKey = Name + ":mapping"

const maxConcurrentAnalyses = 8

// unit identifies the message or choice a piece of content belongs to.
type unit struct {
	message string
	choice  int
}

// job is one piece of content to analyze: a text or reasoning part (one
// input) or a tool call's arguments (one input per string value). apply
// writes the outputs back.
type job struct {
	unit    unit
	inputs  []string
	spans   [][]span
	outputs []string
	// grant makes the placeholders allocated for the job's values
	// restorable (prompt phase).
	grant grant
	// restoreOnly skips analysis: the job only gets values back (response
	// reasoning).
	restoreOnly bool
	// keep leaves the job's placeholders in place when the pass restores (a
	// tool restore_tools does not select).
	keep  bool
	apply func(outputs []string) error
}

// report accumulates what a phase found.
type report struct {
	mu           sync.Mutex
	entities     map[string]int
	units        map[unit]bool
	blocked      string
	replacements int
	restored     int
	// left counts the placeholders a restore left in the response: such a
	// reply must not be stored in the response cache, where another
	// client's request could replay it.
	left int
	// unmapped counts the placeholders the restore left in the response,
	// and unmappedUnits the messages and choices they are in.
	unmapped      int
	unmappedUnits map[unit]bool
	unmappedBlock bool
}

func newReport() *report {
	return &report{entities: map[string]int{}, units: map[unit]bool{}, unmappedUnits: map[unit]bool{}}
}

// recordUnmapped notes n placeholders the restore left in unit u.
func (r *report) recordUnmapped(u unit, n int, block bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.unmapped += n
	r.unmappedUnits[u] = true
	r.unmappedBlock = r.unmappedBlock || block
}

func (r *report) found() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.entities) > 0
}

func (r *report) detail() map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	d := map[string]any{}
	if len(r.entities) > 0 {
		entities := make(map[string]int, len(r.entities))
		maps.Copy(entities, r.entities)
		d["entities"] = entities
		d["messages"] = len(r.units)
	}
	if r.blocked != "" {
		d["blocked_entity"] = r.blocked
	}
	if r.replacements > 0 {
		d["replacements"] = r.replacements
	}
	if r.restored > 0 {
		d["restored"] = r.restored
	}
	if r.unmapped > 0 {
		d["unmapped"] = r.unmapped
		if len(r.entities) == 0 {
			d["messages"] = len(r.unmappedUnits)
		}
	}
	return d
}

// pass is what one phase does with the content it analyzes.
type pass struct {
	// prompt marks the prompt phase: placeholders allocated there for the
	// content of restore_roles are restorable when restore is on. Values
	// of other roles (system and developer by default) are anonymized but
	// never restored, so a model that repeats their placeholder cannot
	// disclose them.
	prompt  bool
	restore bool // put restorable placeholders back
	json    bool // the text is raw JSON: streamed tool-call arguments
	// window marks a streamed tool-call argument window: raw JSON in
	// which a key and a value look the same, so replace stays off there.
	window    bool
	requestID string
}

// EditsContent reports whether this instance rewrites the text it analyzes.
// An instance that only blocks, answers, or flags detections leaves the
// request as it is - unless it restores placeholders, which edits again.
func (p *Plugin) EditsContent() bool {
	return p.action == ActionAnonymize || p.restore
}

// OnPrompt analyzes the text of the prompt messages of the configured
// roles, tool-result text, tool-call arguments, and the reasoning of
// replayed assistant turns included. Reasoning comes last, so the numbering
// of the other content does not depend on it.
func (p *Plugin) OnPrompt(ctx context.Context, x *pluginapi.Exchange) (pluginapi.Decision, error) {
	if x == nil || x.Prompt == nil {
		return pluginapi.Allow(), nil
	}
	m, err := p.mapping(x)
	if isScopeMismatch(err) {
		return p.scopeBlock(err), nil
	}
	if err != nil {
		return pluginapi.Decision{}, err
	}
	var jobs []job
	for _, t := range x.Prompt.TextTargets() {
		if p.roles[t.Role] {
			jobs = append(jobs, textJob(t, p.grant(t.Role), x.Prompt.SetTargetText))
		} else {
			// Not analyzed, but the model reads it: its placeholder-shaped
			// text must not collide with a new placeholder either.
			m.reserve(t.Text)
		}
	}
	for _, ref := range x.Prompt.ToolCalls() {
		// Reserved whether or not the arguments are analyzed: analysis reads
		// neither object keys nor scalar arguments.
		reserveArgs(m, ref.Call.Arguments)
		if !p.roles[pluginapi.RoleAssistant] {
			continue
		}
		msgID, callID := ref.MessageID, ref.Call.ID
		if j, ok := argsJob(unit{message: msgID}, ref.Call.Arguments, p.grant(pluginapi.RoleAssistant), func(args json.RawMessage) error {
			return x.Prompt.SetToolArguments(msgID, callID, args)
		}); ok {
			jobs = append(jobs, j)
		}
	}
	// A client that shows restored reasoning sends it back in clear on the
	// next turn (DeepSeek requires it with tool calls).
	for _, t := range x.Prompt.ReasoningTargets() {
		if p.roles[t.Role] {
			jobs = append(jobs, textJob(t, p.grant(t.Role), x.Prompt.SetTargetText))
		} else {
			m.reserve(t.Text)
		}
	}
	rep := newReport()
	if err := p.run(ctx, jobs, m, rep, pass{prompt: true, requestID: x.Meta.RequestID}); err != nil {
		return pluginapi.Decision{}, err
	}
	d := p.decide(rep)
	if !d.Blocks() && m.hasRestorable() {
		d.NoStore = true
	}
	return d, nil
}

// OnResponse analyzes the assistant text and tool-call arguments of every
// choice and puts restorable values back, in reasoning too unless the
// client replays it as it is (see restoresReasoning). Reasoning is not
// analyzed: it only gets values back.
func (p *Plugin) OnResponse(ctx context.Context, x *pluginapi.Exchange) (pluginapi.Decision, error) {
	if x == nil || x.Response == nil {
		return pluginapi.Allow(), nil
	}
	m, err := p.mapping(x)
	if isScopeMismatch(err) {
		return p.scopeBlock(err), nil
	}
	if err != nil {
		return pluginapi.Decision{}, err
	}
	rep := newReport()
	var jobs []job
	for _, t := range x.Response.TextTargets() {
		jobs = append(jobs, textJob(t, grant{}, x.Response.SetTargetText))
	}
	for i, choice := range x.Response.Choices {
		for _, part := range choice.Message.Parts {
			if part.Kind != pluginapi.PartToolCall || part.ToolCall == nil {
				continue
			}
			callID := part.ToolCall.ID
			reserveArgs(m, part.ToolCall.Arguments)
			// Keys are neither analyzed nor rewritten, so a placeholder in
			// one stays whatever unmapped says: the reply is kept out of
			// the cache for it, and for a tool whose values are restored
			// it is counted like one in a value the restore leaves.
			keep := !p.restoresTool(part.ToolCall.Name)
			for _, key := range argKeys(part.ToolCall.Arguments) {
				if n := m.format.countIn(key, false); n > 0 {
					rep.mu.Lock()
					rep.left += n
					rep.mu.Unlock()
					if !keep && p.unmapped != UnmappedAllow {
						rep.recordUnmapped(unit{choice: i}, n, p.unmapped == UnmappedBlock)
					}
				}
			}
			if j, ok := argsJob(unit{choice: i}, part.ToolCall.Arguments, grant{}, func(args json.RawMessage) error {
				return x.Response.SetToolArguments(i, callID, args)
			}); ok {
				j.keep = keep
				jobs = append(jobs, j)
			} else if _, _, ok := argStrings(part.ToolCall.Arguments); !ok {
				// Not decodable as an object or array — a string the host
				// wrapped around bare text, or raw bytes: counted as the
				// text it is, and never rewritten. An object without string
				// values is decodable: its keys were counted above.
				if n := m.format.countIn(string(part.ToolCall.Arguments), true); n > 0 {
					rep.mu.Lock()
					rep.left += n
					rep.mu.Unlock()
					if !keep && p.unmapped != UnmappedAllow {
						rep.recordUnmapped(unit{choice: i}, n, p.unmapped == UnmappedBlock)
					}
				}
			}
		}
	}
	var kept []pluginapi.TextTarget
	if restoresReasoning(x) {
		for _, t := range x.Response.ReasoningTargets() {
			j := textJob(t, grant{}, x.Response.SetTargetText)
			j.restoreOnly = true
			jobs = append(jobs, j)
		}
	} else {
		// A Responses client replays reasoning as it is, so its
		// placeholders stay; they are counted, so the reply stays out of
		// the response cache like any other that keeps one.
		kept = x.Response.ReasoningTargets()
	}
	// Per choice and concatenated: a placeholder may be split across two
	// reasoning parts of one choice.
	byChoice := map[int]string{}
	for _, t := range kept {
		byChoice[t.Choice] += t.Text
	}
	for _, text := range byChoice {
		rep.mu.Lock()
		rep.left += m.format.countIn(text, false)
		rep.mu.Unlock()
	}
	if err := p.run(ctx, jobs, m, rep, pass{restore: p.restore, requestID: x.Meta.RequestID}); err != nil {
		return pluginapi.Decision{}, err
	}
	// After the parts were rewritten: a placeholder split across two text
	// parts of one choice is whole in the choice and in no part — what
	// the choice holds beyond its parts was counted nowhere.
	for i := range x.Response.Choices {
		whole := m.format.countIn(x.Response.Text(i), false)
		sum := 0
		for _, part := range x.Response.Choices[i].Message.Parts {
			if part.Kind == pluginapi.PartText {
				sum += m.format.countIn(part.Text, false)
			}
		}
		if extra := whole - sum; extra > 0 {
			rep.mu.Lock()
			rep.left += extra
			rep.mu.Unlock()
			if p.unmapped != UnmappedAllow {
				rep.recordUnmapped(unit{choice: i}, extra, p.unmapped == UnmappedBlock)
			}
		}
	}
	return p.decide(rep), nil
}

// grant returns how values of a prompt role become restorable: not at all
// unless this instance restores, and only for its restore_roles when it sets
// them. Without restore_roles here the restoring instance decides.
func (p *Plugin) grant(role pluginapi.Role) grant {
	if !p.restore || (p.restoreRolesSet && !p.restoreRoles[role]) {
		return grant{}
	}
	return grant{role: role, chosen: p.restoreRolesSet}
}

// roleFilter is this instance's restore_roles as a restoring instance.
func (p *Plugin) roleFilter() roleFilter {
	return roleFilter{roles: p.restoreRoles, set: p.restoreRolesSet}
}

// operationResponses is the [pluginapi.Meta] Operation of /v1/responses.
const operationResponses = "responses"

// errScopeMismatch is the one configuration error a request can meet at
// runtime; it is answered with a block, never with an error that fail_mode
// could turn into a pass.
var errScopeMismatch = errors.New("id_salt_scope or id_salt differs between the presidio instances of one request")

// scopeBlock is the decision for errScopeMismatch: a block on every phase
// and whatever fail_mode or action the instance has, because an instance
// that did not run would let its entities through unanonymized. The
// status is the instance's block_status, as for any other block.
func (p *Plugin) scopeBlock(err error) pluginapi.Decision {
	return pluginapi.Block(p.enforcement.BlockStatus, CodeScopeMismatch, err.Error())
}

func isScopeMismatch(err error) bool { return errors.Is(err, errScopeMismatch) }

// restoresReasoning reports whether response reasoning gets values back. A
// Responses client replays reasoning items (summaries included) as they
// are, and the prompt phase cannot anonymize them, so restored values would
// reach the provider on the next turn: they keep the placeholders. Chat
// reasoning a client sends back is anonymized again.
func restoresReasoning(x *pluginapi.Exchange) bool {
	return x.Meta.Operation != operationResponses
}

func textJob(t pluginapi.TextTarget, g grant, set func(pluginapi.TextTarget, string) error) job {
	return job{
		unit:   unit{message: t.MessageID, choice: t.Choice},
		inputs: []string{t.Text},
		grant:  g,
		apply:  func(out []string) error { return set(t, out[0]) },
	}
}

func argsJob(u unit, args json.RawMessage, g grant, set func(json.RawMessage) error) (job, bool) {
	tree, inputs, ok := argStrings(args)
	if !ok || len(inputs) == 0 {
		return job{}, false
	}
	return job{
		unit:   u,
		inputs: inputs,
		grant:  g,
		apply: func(out []string) error {
			encoded, err := withArgStrings(tree, out)
			if err != nil {
				return err
			}
			return set(encoded)
		},
	}, true
}

// run analyzes every input (at most 8 analyzer calls in flight), then
// rewrites them in document order and writes the results back when the
// action edits or values are restored. Placeholder-shaped text already in
// any input is reserved before the first placeholder is allocated. Nothing is
// recorded or written, and no placeholder allocated, until every analyzer
// call has succeeded: a failed call fails the phase, so fail_mode decides.
func (p *Plugin) run(ctx context.Context, jobs []job, m *mapping, rep *report, ps pass) error {
	if len(jobs) == 0 {
		return nil
	}
	if err := p.analyzeAll(ctx, jobs, ps.requestID); err != nil {
		return err
	}
	for i := range jobs {
		for _, text := range jobs[i].inputs {
			m.reserve(text)
		}
	}
	for i := range jobs {
		j := &jobs[i]
		j.outputs = make([]string, len(j.inputs))
		for k, text := range j.inputs {
			j.outputs[k] = p.rewriteOne(text, j.spans[k], j.unit, j.grant, ps.restore && !j.keep, m, rep, ps)
		}
	}
	if rep.blocked != "" || rep.unmappedBlock || (p.action != ActionAnonymize && !ps.restore) {
		return nil
	}
	for i := range jobs {
		j := &jobs[i]
		if slices.Equal(j.inputs, j.outputs) {
			continue
		}
		if err := j.apply(j.outputs); err != nil {
			return err
		}
	}
	return nil
}

// analyzeAll fills j.spans for every job concurrently.
func (p *Plugin) analyzeAll(ctx context.Context, jobs []job, requestID string) error {
	errs := make([]error, len(jobs))
	sem := make(chan struct{}, maxConcurrentAnalyses)
	var wg sync.WaitGroup
	for i := range jobs {
		wg.Add(1)
		go func(j *job, i int) {
			defer wg.Done()
			j.spans = make([][]span, len(j.inputs))
			if j.restoreOnly {
				return
			}
			for k, text := range j.inputs {
				select {
				case sem <- struct{}{}:
				case <-ctx.Done():
					errs[i] = ctx.Err()
					return
				}
				spans, err := p.analyze(ctx, text, 0, requestID)
				<-sem
				if err != nil {
					errs[i] = err
					return
				}
				j.spans[k] = spans
			}
		}(&jobs[i], i)
	}
	wg.Wait()
	return errors.Join(errs...)
}

// analyze returns the entities of text as byte spans, leaving out those
// ending within the first skip bytes (seen in an earlier stream event).
// Blank text is not sent: the analyzer rejects it.
func (p *Plugin) analyze(ctx context.Context, text string, skip int, requestID string) ([]span, error) {
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}
	results, err := p.client.analyze(ctx, text, requestID)
	if err != nil {
		return nil, err
	}
	var spans []span
	for _, s := range byteSpans(text, results) {
		if s.end > skip {
			spans = append(spans, s)
		}
	}
	return spans, nil
}

// rewriteOne records the spans of one string and returns it rewritten:
// anonymized when the action is anonymize, then with restorable values put
// back when restore is set. g applies in the prompt phase only.
func (p *Plugin) rewriteOne(text string, spans []span, u unit, g grant, restore bool, m *mapping, rep *report, ps pass) string {
	out := text
	if len(spans) > 0 {
		rep.record(u, spans, p.blockEntities)
		if p.action == ActionAnonymize {
			out = rewrite(text, spans, func(s span, value string) string {
				if p.operator == OperatorReplace {
					if !ps.prompt {
						g = grant{}
					}
					return m.placeholder(s.entity, value, g)
				}
				return staticReplacement(p.operator, value)
			})
			rep.add(len(spans), 0)
		}
	}
	if restore {
		var n int
		if ps.json {
			out, n = m.restoreJSON(out, p.roleFilter())
		} else {
			out, n = m.restore(out, p.roleFilter())
		}
		rep.add(0, n)
		if !ps.prompt {
			out = p.decideUnmapped(out, ps.json, u, m, rep, ps)
		}
	}
	if !ps.prompt {
		// Counted whether or not a restore ran: a reply that keeps a
		// placeholder (a fresh one from anonymize, one in a tool that
		// keeps them, one the restore could not resolve) must not be
		// cached under any scope.
		rep.mu.Lock()
		rep.left += m.format.countIn(out, ps.json)
		rep.mu.Unlock()
	}
	return out
}

// decideUnmapped applies the unmapped setting to the placeholders the
// restore left in the response text — one the model made up, one whose
// value the request never mapped, or one this phase allocated without a
// grant. Only the response decides: in the prompt a placeholder is text
// like any other, and a tool that keeps its placeholders keeps them.
func (p *Plugin) decideUnmapped(out string, raw bool, u unit, m *mapping, rep *report, ps pass) string {
	if p.unmapped == UnmappedAllow {
		return out
	}
	n := m.format.countIn(out, raw)
	if n == 0 {
		return out
	}
	rep.recordUnmapped(u, n, p.unmapped == UnmappedBlock)
	if p.unmapped == UnmappedReplace && !ps.window {
		return m.format.replaceAll(out, p.unmappedText, raw)
	}
	return out
}

func (r *report) record(u unit, spans []span, blocking map[string]bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.units[u] = true
	for _, s := range spans {
		r.entities[s.entity]++
		if blocking[s.entity] && r.blocked == "" {
			r.blocked = s.entity
		}
	}
}

func (r *report) add(replacements, restored int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.replacements += replacements
	r.restored += restored
}

// mapping returns the request's placeholder table, creating it on first
// use. The first instance that allocates placeholders ({id} with operator
// replace) claims the table's key: its salt is what the IDs of the request
// are keyed with. A later allocating instance with a different key is a
// configuration error: the two promise different clients different IDs. A
// checking or restoring instance inherits the table as it is. Without a
// Values bag (a host that runs hooks bare) a throwaway table is used.
func (p *Plugin) mapping(x *pluginapi.Exchange) (*mapping, error) {
	if x.Values == nil {
		return newMapping(p.placeholders, p.idSaltFor(x.Meta.UserPath)), nil
	}
	if v, ok := x.Values.Get(mappingKey); ok {
		if m, ok := v.(*mapping); ok {
			if !p.allocates() {
				return m, nil
			}
			salt := p.idSaltFor(x.Meta.UserPath)
			if m.salt == nil {
				m.salt = salt // an unclaimed table: this instance's key
				return m, nil
			}
			if !bytes.Equal(m.salt, salt) {
				return nil, fmt.Errorf("%s: %w: the placeholder table is keyed by another instance, so its IDs would not keep this instance's clients apart", Name, errScopeMismatch)
			}
			return m, nil
		}
	}
	salt := []byte(nil)
	if p.allocates() {
		salt = p.idSaltFor(x.Meta.UserPath)
	}
	m := newMapping(p.placeholders, salt)
	x.Values.Set(mappingKey, m)
	return m, nil
}

// allocates reports whether this instance writes {id} placeholders into the
// content: only then does the table's key decide whose IDs they are.
func (p *Plugin) allocates() bool {
	return p.placeholders.hashed && p.action == ActionAnonymize && p.operator == OperatorReplace
}

// decide turns the findings into the configured decision. A response
// with restored values is kept out of the response cache.
func (p *Plugin) decide(rep *report) pluginapi.Decision {
	detail := rep.detail()
	var d pluginapi.Decision
	switch {
	case rep.unmappedBlock:
		// Before a blocking entity, and not Enforcement.Reject: that
		// honors an action of respond and would turn the refusal into a
		// successful reply, placeholder included or not.
		d = pluginapi.Block(p.enforcement.BlockStatus, CodeUnmapped, p.enforcement.Message)
		d.Detail = detail
	case rep.blocked != "":
		d = p.enforcement.Reject(CodeBlocked, detail)
	case rep.found() && p.action != ActionAnonymize:
		d = p.enforcement.Enforce(Code, detail)
	case rep.unmapped > 0 && p.unmapped == UnmappedWarn:
		d = pluginapi.Warn(CodeUnmapped, p.enforcement.Message, detail)
	case len(detail) == 0 && rep.left == 0:
		return pluginapi.Allow()
	default:
		d = pluginapi.Decision{Action: pluginapi.ActionAllow, Detail: detail}
	}
	d.NoStore = rep.restored > 0 || rep.left > 0
	return d
}
