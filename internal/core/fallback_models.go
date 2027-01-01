package core

import "github.com/tidwall/gjson"

// FallbackModelsField is the request member OpenRouter reads as the models it
// may answer from when the one in "model" fails. The gateway forwards it as
// written, so every model it names is one the request can reach.
const FallbackModelsField = "models"

// FallbackModels returns the models the JSON object body names in its "models"
// member. Every occurrence of the member counts, since the upstream's parser
// decides which one wins, and so does every string in its value, whatever the
// shape, so a malformed member cannot hide a model from an access check.
func FallbackModels(body []byte) []string {
	var models []string
	gjson.ParseBytes(body).ForEach(func(key, value gjson.Result) bool {
		if key.Type == gjson.String && key.String() == FallbackModelsField {
			models = appendJSONStrings(models, value)
		}
		return true
	})
	return models
}

// FallbackModels returns the models the request's unknown members name as
// fallbacks.
func (fields UnknownJSONFields) FallbackModels() []string {
	return FallbackModels(fields.raw)
}

func appendJSONStrings(found []string, value gjson.Result) []string {
	switch {
	case value.Type == gjson.String:
		found = append(found, value.String())
	case value.IsArray(), value.IsObject():
		value.ForEach(func(_, child gjson.Result) bool {
			found = appendJSONStrings(found, child)
			return true
		})
	}
	return found
}
