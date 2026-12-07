package core

import (
	"bytes"

	"github.com/goccy/go-json"
)

// providerMember decodes a request's "provider" member. As a string it is the
// gateway's routing hint. As an object it is an upstream's own parameter:
// OpenRouter reads its provider routing preferences there. The object names no
// gateway provider, so it is kept as an unknown member and forwarded like one.
type providerMember struct {
	name    string
	routing json.RawMessage
}

func (p *providerMember) UnmarshalJSON(data []byte) error {
	// A repeated member replaces the earlier one, whatever its shape.
	*p = providerMember{}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		p.routing = CloneRawJSON(trimmed)
		return nil
	}
	return wrapJSONMemberDecodeError("provider", json.Unmarshal(trimmed, &p.name))
}

// withProviderRouting returns extraFields with the provider routing object
// added, when the request carried one.
func (p providerMember) withProviderRouting(extraFields UnknownJSONFields) (UnknownJSONFields, error) {
	if len(p.routing) == 0 {
		return extraFields, nil
	}
	return MergeUnknownJSONFields(extraFields, map[string]json.RawMessage{"provider": p.routing})
}
