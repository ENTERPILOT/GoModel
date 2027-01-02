package primeintellect

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/goccy/go-json"

	"github.com/enterpilot/gomodel/internal/core"
)

const (
	evaluationsEndpoint = "evaluations"
	// maxEvaluationAnswerBytes caps the Evaluations API response buffered for
	// translation so a misbehaving upstream cannot exhaust memory.
	maxEvaluationAnswerBytes = 8 << 20
	maxQuestionKeyLength     = 100
)

// Decisions answers an OpenAI Decisions request (POST /v1/decisions) through
// Prime Intellect's Evaluations API (POST /api/v1/evaluations), translating
// the request and response both ways so callers always see OpenAI's shapes.
func (p *Provider) Decisions(ctx context.Context, req *core.PassthroughRequest) (*core.PassthroughResponse, error) {
	if req == nil || req.Body == nil {
		return nil, core.NewInvalidRequestError("decisions request is required", nil)
	}
	raw, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, core.NewInvalidRequestError("invalid request body: "+err.Error(), err)
	}
	var decision decisionRequest
	if err := json.Unmarshal(raw, &decision); err != nil {
		return nil, core.NewInvalidRequestError("invalid request body: "+err.Error(), err)
	}
	plan, err := planEvaluation(&decision)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(plan.request)
	if err != nil {
		return nil, core.NewInvalidRequestError("failed to encode Prime Intellect evaluations request", err)
	}

	headers := req.Headers.Clone()
	if headers == nil {
		headers = http.Header{}
	}
	headers.Del("Content-Length")
	headers.Set("Content-Type", "application/json")

	resp, err := p.Passthrough(ctx, &core.PassthroughRequest{
		Method:       http.MethodPost,
		Endpoint:     evaluationsEndpoint,
		Operation:    req.Operation,
		Model:        req.Model,
		Body:         io.NopCloser(bytes.NewReader(body)),
		Headers:      headers,
		ProviderName: req.ProviderName,
	})
	if err != nil || resp == nil || resp.StatusCode >= http.StatusBadRequest {
		return resp, err
	}
	defer func() { _ = resp.Body.Close() }()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, maxEvaluationAnswerBytes+1))
	if err != nil {
		return nil, core.NewProviderError(p.ProviderName(), http.StatusBadGateway, "failed to read Prime Intellect evaluation answer", err)
	}
	if len(answer) > maxEvaluationAnswerBytes {
		return nil, core.NewProviderError(p.ProviderName(), http.StatusBadGateway, "Prime Intellect evaluation answer is too large to translate", nil)
	}
	translated, err := plan.decision(answer)
	if err != nil {
		return nil, core.NewProviderError(p.ProviderName(), http.StatusBadGateway, "failed to translate Prime Intellect evaluation answer: "+err.Error(), err)
	}
	return resp.WithJSONBody(translated), nil
}

type decisionRequest struct {
	Model     string             `json:"model"`
	Input     json.RawMessage    `json:"input"`
	Questions []decisionQuestion `json:"questions"`
}

type decisionQuestion struct {
	Type         string           `json:"type"`
	Name         *string          `json:"name"`
	Instructions json.RawMessage  `json:"instructions"`
	Choices      []decisionChoice `json:"choices"`
	Levels       []decisionLevel  `json:"levels"`
}

type decisionChoice struct {
	Value       json.RawMessage `json:"value"`
	Description string          `json:"description"`
}

type decisionLevel struct {
	Label       string `json:"label"`
	Description string `json:"description"`
}

type decisionInputMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type decisionInputPart struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	ImageURL string `json:"image_url"`
}

type evaluationRequest struct {
	Model     string        `json:"model"`
	State     string        `json:"state"`
	Questions orderedObject `json:"questions"`
	Images    []string      `json:"images,omitempty"`
}

type evaluationQuestion struct {
	Type         string          `json:"type"`
	Instructions json.RawMessage `json:"instructions,omitempty"`
	Criteria     any             `json:"criteria,omitempty"`
}

// orderedObject serializes JSON object members in insertion order so choice
// options and questions reach Prime Intellect in the exact order sent.
type orderedObject []orderedMember

type orderedMember struct {
	key   string
	value any
}

func (o orderedObject) MarshalJSON() ([]byte, error) {
	buf := bytes.NewBufferString("{")
	for i, member := range o {
		if i > 0 {
			buf.WriteByte(',')
		}
		key, err := json.Marshal(member.key)
		if err != nil {
			return nil, err
		}
		value, err := json.Marshal(member.value)
		if err != nil {
			return nil, err
		}
		buf.Write(key)
		buf.WriteByte(':')
		buf.Write(value)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

type evaluationPlan struct {
	request    evaluationRequest
	keys       []string
	questions  []decisionQuestion
	choiceKeys []map[string]json.RawMessage
}

func planEvaluation(req *decisionRequest) (*evaluationPlan, error) {
	state, images, err := evaluationState(req.Input)
	if err != nil {
		return nil, err
	}
	if len(req.Questions) == 0 {
		return nil, core.NewInvalidRequestError("questions must hold at least one question", nil).WithParam("questions")
	}

	plan := &evaluationPlan{
		request: evaluationRequest{
			Model:     req.Model,
			State:     state,
			Questions: make(orderedObject, 0, len(req.Questions)),
			Images:    images,
		},
		keys:       make([]string, len(req.Questions)),
		questions:  req.Questions,
		choiceKeys: make([]map[string]json.RawMessage, len(req.Questions)),
	}

	// Reserve caller-provided valid names first so generated keys cannot
	// collide with them, while rejecting duplicate caller names.
	seenNames := make(map[string]struct{}, len(req.Questions))
	usedKeys := make(map[string]struct{}, len(req.Questions))
	for i, q := range req.Questions {
		if q.Name == nil {
			continue
		}
		if _, dup := seenNames[*q.Name]; dup {
			return nil, core.NewInvalidRequestError(fmt.Sprintf("questions[%d].name %q is not unique", i, *q.Name), nil).WithParam("questions")
		}
		seenNames[*q.Name] = struct{}{}
		if isValidEvaluationKey(*q.Name) {
			usedKeys[*q.Name] = struct{}{}
		}
	}

	for i, q := range req.Questions {
		var key string
		if q.Name != nil && isValidEvaluationKey(*q.Name) {
			key = *q.Name
		} else {
			key = generatedQuestionKey(i, usedKeys)
		}
		question, choiceKeys, err := evaluationQuestionFor(i, q)
		if err != nil {
			return nil, err
		}
		plan.keys[i] = key
		plan.choiceKeys[i] = choiceKeys
		plan.request.Questions = append(plan.request.Questions, orderedMember{key: key, value: question})
	}
	return plan, nil
}

// isValidEvaluationKey reports whether key matches Prime Intellect's question
// ID rules: 1 to 100 characters drawn from letters, digits, '_', '.', and '-'.
func isValidEvaluationKey(key string) bool {
	if len(key) == 0 || len(key) > maxQuestionKeyLength {
		return false
	}
	for i := range len(key) {
		c := key[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '.' || c == '-' {
			continue
		}
		return false
	}
	return true
}

func generatedQuestionKey(index int, used map[string]struct{}) string {
	base := fmt.Sprintf("question_%d", index+1)
	key := base
	for suffix := 2; ; suffix++ {
		if _, taken := used[key]; !taken {
			used[key] = struct{}{}
			return key
		}
		key = fmt.Sprintf("%s_%d", base, suffix)
	}
}

func evaluationQuestionFor(index int, q decisionQuestion) (evaluationQuestion, map[string]json.RawMessage, error) {
	param := fmt.Sprintf("questions[%d]", index)
	switch q.Type {
	case "predicate":
		return evaluationQuestion{Type: "boolean", Instructions: q.Instructions}, nil, nil
	case "choice":
		criteria := make(orderedObject, 0, len(q.Choices))
		keys := make(map[string]json.RawMessage, len(q.Choices))
		for _, choice := range q.Choices {
			key, err := choiceKey(choice.Value)
			if err != nil {
				return evaluationQuestion{}, nil, core.NewInvalidRequestError(param+".choices: "+err.Error(), err).WithParam("questions")
			}
			if _, dup := keys[key]; dup {
				return evaluationQuestion{}, nil, core.NewInvalidRequestError(fmt.Sprintf("%s.choices: value %s is not unique; Prime Intellect names options by their text, so a string and a boolean with the same text collide", param, key), nil).WithParam("questions")
			}
			keys[key] = choice.Value
			var description any
			if choice.Description != "" {
				description = choice.Description
			}
			criteria = append(criteria, orderedMember{key: key, value: description})
		}
		return evaluationQuestion{Type: "choice", Instructions: q.Instructions, Criteria: criteria}, keys, nil
	case "score":
		levels := make([]any, len(q.Levels))
		for i, level := range q.Levels {
			levels[i] = level.Label
			if level.Description != "" {
				levels[i] = map[string]string{"label": level.Label, "description": level.Description}
			}
		}
		return evaluationQuestion{Type: "score", Instructions: q.Instructions, Criteria: levels}, nil, nil
	default:
		return evaluationQuestion{}, nil, core.NewInvalidRequestError(fmt.Sprintf("%s.type %q is not a decision question type; use predicate, choice, or score", param, q.Type), nil).WithParam("questions")
	}
}

func choiceKey(value json.RawMessage) (string, error) {
	if trimmed := bytes.TrimSpace(value); len(trimmed) == 0 || core.IsJSONNull(trimmed) {
		return "", errors.New("value must be a string or a boolean, not null")
	}
	var text string
	if err := json.Unmarshal(value, &text); err == nil {
		return text, nil
	}
	var flag bool
	if err := json.Unmarshal(value, &flag); err == nil {
		return strconv.FormatBool(flag), nil
	}
	return "", fmt.Errorf("value %s must be a string or a boolean", strings.TrimSpace(string(value)))
}

func evaluationState(input json.RawMessage) (string, []string, error) {
	trimmed := bytes.TrimSpace(input)
	if len(trimmed) == 0 || core.IsJSONNull(trimmed) {
		return "", nil, core.NewInvalidRequestError("input is required", nil).WithParam("input")
	}
	if trimmed[0] == '"' {
		var text string
		if err := json.Unmarshal(trimmed, &text); err != nil {
			return "", nil, core.NewInvalidRequestError("invalid input: "+err.Error(), err).WithParam("input")
		}
		return text, nil, nil
	}
	var messages []decisionInputMessage
	if err := json.Unmarshal(trimmed, &messages); err != nil {
		return "", nil, core.NewInvalidRequestError("input must be a string or a list of user messages", err).WithParam("input")
	}
	var (
		texts       []string
		images      []string
		imagesBytes int
	)
	for i, msg := range messages {
		content := bytes.TrimSpace(msg.Content)
		if len(content) > 0 && content[0] == '"' {
			var text string
			if err := json.Unmarshal(content, &text); err != nil {
				return "", nil, core.NewInvalidRequestError(fmt.Sprintf("invalid input[%d].content: %v", i, err), err).WithParam("input")
			}
			texts = append(texts, text)
			continue
		}
		var parts []decisionInputPart
		if err := json.Unmarshal(content, &parts); err != nil {
			return "", nil, core.NewInvalidRequestError(fmt.Sprintf("input[%d].content must be a string or a list of parts", i), err).WithParam("input")
		}
		for j, part := range parts {
			switch part.Type {
			case "input_text":
				texts = append(texts, part.Text)
			case "input_image":
				dataURL, size, err := validateImageDataURL(part.ImageURL)
				if err != nil {
					return "", nil, core.NewInvalidRequestError(fmt.Sprintf("input[%d].content[%d]: %v", i, j, err), err).WithParam("input")
				}
				if len(images) == maxEvaluationImages {
					return "", nil, core.NewInvalidRequestError(fmt.Sprintf("input[%d].content[%d]: Prime Intellect evaluations accept at most %d images", i, j, maxEvaluationImages), nil).WithParam("input")
				}
				if size > maxEvaluationImageBytes {
					return "", nil, core.NewInvalidRequestError(fmt.Sprintf("input[%d].content[%d]: image is %d bytes; Prime Intellect evaluations accept at most 4 MiB per image", i, j, size), nil).WithParam("input")
				}
				imagesBytes += size
				if imagesBytes > maxEvaluationImagesTotalBytes {
					return "", nil, core.NewInvalidRequestError(fmt.Sprintf("input[%d].content[%d]: images total %d bytes; Prime Intellect evaluations accept at most 8 MiB of images per request", i, j, imagesBytes), nil).WithParam("input")
				}
				images = append(images, dataURL)
			default:
				return "", nil, core.NewInvalidRequestError(fmt.Sprintf("input[%d] holds an %s part; Prime Intellect evaluations read text and images only", i, part.Type), nil).WithParam("input")
			}
		}
	}
	return strings.Join(texts, "\n\n"), images, nil
}

// Image limits of Prime Intellect's Evaluations API: up to four base64 data
// URLs per request, at most 4 MiB each and 8 MiB in total
// (https://docs.primeintellect.ai/api-reference/inference-evaluations).
// Sizes are measured on the decoded image bytes.
const (
	maxEvaluationImages           = 4
	maxEvaluationImageBytes       = 4 << 20
	maxEvaluationImagesTotalBytes = 8 << 20
)

// validateImageDataURL checks that imageURL is an inline base64 data URL in
// one of the formats Prime Intellect's Evaluations API accepts (PNG, JPEG, or
// WebP) and returns it with its decoded size in bytes. Remote URLs are
// rejected because the Evaluations API does not fetch them.
func validateImageDataURL(imageURL string) (string, int, error) {
	trimmed := strings.TrimSpace(imageURL)
	rest, ok := strings.CutPrefix(trimmed, "data:")
	if !ok {
		return "", 0, errors.New("images for Prime Intellect evaluations go inline: send a base64 data URL (data:image/png;base64,...), not a link")
	}
	meta, data, ok := strings.Cut(rest, ",")
	mediaType, encoding, _ := strings.Cut(meta, ";")
	if !ok || !strings.EqualFold(encoding, "base64") || data == "" {
		return "", 0, errors.New("image_url must be a base64 data URL (data:image/png;base64,...)")
	}
	switch strings.ToLower(mediaType) {
	case "image/png", "image/jpeg", "image/jpg", "image/webp":
		return trimmed, base64.RawStdEncoding.DecodedLen(len(strings.TrimRight(data, "="))), nil
	default:
		return "", 0, fmt.Errorf("images for Prime Intellect evaluations must be PNG, JPEG, or WebP, not %s", mediaType)
	}
}

type evaluationAnswer struct {
	Model   string                     `json:"model"`
	Answers map[string]json.RawMessage `json:"answers"`
	Usage   struct {
		InputTokens       *int `json:"inputTokens"`
		OutputTokens      *int `json:"outputTokens"`
		InputTokensSnake  *int `json:"input_tokens"`
		OutputTokensSnake *int `json:"output_tokens"`
	} `json:"usage"`
}

type evaluationQuestionAnswer struct {
	Type          string             `json:"type"`
	Probability   *float64           `json:"probability"`
	Choice        *string            `json:"choice"`
	Score         *float64           `json:"score"`
	Confidence    *float64           `json:"confidence"`
	Probabilities map[string]float64 `json:"probabilities"`
}

type decision struct {
	Answers []any         `json:"answers"`
	Model   string        `json:"model"`
	Usage   decisionUsage `json:"usage"`
}

type decisionUsage struct {
	InputTokens        int `json:"input_tokens"`
	InputTokensDetails struct {
		CacheWriteTokens int `json:"cache_write_tokens"`
		CachedTokens     int `json:"cached_tokens"`
	} `json:"input_tokens_details"`
	OutputTokens        int `json:"output_tokens"`
	OutputTokensDetails struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
	TotalTokens int `json:"total_tokens"`
}

type predicateAnswer struct {
	Name        *string `json:"name"`
	Type        string  `json:"type"`
	Probability float64 `json:"probability"`
}

type choiceAnswer struct {
	Name          *string             `json:"name"`
	Type          string              `json:"type"`
	Choice        json.RawMessage     `json:"choice"`
	Confidence    *float64            `json:"confidence,omitempty"`
	Probabilities []choiceProbability `json:"probabilities,omitempty"`
}

type choiceProbability struct {
	Value       json.RawMessage `json:"value"`
	Probability float64         `json:"probability"`
}

type scoreAnswer struct {
	Name          *string            `json:"name"`
	Type          string             `json:"type"`
	Score         float64            `json:"score"`
	Confidence    *float64           `json:"confidence,omitempty"`
	Probabilities []scoreProbability `json:"probabilities,omitempty"`
}

type scoreProbability struct {
	Label       string  `json:"label"`
	Probability float64 `json:"probability"`
	Value       int     `json:"value"`
}

type refusalAnswer struct {
	Name *string `json:"name"`
	Type string  `json:"type"`
}

func (p *evaluationPlan) decision(body []byte) ([]byte, error) {
	var answer evaluationAnswer
	if err := json.Unmarshal(body, &answer); err != nil {
		return nil, err
	}
	model := strings.TrimSpace(answer.Model)
	if model == "" {
		model = p.request.Model
	}
	out := decision{
		Answers: make([]any, len(p.questions)),
		Model:   model,
	}
	for i, q := range p.questions {
		out.Answers[i] = p.answerFor(i, q, answer.Answers[p.keys[i]])
	}
	inputTokens := firstInt(answer.Usage.InputTokens, answer.Usage.InputTokensSnake)
	outputTokens := firstInt(answer.Usage.OutputTokens, answer.Usage.OutputTokensSnake)
	out.Usage.InputTokens = inputTokens
	out.Usage.OutputTokens = outputTokens
	out.Usage.TotalTokens = inputTokens + outputTokens
	return json.Marshal(out)
}

func firstInt(values ...*int) int {
	for _, v := range values {
		if v != nil {
			return *v
		}
	}
	return 0
}

func (p *evaluationPlan) answerFor(index int, q decisionQuestion, raw json.RawMessage) any {
	refusal := refusalAnswer{Name: q.Name, Type: "refusal"}
	var a evaluationQuestionAnswer
	if len(raw) == 0 || json.Unmarshal(raw, &a) != nil {
		return refusal
	}
	switch {
	case q.Type == "predicate" && a.Type == "boolean" && a.Probability != nil:
		return predicateAnswer{Name: q.Name, Type: "predicate", Probability: *a.Probability}
	case q.Type == "choice" && a.Type == "choice" && a.Choice != nil:
		chosen, ok := p.choiceKeys[index][*a.Choice]
		if !ok {
			return refusal
		}
		// Prime's probabilities and confidence are optional: when it sends none,
		// they are left out rather than reported as zeroes.
		var probabilities []choiceProbability
		if len(a.Probabilities) > 0 {
			probabilities = make([]choiceProbability, len(q.Choices))
			for i, choice := range q.Choices {
				key, _ := choiceKey(choice.Value)
				probabilities[i] = choiceProbability{Value: choice.Value, Probability: a.Probabilities[key]}
			}
		}
		return choiceAnswer{Name: q.Name, Type: "choice", Choice: chosen, Confidence: a.Confidence, Probabilities: probabilities}
	case q.Type == "score" && a.Type == "score" && a.Score != nil:
		var probabilities []scoreProbability
		if len(a.Probabilities) > 0 {
			probabilities = make([]scoreProbability, len(q.Levels))
			for i, level := range q.Levels {
				probabilities[i] = scoreProbability{Label: level.Label, Probability: a.Probabilities[strconv.Itoa(i)], Value: i}
			}
		}
		return scoreAnswer{Name: q.Name, Type: "score", Score: *a.Score, Confidence: a.Confidence, Probabilities: probabilities}
	default:
		return refusal
	}
}
