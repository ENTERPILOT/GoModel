package core

import (
	"fmt"

	"github.com/goccy/go-json"
	"github.com/tidwall/gjson"
)

func (r *BatchRequest) UnmarshalJSON(data []byte) error {
	var raw struct {
		InputFileID      string             `json:"input_file_id,omitempty"`
		Endpoint         string             `json:"endpoint,omitempty"`
		CompletionWindow string             `json:"completion_window,omitempty"`
		Metadata         map[string]string  `json:"metadata,omitempty"`
		Requests         []BatchRequestItem `json:"requests,omitempty"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return inlineBatchItemError(data, err)
	}

	extraFields, err := extractUnknownJSONFieldsFold(data,
		"input_file_id",
		"endpoint",
		"completion_window",
		"metadata",
		"requests",
	)
	if err != nil {
		return err
	}

	r.InputFileID = raw.InputFileID
	r.Endpoint = raw.Endpoint
	r.CompletionWindow = raw.CompletionWindow
	r.Metadata = raw.Metadata
	r.Requests = raw.Requests
	r.ExtraFields = extraFields
	return nil
}

// inlineBatchItemError names the first inline item of the batch request data
// that does not decode, so the caller learns which one to fix. Every requests
// member is read, as the decoder reads every one. It returns err when no item
// is at fault. It runs only once decoding has failed.
func inlineBatchItemError(data []byte, err error) error {
	index := 0
	itemErr := forEachMatchingJSONMember(data, "requests", func(value []byte) error {
		requests := parseJSONInPlace(value)
		if !requests.IsArray() {
			return nil
		}
		index = 0
		var itemErr error
		requests.ForEach(func(_, item gjson.Result) bool {
			var decoded BatchRequestItem
			if itemErr = json.Unmarshal(jsonResultBytes(item), &decoded); itemErr != nil {
				return false
			}
			index++
			return true
		})
		return itemErr
	})
	if itemErr == nil {
		return err
	}
	return fmt.Errorf("batch item %d: %w", index, itemErr)
}

func (r BatchRequest) MarshalJSON() ([]byte, error) {
	// alias inherits BatchRequest's fields and tags but drops MarshalJSON so
	// json.Marshal does not recurse; ExtraFields (json:"-") is merged separately.
	type alias BatchRequest
	return marshalWithUnknownJSONFields(alias(r), r.ExtraFields)
}

func (r *BatchRequestItem) UnmarshalJSON(data []byte) error {
	var raw struct {
		CustomID string          `json:"custom_id,omitempty"`
		Method   string          `json:"method,omitempty"`
		URL      string          `json:"url"`
		Body     json.RawMessage `json:"body"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	// Decoding keeps one of each repeated key, but the item may be forwarded
	// as written, where the provider's parser could keep another.
	if err := checkRepeatedJSONKeys(data); err != nil {
		return err
	}

	extraFields, err := extractUnknownJSONFields(data,
		"custom_id",
		"method",
		"url",
		"body",
	)
	if err != nil {
		return err
	}

	r.CustomID = raw.CustomID
	r.Method = raw.Method
	r.URL = raw.URL
	r.Body = CloneRawJSON(raw.Body)
	r.ExtraFields = extraFields
	return nil
}

func (r BatchRequestItem) MarshalJSON() ([]byte, error) {
	type batchRequestItemAlias struct {
		CustomID string          `json:"custom_id,omitempty"`
		Method   string          `json:"method,omitempty"`
		URL      string          `json:"url"`
		Body     json.RawMessage `json:"body"`
	}

	return marshalWithUnknownJSONFields(batchRequestItemAlias{
		CustomID: r.CustomID,
		Method:   r.Method,
		URL:      r.URL,
		Body:     CloneRawJSON(r.Body),
	}, r.ExtraFields)
}
