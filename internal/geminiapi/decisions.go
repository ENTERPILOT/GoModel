package geminiapi

import (
	"bytes"
	"encoding/base64"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/goccy/go-json"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"

	"github.com/enterpilot/gomodel/internal/core"
)

// Gemini's Decisions API (POST /v1beta/decisions, gemini-decision-1) asks the
// questions TypeSafe's System One asks, under the same names: a map of noul,
// choice, and score questions, answered by a map of calibrated probabilities.
// The two differ in how the evaluated content is sent (Gemini's input of
// typed blocks, System One's state with image assets), in a few criteria
// spellings, and in the usage members. The translators below cover exactly
// those differences, in both directions, and keep everything else as sent.

// decisionKey matches the question keys Gemini accepts.
var decisionKey = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// SystemOneDecision is a System One request translated for Gemini, and what
// translating the answer back needs.
type SystemOneDecision struct {
	// Body is the Gemini Decisions request.
	Body []byte
	// model is echoed in the System One answer; Gemini's answer names none.
	model string
	// renamed maps a question key sent to Gemini back to the System One key
	// it stands for, for keys Gemini would refuse.
	renamed map[string]string
	// asked holds the question keys sent to Gemini, in the caller's order.
	asked []string
}

// DecisionFromSystemOne translates a System One request into a Gemini
// Decisions request. The state becomes the input: a string as is, a list
// with image assets as text and image blocks in order, and any other JSON
// value as its JSON text, which is how Gemini reads structured state. A
// question key Gemini would refuse is replaced and restored in the answer.
func DecisionFromSystemOne(body []byte) (*SystemOneDecision, error) {
	root, err := decisionObject(body)
	if err != nil {
		return nil, err
	}
	input, err := inputFromSystemOne(root.Get("state"), root.Get("assets"))
	if err != nil {
		return nil, err
	}
	questions, asked, renamed, err := questionsFromSystemOne(root.Get("questions"))
	if err != nil {
		return nil, err
	}
	model := root.Get("model")
	var out objectWriter
	out.member("model", model.Raw)
	out.member("input", string(input))
	out.member("questions", string(questions))
	return &SystemOneDecision{Body: out.bytes(), model: model.String(), renamed: renamed, asked: asked}, nil
}

// Answer translates Gemini's answer into a System One answer: the answers
// under the keys the caller sent and in the order asked, which Gemini does
// not keep, the routed model, and System One's usage members.
func (d *SystemOneDecision) Answer(answer []byte) ([]byte, error) {
	root, err := decisionAnswerObject(answer)
	if err != nil {
		return nil, err
	}
	given := root.Get("answers").Map()
	var answers objectWriter
	for _, key := range d.asked {
		value, ok := given[key]
		if !ok {
			continue
		}
		name := key
		if original, renamed := d.renamed[key]; renamed {
			name = original
		}
		answers.member(name, value.Raw)
	}
	usage := root.Get("usage")
	var usageOut objectWriter
	usageOut.member("input_tokens", strconv.FormatInt(usage.Get("total_input_tokens").Int(), 10))
	usageOut.member("output_tokens", strconv.FormatInt(usage.Get("total_output_tokens").Int(), 10))
	var out objectWriter
	out.value("model", d.model)
	out.member("answers", string(answers.bytes()))
	out.member("usage", string(usageOut.bytes()))
	return out.bytes(), nil
}

// inputFromSystemOne builds Gemini's input from a System One state and its
// assets.
func inputFromSystemOne(state, assets gjson.Result) ([]byte, error) {
	if !state.Exists() || state.Type == gjson.Null {
		return nil, core.NewInvalidRequestError("state is required", nil).WithParam("state")
	}
	if state.Type == gjson.String {
		return []byte(state.Raw), nil
	}
	writer := stateWriter{assets: map[string]gjson.Result{}}
	if assets.IsObject() {
		assets.ForEach(func(ref, asset gjson.Result) bool {
			writer.assets[ref.String()] = asset
			return true
		})
	}
	// A record: Gemini reads structured state as JSON text.
	asText := func() ([]byte, error) { return json.Marshal(state.Raw) }
	if len(writer.assets) == 0 {
		return asText()
	}
	if !state.IsArray() {
		if err := writer.write(state); err != nil {
			return nil, err
		}
		if writer.images == 0 {
			return asText()
		}
		return writer.blocks.bytes(), nil
	}
	// A list beside assets is content in order: its strings are paragraphs.
	var failure error
	state.ForEach(func(_, item gjson.Result) bool {
		_, isAsset := writer.assets[item.String()]
		switch {
		case item.Type == gjson.String && !isAsset:
			writer.blocks.addText(item.String(), "\n\n")
		case item.Type == gjson.String:
			failure = writer.write(item)
		default:
			writer.blocks.addText("", "\n\n")
			failure = writer.write(item)
		}
		return failure == nil
	})
	if failure != nil {
		return nil, failure
	}
	if len(writer.blocks.blocks) == 0 && !writer.blocks.open {
		return asText()
	}
	return writer.blocks.bytes(), nil
}

// maxStateImageBytes caps the image data one translated state may carry. A
// System One request holds each image once however often the state refers to
// it, while Gemini's input repeats it at every reference, so a small request
// could otherwise grow without bound. The cap is several times the default
// request body limit.
const maxStateImageBytes = 32 << 20

// stateWriter writes a System One state as Gemini blocks: its JSON text, with
// an image block in place of every string that names an image asset, so the
// model sees each image where the state refers to it.
type stateWriter struct {
	assets map[string]gjson.Result
	blocks blockList
	images int
	// imageBytes is the size of the image blocks written so far.
	imageBytes int
}

func (w *stateWriter) write(value gjson.Result) error {
	switch {
	case value.Type == gjson.String:
		asset, ok := w.assets[value.String()]
		if !ok {
			w.blocks.addText(value.Raw, "")
			return nil
		}
		if w.imageBytes += len(asset.Raw); w.imageBytes > maxStateImageBytes {
			return core.NewInvalidRequestError(fmt.Sprintf(
				"state refers to image assets too often for a Gemini decision model: the images it would send exceed %d MiB",
				maxStateImageBytes>>20), nil).WithParam("state")
		}
		block, err := imageBlockFromAsset(value.String(), asset)
		if err != nil {
			return err
		}
		w.blocks.raw(block)
		w.images++
	case value.IsObject(), value.IsArray():
		opening, closing := "[", "]"
		if value.IsObject() {
			opening, closing = "{", "}"
		}
		w.blocks.addText(opening, "")
		var (
			failure error
			written bool
		)
		value.ForEach(func(key, member gjson.Result) bool {
			if written {
				w.blocks.addText(",", "")
			}
			written = true
			if value.IsObject() {
				w.blocks.addText(key.Raw+":", "")
			}
			failure = w.write(member)
			return failure == nil
		})
		if failure != nil {
			return failure
		}
		w.blocks.addText(closing, "")
	default:
		w.blocks.addText(value.Raw, "")
	}
	return nil
}

// imageBlockFromAsset turns a System One image asset into a Gemini image
// block. Inline assets carry their bytes over; an asset naming a URL becomes
// a uri block, which Gemini fetches itself.
func imageBlockFromAsset(ref string, asset gjson.Result) ([]byte, error) {
	refuse := func(reason string) error {
		return core.NewInvalidRequestError(fmt.Sprintf("assets.%s: %s", ref, reason), nil).WithParam("assets")
	}
	if kind := asset.Get("type").String(); kind != "image" {
		return nil, refuse(fmt.Sprintf("Gemini decision models take image assets through System One, not %q", kind))
	}
	mimeType := imageMIMEType(asset.Get("format").String())
	var block objectWriter
	block.value("type", "image")
	switch data, link := asset.Get("data_base64").String(), asset.Get("url").String(); {
	case data != "":
		if mimeType == "" {
			// TypeSafe reads the type from the bytes; so does the gateway.
			mimeType = sniffedImageType(data)
		}
		if mimeType == "" {
			return nil, refuse("an inline image needs a format, such as png or jpg")
		}
		block.value("data", data)
	case link != "":
		if mimeType == "" {
			// Gemini refuses a link without a type, but reads the image's
			// real type from its bytes whatever the block says.
			mimeType = "image/jpeg"
		}
		block.value("uri", link)
	default:
		return nil, refuse("an image asset needs data_base64 or url")
	}
	block.value("mime_type", mimeType)
	return block.bytes(), nil
}

// sniffedImageType reads an inline image's MIME type from its first bytes;
// "" when they are not an image's.
func sniffedImageType(data string) string {
	// 684 base64 characters hold the 512 bytes the detection reads.
	head := data[:min(len(data), 684)]
	raw, err := base64.StdEncoding.DecodeString(head[:len(head)/4*4])
	if err != nil {
		return ""
	}
	if detected := http.DetectContentType(raw); strings.HasPrefix(detected, "image/") {
		return detected
	}
	return ""
}

// imageMIMEType is the MIME type of a System One image format; "" when the
// format is not stated.
func imageMIMEType(format string) string {
	format = strings.ToLower(strings.TrimSpace(format))
	switch format {
	case "":
		return ""
	case "jpg":
		return "image/jpeg"
	}
	if strings.HasPrefix(format, "image/") {
		return format
	}
	return "image/" + format
}

// questionsFromSystemOne rewrites System One questions for Gemini: a null
// choice description becomes the empty string Gemini uses for an option whose
// name says it all, and a score level sent as a label and description
// becomes one string. Other members are kept as sent.
func questionsFromSystemOne(questions gjson.Result) (body []byte, asked []string, renamed map[string]string, err error) {
	if !questions.IsObject() {
		return nil, nil, nil, core.NewInvalidRequestError("questions must map question names to questions", nil).WithParam("questions")
	}
	taken := map[string]struct{}{}
	questions.ForEach(func(key, _ gjson.Result) bool {
		taken[key.String()] = struct{}{}
		return true
	})
	var (
		out   objectWriter
		index int
	)
	questions.ForEach(func(key, question gjson.Result) bool {
		index++
		name := key.String()
		if !decisionKey.MatchString(name) {
			safe := unusedKey(fmt.Sprintf("question_%d", index), taken)
			if renamed == nil {
				renamed = map[string]string{}
			}
			renamed[safe] = name
			name = safe
		}
		asked = append(asked, name)
		out.member(name, string(geminiQuestion(question)))
		return true
	})
	return out.bytes(), asked, renamed, nil
}

// unusedKey returns key, or key with the first numeric suffix no question
// uses, which keeps it well within the 64 characters Gemini accepts.
func unusedKey(key string, taken map[string]struct{}) string {
	candidate := key
	for suffix := 2; ; suffix++ {
		if _, used := taken[candidate]; !used {
			taken[candidate] = struct{}{}
			return candidate
		}
		candidate = key + "_" + strconv.Itoa(suffix)
	}
}

func geminiQuestion(question gjson.Result) []byte {
	if !question.IsObject() {
		return []byte(question.Raw)
	}
	kind := question.Get("type").String()
	var out objectWriter
	question.ForEach(func(key, value gjson.Result) bool {
		raw := value.Raw
		if key.String() == "criteria" {
			switch {
			case kind == "choice" && value.IsObject():
				raw = string(geminiChoiceCriteria(value))
			case kind == "score" && value.IsArray():
				raw = string(geminiScoreCriteria(value))
			}
		}
		out.member(key.String(), raw)
		return true
	})
	return out.bytes()
}

func geminiChoiceCriteria(criteria gjson.Result) []byte {
	var out objectWriter
	criteria.ForEach(func(option, description gjson.Result) bool {
		if description.Type == gjson.Null {
			out.value(option.String(), "")
		} else {
			out.member(option.String(), description.Raw)
		}
		return true
	})
	return out.bytes()
}

func geminiScoreCriteria(criteria gjson.Result) []byte {
	levels := make([]json.RawMessage, 0, 8)
	criteria.ForEach(func(_, level gjson.Result) bool {
		if !level.IsObject() {
			levels = append(levels, json.RawMessage(level.Raw))
			return true
		}
		text := level.Get("label").String()
		if description := level.Get("description").String(); description != "" {
			text += ": " + description
		}
		encoded, _ := json.Marshal(text)
		levels = append(levels, encoded)
		return true
	})
	encoded, _ := json.Marshal(levels)
	return encoded
}

// DecisionAsSystemOne is a Gemini Decisions request translated for a System
// One model, and what translating the answer back needs.
type DecisionAsSystemOne struct {
	// Body is the System One request.
	Body []byte
	// Images reports that the request carries image assets, which TypeSafe
	// serves only with the TypeSafe-Danger-Zone-Images header.
	Images bool
	// legends holds, per score question, its levels: Gemini's score answer
	// repeats them as a legend.
	legends map[string][]string
}

// DecisionToSystemOne translates a Gemini Decisions request into a System
// One request. Text blocks become the state, joined as Gemini joins them,
// and inline PNG and JPEG images become image assets referenced from it.
// System One reads nothing else, so audio, video, documents, and linked
// media are refused. A noul question's criteria, which System One has no
// member for, are appended to its instructions.
func DecisionToSystemOne(body []byte) (*DecisionAsSystemOne, error) {
	root, err := decisionObject(body)
	if err != nil {
		return nil, err
	}
	input := root.Get("input")
	if name, repeated := RepeatedInputMember([]byte(input.Raw)); repeated {
		return nil, core.NewInvalidRequestError(fmt.Sprintf("input: a block repeats the member %q; send each member once", name), nil).WithParam("input")
	}
	state, assets, err := stateFromInput(input)
	if err != nil {
		return nil, err
	}
	questions := root.Get("questions")
	if !questions.IsObject() {
		return nil, core.NewInvalidRequestError("questions must map question names to questions", nil).WithParam("questions")
	}
	translated := &DecisionAsSystemOne{Images: assets != nil, legends: map[string][]string{}}
	var questionsOut objectWriter
	questions.ForEach(func(key, question gjson.Result) bool {
		questionsOut.member(key.String(), string(translated.systemOneQuestion(key.String(), question)))
		return true
	})
	var out objectWriter
	out.member("model", root.Get("model").Raw)
	out.member("state", string(state))
	if assets != nil {
		out.member("assets", string(assets))
	}
	out.member("questions", string(questionsOut.bytes()))
	translated.Body = out.bytes()
	return translated, nil
}

// Answer translates a System One answer into Gemini's: the same answers,
// each completed with the members Gemini's carry (a noul's confidence, a
// score's legend), and Gemini's usage members.
func (d *DecisionAsSystemOne) Answer(answer []byte) ([]byte, error) {
	root, err := decisionAnswerObject(answer)
	if err != nil {
		return nil, err
	}
	var answers objectWriter
	root.Get("answers").ForEach(func(key, value gjson.Result) bool {
		answers.member(key.String(), string(d.geminiAnswer(key.String(), value)))
		return true
	})
	usage := root.Get("usage")
	input, output := usage.Get("input_tokens").Int(), usage.Get("output_tokens").Int()
	var usageOut objectWriter
	usageOut.member("total_input_tokens", strconv.FormatInt(input, 10))
	usageOut.member("total_output_tokens", strconv.FormatInt(output, 10))
	usageOut.member("total_tokens", strconv.FormatInt(input+output, 10))
	// A charge the upstream reported (OpenRouter's usage.cost) is kept, so
	// usage records what was charged.
	if cost := usage.Get("cost"); cost.Exists() && cost.Type != gjson.Null {
		usageOut.member("cost", cost.Raw)
	}
	var out objectWriter
	out.member("answers", string(answers.bytes()))
	out.member("usage", string(usageOut.bytes()))
	return out.bytes(), nil
}

func (d *DecisionAsSystemOne) geminiAnswer(name string, answer gjson.Result) []byte {
	if !answer.IsObject() {
		return []byte(answer.Raw)
	}
	var out objectWriter
	answer.ForEach(func(key, value gjson.Result) bool {
		out.member(key.String(), value.Raw)
		return true
	})
	switch answer.Get("type").String() {
	case "noul":
		if noul := answer.Get("noul"); noul.Type == gjson.Number && !answer.Get("confidence").Exists() {
			// Rounded, so 1-0.07 reads 0.93 rather than its float neighbour.
			confidence := math.Round(math.Max(noul.Float(), 1-noul.Float())*1e9) / 1e9
			out.member("confidence", strconv.FormatFloat(confidence, 'f', -1, 64))
		}
	case "score":
		if levels := d.legends[name]; len(levels) > 0 && !answer.Get("legend").Exists() {
			var legend objectWriter
			for i, level := range levels {
				legend.value(strconv.Itoa(i), level)
			}
			out.member("legend", string(legend.bytes()))
		}
	}
	return out.bytes()
}

func (d *DecisionAsSystemOne) systemOneQuestion(name string, question gjson.Result) []byte {
	if !question.IsObject() {
		return []byte(question.Raw)
	}
	kind := question.Get("type").String()
	criteria := question.Get("criteria")
	var out objectWriter
	question.ForEach(func(key, value gjson.Result) bool {
		raw := value.Raw
		switch key.String() {
		case "instructions":
			text := blockText(value)
			if kind == "noul" {
				text += noulCriteriaText(criteria)
			}
			raw = jsonString(text)
		case "criteria":
			switch {
			case kind == "noul":
				return true
			case kind == "choice" && value.IsObject():
				raw = string(systemOneChoiceCriteria(value))
			case kind == "score" && value.IsArray():
				value.ForEach(func(_, level gjson.Result) bool {
					d.legends[name] = append(d.legends[name], level.String())
					return true
				})
			}
		}
		out.member(key.String(), raw)
		return true
	})
	return out.bytes()
}

// noulCriteriaText spells a noul question's criteria as instruction text.
func noulCriteriaText(criteria gjson.Result) string {
	var text strings.Builder
	if yes := criteria.Get("true_description").String(); yes != "" {
		text.WriteString("\nTrue: " + yes)
	}
	if no := criteria.Get("false_description").String(); no != "" {
		text.WriteString("\nFalse: " + no)
	}
	if text.Len() == 0 {
		return ""
	}
	return "\n" + text.String()
}

// systemOneChoiceCriteria spells an option without a description as System
// One does, with null.
func systemOneChoiceCriteria(criteria gjson.Result) []byte {
	var out objectWriter
	criteria.ForEach(func(option, description gjson.Result) bool {
		if description.Type == gjson.String && description.String() == "" {
			out.member(option.String(), "null")
		} else {
			out.member(option.String(), description.Raw)
		}
		return true
	})
	return out.bytes()
}

// stateFromInput builds a System One state, and its assets when the input
// holds images, from a Gemini input.
func stateFromInput(input gjson.Result) (state, assets []byte, err error) {
	switch {
	case !input.Exists() || input.Type == gjson.Null:
		return nil, nil, core.NewInvalidRequestError("input is required", nil).WithParam("input")
	case input.Type == gjson.String:
		return []byte(input.Raw), nil, nil
	case !input.IsObject() && !input.IsArray():
		return nil, nil, core.NewInvalidRequestError("input must be a string, a content block, or a list of content blocks", nil).WithParam("input")
	}
	var (
		items     []json.RawMessage
		text      strings.Builder
		assetsOut objectWriter
		failure   error
	)
	flush := func() {
		if text.Len() > 0 {
			items = append(items, json.RawMessage(jsonString(text.String())))
			text.Reset()
		}
	}
	visit := func(index int, block gjson.Result) bool {
		switch kind := block.Get("type").String(); kind {
		case "text":
			// Gemini joins adjacent text blocks with no separator.
			text.WriteString(block.Get("text").String())
		case "image":
			asset, err := assetFromImageBlock(block)
			if err != nil {
				failure = core.NewInvalidRequestError(fmt.Sprintf("input[%d]: %v", index, err), err).WithParam("input")
				return false
			}
			flush()
			ref := "image-" + uuid.NewString()
			items = append(items, json.RawMessage(jsonString(ref)))
			assetsOut.member(ref, string(asset))
		default:
			failure = core.NewInvalidRequestError(fmt.Sprintf("input[%d] is a %q block; System One models read text and images only", index, kind), nil).WithParam("input")
			return false
		}
		return true
	}
	if input.IsObject() {
		visit(0, input)
	} else {
		index := 0
		input.ForEach(func(_, block gjson.Result) bool {
			ok := visit(index, block)
			index++
			return ok
		})
	}
	if failure != nil {
		return nil, nil, failure
	}
	if assetsOut.empty() {
		return []byte(jsonString(text.String())), nil, nil
	}
	flush()
	state, err = json.Marshal(items)
	return state, assetsOut.bytes(), err
}

// RepeatedObjectMember returns the first member name a JSON object repeats,
// under Go decoder case-folding rules, and whether one does.
func RepeatedObjectMember(object []byte) (name string, repeated bool) {
	name, repeated, _, _, _, _ = ScanObjectMembers(object)
	return name, repeated
}

// ScanObjectMembers walks the top-level members of object in one linear pass,
// skipping nested values, and reports whether object is a valid JSON object,
// the first top-level member repeated under core.FoldJSONKey, and the first
// top-level member that spells one of canonicalMembers in another case.
func ScanObjectMembers(object []byte, canonicalMembers ...string) (repeated string, hasRepeat bool, canonical, recased string, isObject bool, err error) {
	trimmed := bytes.TrimSpace(object)
	dec := jsontext.NewDecoder(bytes.NewReader(trimmed), jsontext.AllowInvalidUTF8(true), jsontext.AllowDuplicateNames(true))
	tok, err := dec.ReadToken()
	if err != nil {
		return "", false, "", "", false, err
	}
	if tok.Kind() != '{' {
		if !jsontext.Value(trimmed).IsValid(jsontext.AllowInvalidUTF8(true), jsontext.AllowDuplicateNames(true)) {
			return "", false, "", "", false, errors.New("not valid JSON")
		}
		return "", false, "", "", false, nil
	}
	seen := map[string]string{}
	for {
		tok, err = dec.ReadToken()
		if err != nil {
			return "", false, "", "", false, err
		}
		if tok.Kind() == '}' {
			break
		}
		member := tok.String()
		folded := core.FoldJSONKey(member)
		if !hasRepeat {
			if first, dup := seen[folded]; dup {
				repeated = canonicalDuplicateName(first, member, folded)
				hasRepeat = true
			} else {
				seen[folded] = member
			}
		}
		if canonical == "" && member != folded && slices.Contains(canonicalMembers, folded) {
			canonical, recased = folded, member
		}
		if err := dec.SkipValue(); err != nil {
			return "", false, "", "", false, err
		}
	}
	if _, tailErr := dec.ReadToken(); !errors.Is(tailErr, io.EOF) {
		return "", false, "", "", false, errors.New("trailing JSON data")
	}
	return repeated, hasRepeat, canonical, recased, true, nil
}

// RepeatedInputMember returns the first member name an object in a Decisions
// input repeats, under Go decoder case-folding rules, and whether one does.
// JSON readers disagree on which of two members of one name counts, so a
// guardrail could judge one text and the model read another; such an input is
// refused instead.
func RepeatedInputMember(input []byte) (name string, repeated bool) {
	name, repeated, _, _, _ = ScanInputMembers(input)
	return name, repeated
}

// ScanInputMembers walks a JSON value in one linear pass and reports the first
// object member name repeated under core.FoldJSONKey, or, when no object
// repeats a member, the first member that spells one of canonicalMembers in
// another case. An empty input is accepted with no findings.
func ScanInputMembers(input []byte, canonicalMembers ...string) (repeated string, hasRepeat bool, canonical, recased string, err error) {
	trimmed := bytes.TrimSpace(input)
	if len(trimmed) == 0 {
		return "", false, "", "", nil
	}
	type frame struct {
		isObject     bool
		expectingKey bool
		seen         map[string]string
	}
	dec := jsontext.NewDecoder(bytes.NewReader(trimmed), jsontext.AllowInvalidUTF8(true), jsontext.AllowDuplicateNames(true))
	var stack []frame
	finishValue := func() {
		if n := len(stack); n > 0 && stack[n-1].isObject {
			stack[n-1].expectingKey = true
		}
	}
	for {
		tok, readErr := dec.ReadToken()
		if readErr != nil {
			return "", false, "", "", readErr
		}
		if top := len(stack) - 1; top >= 0 && stack[top].isObject && stack[top].expectingKey {
			if tok.Kind() == '}' {
				stack = stack[:top]
				if len(stack) == 0 {
					break
				}
				finishValue()
				continue
			}
			member := tok.String()
			folded := core.FoldJSONKey(member)
			if !hasRepeat {
				if first, dup := stack[top].seen[folded]; dup {
					repeated = canonicalDuplicateName(first, member, folded)
					hasRepeat = true
				} else {
					stack[top].seen[folded] = member
				}
			}
			if canonical == "" && member != folded && slices.Contains(canonicalMembers, folded) {
				canonical, recased = folded, member
			}
			stack[top].expectingKey = false
			continue
		}
		switch tok.Kind() {
		case ']':
			stack = stack[:len(stack)-1]
			if len(stack) == 0 {
				goto done
			}
			finishValue()
		case '{':
			stack = append(stack, frame{isObject: true, expectingKey: true, seen: map[string]string{}})
		case '[':
			stack = append(stack, frame{})
		default:
			if len(stack) == 0 {
				goto done
			}
			finishValue()
		}
	}
done:
	if _, tailErr := dec.ReadToken(); !errors.Is(tailErr, io.EOF) {
		return "", false, "", "", errors.New("trailing JSON data")
	}
	return repeated, hasRepeat, canonical, recased, nil
}

func canonicalDuplicateName(first, second, folded string) string {
	if first == folded || second == folded || first != second {
		return folded
	}
	return first
}

// SystemOneImageFormat returns the System One asset format for an image
// block's MIME type, and false for a type System One does not read: it takes
// PNG and JPEG only.
func SystemOneImageFormat(mimeType string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(mimeType)) {
	case "image/png":
		return "png", true
	case "image/jpeg", "image/jpg":
		return "jpg", true
	}
	return "", false
}

// assetFromImageBlock turns a Gemini image block into a System One image
// asset. System One takes PNG or JPEG bytes inline; the gateway does not
// fetch a linked image for it.
func assetFromImageBlock(block gjson.Result) ([]byte, error) {
	data := block.Get("data").String()
	if data == "" {
		return nil, errors.New("a System One model takes images inline: send the image as base64 data, not a uri")
	}
	mimeType := block.Get("mime_type").String()
	format, ok := SystemOneImageFormat(mimeType)
	if !ok {
		return nil, fmt.Errorf("a System One model reads PNG and JPEG images, not %q", mimeType)
	}
	var asset objectWriter
	asset.value("type", "image")
	asset.value("format", format)
	asset.value("data_base64", data)
	return asset.bytes(), nil
}

// blockText is the text of a string, a text block, or a list of text blocks,
// joined as Gemini joins them.
func blockText(value gjson.Result) string {
	switch {
	case value.Type == gjson.String:
		return value.String()
	case value.IsObject():
		return value.Get("text").String()
	case value.IsArray():
		var text strings.Builder
		value.ForEach(func(_, block gjson.Result) bool {
			text.WriteString(blockText(block))
			return true
		})
		return text.String()
	}
	return ""
}

func decisionObject(body []byte) (gjson.Result, error) {
	repeated, hasRepeat, _, _, isObject, err := ScanObjectMembers(body)
	if err != nil {
		return gjson.Result{}, core.NewInvalidRequestError("invalid request body: not valid JSON", nil)
	}
	if !isObject {
		return gjson.Result{}, core.NewInvalidRequestError("invalid request body: a JSON object is required", nil)
	}
	if hasRepeat {
		dupErr := core.NewInvalidRequestError(fmt.Sprintf("request body repeats the member %q; send each member once", repeated), nil)
		if repeated != "" {
			dupErr = dupErr.WithParam(repeated)
		}
		return gjson.Result{}, dupErr
	}
	return gjson.ParseBytes(bytes.TrimSpace(body)), nil
}

func decisionAnswerObject(answer []byte) (gjson.Result, error) {
	trimmed := bytes.TrimSpace(answer)
	if !gjson.ValidBytes(trimmed) {
		return gjson.Result{}, errors.New("the answer is not valid JSON")
	}
	root := gjson.ParseBytes(trimmed)
	if !root.Get("answers").IsObject() {
		return gjson.Result{}, errors.New("the answer holds no answers")
	}
	return root, nil
}

// blockList collects Gemini content blocks, joining adjacent text.
type blockList struct {
	blocks []json.RawMessage
	text   strings.Builder
	open   bool
}

// addText adds text to the block being built, after separator when that block
// already holds text.
func (l *blockList) addText(text, separator string) {
	if l.open {
		l.text.WriteString(separator)
	}
	l.text.WriteString(text)
	l.open = true
}

func (l *blockList) flush() {
	if !l.open {
		return
	}
	var block objectWriter
	block.value("type", "text")
	block.value("text", l.text.String())
	l.blocks = append(l.blocks, block.bytes())
	l.text.Reset()
	l.open = false
}

func (l *blockList) raw(block []byte) {
	l.flush()
	l.blocks = append(l.blocks, block)
}

func (l *blockList) bytes() []byte {
	l.flush()
	encoded, _ := json.Marshal(l.blocks)
	return encoded
}

// objectWriter writes a JSON object whose members keep the order they were
// added in. Order carries meaning in a decision request: System One models
// read choice options in the order sent.
type objectWriter struct {
	buf bytes.Buffer
}

// member adds a member whose value is already JSON.
func (w *objectWriter) member(key, rawValue string) {
	if w.buf.Len() == 0 {
		w.buf.WriteByte('{')
	} else {
		w.buf.WriteByte(',')
	}
	w.buf.WriteString(jsonString(key))
	w.buf.WriteByte(':')
	if rawValue == "" {
		rawValue = "null"
	}
	w.buf.WriteString(rawValue)
}

// value adds a string member.
func (w *objectWriter) value(key, value string) {
	w.member(key, jsonString(value))
}

func (w *objectWriter) empty() bool { return w.buf.Len() == 0 }

func (w *objectWriter) bytes() []byte {
	if w.buf.Len() == 0 {
		return []byte("{}")
	}
	return append(bytes.Clone(w.buf.Bytes()), '}')
}

func jsonString(text string) string {
	encoded, _ := json.Marshal(text)
	return string(encoded)
}
