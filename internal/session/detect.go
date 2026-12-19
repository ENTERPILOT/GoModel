package session

import (
	"context"
	"crypto/sha256"
	"net/http"
	"encoding/hex"
	"strings"
	"unsafe"

	"github.com/goccy/go-json"
	"github.com/tidwall/gjson"

	"github.com/enterpilot/gomodel/internal/core"
)

// Detector resolves the session id for a request. Explicit header rules win
// over body rules, which win over content-based auto-detection.
type Detector struct {
	headerRules []Rule
	bodyRules   []bodyRule
	autoDetect  bool
	// fields lists the top-level body members detection reads: the content
	// anchor members at their fixed indexes, then each body rule's first path
	// component. One walk over the body collects all of them.
	fields []string
	tools  *segmentCache
}

// NewDetector builds a Detector from an ordered rule list. Rules keep their
// relative order within each source; header rules are always evaluated first.
func NewDetector(rules []Rule, autoDetect bool) *Detector {
	d := &Detector{
		autoDetect: autoDetect,
		fields:     append([]string(nil), contentFields...),
		tools:      newSegmentCache(toolsCacheEntries, toolsCacheBytes),
	}
	for _, rule := range rules {
		switch rule.Source {
		case SourceHeader:
			if rule.Header != "" {
				d.headerRules = append(d.headerRules, rule)
			}
		case SourceBody:
			if rule.BodyPath != "" {
				d.bodyRules = append(d.bodyRules, d.compileBodyRule(rule))
			}
		}
	}
	return d
}

// PreviousSession returns the session of the stored response a Responses
// request continues, or "" when the caller may not inherit one.
type PreviousSession func(ctx context.Context, previousResponseID string) string

// Detect returns the stable session id for the captured request, or "" when
// the request carries no session signal. Explicit client-provided ids are
// scoped by user path so no caller-controlled value can collide across
// tenants.
func (d *Detector) Detect(snapshot *core.RequestSnapshot, userPath string) string {
	return d.DetectChained(context.Background(), snapshot, userPath, nil)
}

// DetectChained is Detect for a caller that can resolve previous_response_id.
// A Responses follow-up resends only its new input, so nothing in it is
// stable across turns: without an explicit signal it takes the session of the
// response it continues, and falls back to content detection when previous
// knows none.
func (d *Detector) DetectChained(ctx context.Context, snapshot *core.RequestSnapshot, userPath string, previous PreviousSession) string {
	if d == nil || snapshot == nil {
		return ""
	}
	if id := d.detectFromHeaders(ctx, snapshot); id != "" {
		return scopeSessionID(id, userPath)
	}
	body := snapshot.CapturedBodyView()
	if snapshot.BodyNotCaptured || len(body) == 0 || !gjson.ValidBytes(body) {
		return ""
	}
	if len(d.bodyRules) == 0 && !d.autoDetect && previous == nil {
		return ""
	}
	// The body is viewed as a string without copying, so every gjson result
	// below aliases the snapshot's buffer. Nothing derived from it may outlive
	// this call uncopied: rule matches are cloned before they are returned and
	// content segments are re-encoded into fresh buffers.
	raw := unsafe.String(unsafe.SliceData(body), len(body))
	var storage [maxBodyFields]bodyMember
	members := storage[:len(d.fields)]
	isObject := d.collectMembers(raw, members)
	if id := d.detectFromBody(raw, members, isObject); id != "" {
		return scopeSessionID(id, userPath)
	}
	if previous != nil && isObject {
		if id := previousSessionID(ctx, snapshot, members, previous); id != "" {
			return id
		}
	}
	if d.autoDetect && isObject {
		return d.contentSessionID(snapshot, members, userPath)
	}
	return ""
}

// detectFromHeaders returns the first usable header-rule id, skipping
// headers an operator marked do-not-pass (the tagging strip set in ctx):
// a value that must never leave the gateway must not re-enter through
// session detection and be forwarded upstream under another name.
func (d *Detector) detectFromHeaders(ctx context.Context, snapshot *core.RequestSnapshot) string {
	headers := snapshot.HeadersView()
	if len(headers) == 0 {
		return ""
	}
	strip := core.TaggingStripHeadersFromContext(ctx)
	for _, rule := range d.headerRules {
		for key, values := range headers {
			if !strings.EqualFold(key, rule.Header) {
				continue
			}
			if _, blocked := strip[http.CanonicalHeaderKey(key)]; blocked {
				continue
			}
			for _, value := range values {
				if id := cleanSessionID(applyTransform(strings.TrimSpace(value), rule.Transform)); id != "" {
					return id
				}
			}
		}
	}
	return ""
}

func (d *Detector) detectFromBody(raw string, members []bodyMember, isObject bool) string {
	for _, rule := range d.bodyRules {
		result := bodyRuleResult(raw, members, isObject, rule)
		if result.Type != gjson.String {
			continue
		}
		if id := cleanSessionID(applyTransform(strings.TrimSpace(result.Str), rule.Transform)); id != "" {
			return strings.Clone(id)
		}
	}
	return ""
}

// previousSessionID asks previous for the session behind a Responses request's
// previous_response_id. The stored id is already scoped, so it is returned as
// is. A repeated field is ambiguous about which response the request
// continues, so it inherits nothing.
func previousSessionID(ctx context.Context, snapshot *core.RequestSnapshot, members []bodyMember, previous PreviousSession) string {
	member := members[fieldPreviousResponse]
	responseID := member.value
	if member.dup || responseID.Type != gjson.String || strings.TrimSpace(responseID.Str) == "" {
		return ""
	}
	if core.DescribeEndpoint(snapshot.Method, snapshot.Path).Operation != core.OperationResponses {
		return ""
	}
	return cleanSessionID(previous(ctx, strings.Clone(strings.TrimSpace(responseID.Str))))
}

// scopeSessionID namespaces every client-provided id by user path. UUID syntax
// does not prove uniqueness because the value is still caller-controlled.
// The id and path are hashed as distinct values — plain concatenation would be
// ambiguous, since both parts are client-influenced.
func scopeSessionID(id, userPath string) string {
	if userPath == "" {
		return id
	}
	sum := sha256.Sum256([]byte(userPath + "\x00" + id))
	return "scoped-" + hex.EncodeToString(sum[:16])
}

// contentAnchor is the stable prefix of a conversation used to derive a
// session id when the client sends no explicit signal: the model, the system
// context, and the leading messages through the first user turn. Follow-up
// requests in the same conversation resend this prefix unchanged, so they
// hash to the same id — including the very first request, which carries no
// later turns yet.
type contentAnchor struct {
	UserPath     string            `json:"user_path,omitempty"`
	Model        json.RawMessage   `json:"model,omitempty"`
	System       json.RawMessage   `json:"system,omitempty"`
	Instructions json.RawMessage   `json:"instructions,omitempty"`
	Opening      []json.RawMessage `json:"opening,omitempty"`
	Tools        json.RawMessage   `json:"tools,omitempty"`
}

// contentSessionID derives a session id from the conversation prefix of chat
// and responses requests (precedent: the xAI provider's generated Grok
// conversation id). Other operations return "".
func (d *Detector) contentSessionID(snapshot *core.RequestSnapshot, members []bodyMember, userPath string) string {
	switch core.DescribeEndpoint(snapshot.Method, snapshot.Path).Operation {
	case core.OperationChatCompletions, core.OperationResponses:
	default:
		return ""
	}
	anchor := contentAnchor{
		UserPath:     userPath,
		Model:        canonicalSegment(members[fieldModel].value),
		System:       canonicalSegment(members[fieldSystem].value),
		Instructions: canonicalSegment(members[fieldInstructions].value),
		Tools:        d.tools.canonical(members[fieldTools].value),
	}
	messages := members[fieldMessages].value
	if !messages.Exists() {
		messages = members[fieldInput].value
	}
	if messages.Type == gjson.String {
		anchor.Opening = []json.RawMessage{canonicalSegment(messages)}
	} else {
		anchor.Opening = openingMessages(messages)
	}
	if len(anchor.Opening) == 0 {
		return ""
	}
	payload, err := json.Marshal(anchor)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(payload)
	const prefix = "auto-"
	var id [len(prefix) + 32]byte
	copy(id[:], prefix)
	hex.Encode(id[len(prefix):], sum[:16])
	return string(id[:])
}

// maxOpeningMessages bounds the anchor when a conversation opens with an
// unusually long non-user preamble.
const maxOpeningMessages = 8

// openingMessages collects the leading messages through the first user turn.
// That prefix is identical on every request of a conversation regardless of
// how many later turns it has accumulated, while two conversations with the
// same system prompt still diverge on their first user message.
func openingMessages(messages gjson.Result) []json.RawMessage {
	var opening []json.RawMessage
	messages.ForEach(func(_, message gjson.Result) bool {
		opening = append(opening, canonicalSegment(message))
		if message.Get("role").Str == "user" || len(opening) >= maxOpeningMessages {
			return false
		}
		return true
	})
	return opening
}
