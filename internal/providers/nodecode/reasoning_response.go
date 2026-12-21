package nodecode

import (
	"bufio"
	"bytes"
	"io"

	"github.com/goccy/go-json"

	"github.com/enterpilot/gomodel/internal/core"
)

// Nodecode returns Cyber v1's chain of thought under "reasoning", while
// GoModel's canonical field on /v1/chat/completions is "reasoning_content".
// Renaming rather than duplicating keeps downstream clients consistent without
// doubling reasoning payloads.
const (
	nodecodeReasoningKey = "reasoning"
	canonicalKey         = "reasoning_content"
)

// normalizeChatResponse renames the reasoning member on every choice of a
// buffered chat completion. If "reasoning_content" is already present, only
// the duplicate "reasoning" member is dropped.
func normalizeChatResponse(resp *core.ChatResponse) {
	if resp == nil {
		return
	}
	for i := range resp.Choices {
		fields := resp.Choices[i].Message.ExtraFields
		raw := fields.Lookup(nodecodeReasoningKey)
		if raw == nil {
			continue
		}
		stripped := fields.Without(nodecodeReasoningKey)
		if fields.Lookup(canonicalKey) != nil {
			resp.Choices[i].Message.ExtraFields = stripped
			continue
		}
		merged, err := core.MergeUnknownJSONFields(stripped, map[string]json.RawMessage{
			canonicalKey: raw,
		})
		if err != nil {
			continue
		}
		resp.Choices[i].Message.ExtraFields = merged
	}
}

var (
	sseDataPrefix   = []byte("data:")
	reasoningMarker = []byte(`"reasoning"`)
)

// normalizeChatStream renames the reasoning delta member on a chat completions
// SSE stream. Lines without "reasoning" pass through byte for byte.
func normalizeChatStream(stream io.ReadCloser) io.ReadCloser {
	if stream == nil {
		return nil
	}
	return &reasoningStream{src: bufio.NewReader(stream), closer: stream}
}

type reasoningStream struct {
	src     *bufio.Reader
	closer  io.Closer
	pending bytes.Buffer
	err     error
}

func (s *reasoningStream) Read(p []byte) (int, error) {
	for s.pending.Len() == 0 {
		if s.err != nil {
			return 0, s.err
		}
		line, err := s.src.ReadBytes('\n')
		s.err = err
		if len(line) > 0 {
			s.pending.Write(renameReasoningLine(line))
		}
	}
	return s.pending.Read(p)
}

func (s *reasoningStream) Close() error { return s.closer.Close() }

func renameReasoningLine(line []byte) []byte {
	payload, ok := bytes.CutPrefix(line, sseDataPrefix)
	if !ok || !bytes.Contains(line, reasoningMarker) {
		return line
	}
	payload = bytes.TrimRight(bytes.TrimLeft(payload, " "), "\r\n")
	var chunk map[string]json.RawMessage
	if err := json.Unmarshal(payload, &chunk); err != nil {
		return line
	}
	renamed, err := renameReasoningDeltas(chunk)
	if err != nil || !renamed {
		return line
	}
	encoded, err := json.Marshal(chunk)
	if err != nil {
		return line
	}
	out := make([]byte, 0, len("data: ")+len(encoded)+1)
	out = append(out, "data: "...)
	out = append(out, encoded...)
	return append(out, '\n')
}

func renameReasoningDeltas(chunk map[string]json.RawMessage) (bool, error) {
	var choices []json.RawMessage
	if err := json.Unmarshal(chunk["choices"], &choices); err != nil {
		return false, err
	}
	changed := false
	for i, raw := range choices {
		var choice map[string]json.RawMessage
		if err := json.Unmarshal(raw, &choice); err != nil {
			return false, err
		}
		delta, err := renamedDelta(choice["delta"])
		if err != nil {
			return false, err
		}
		if delta == nil {
			continue
		}
		choice["delta"] = delta
		reencoded, err := json.Marshal(choice)
		if err != nil {
			return false, err
		}
		choices[i] = reencoded
		changed = true
	}
	if !changed {
		return false, nil
	}
	encodedChoices, err := json.Marshal(choices)
	if err != nil {
		return false, err
	}
	chunk["choices"] = encodedChoices
	return true, nil
}

func renamedDelta(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var delta map[string]json.RawMessage
	if err := json.Unmarshal(raw, &delta); err != nil {
		return nil, err
	}
	value, ok := delta[nodecodeReasoningKey]
	if !ok {
		return nil, nil
	}
	if _, exists := delta[canonicalKey]; !exists {
		delta[canonicalKey] = value
	}
	delete(delta, nodecodeReasoningKey)
	return json.Marshal(delta)
}
