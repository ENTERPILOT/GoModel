// Package responsestore provides persistence for OpenAI-compatible Responses
// lifecycle endpoints.
package responsestore

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/goccy/go-json"

	"github.com/enterpilot/gomodel/internal/core"
)

// ErrNotFound indicates a requested response was not found.
var ErrNotFound = errors.New("response not found")

// StoredResponse keeps the public response snapshot separate from gateway-only
// routing and input item metadata.
type StoredResponse struct {
	Response           *core.ResponsesResponse `json:"response"`
	InputItems         []json.RawMessage       `json:"input_items,omitempty"`
	Provider           string                  `json:"provider,omitempty"`
	ProviderName       string                  `json:"provider_name,omitempty"`
	ProviderResponseID string                  `json:"provider_response_id,omitempty"`
	RequestID          string                  `json:"request_id,omitempty"`
	UserPath           string                  `json:"user_path,omitempty"`
	// SessionID is the detected session the response was served in; a request
	// chained on the response inherits it.
	SessionID         string    `json:"session_id,omitempty"`
	WorkflowVersionID string    `json:"workflow_version_id,omitempty"`
	StoredAt          time.Time `json:"stored_at"`
	ExpiresAt         time.Time `json:"expires_at"`
}

// Store defines persistence operations for Responses lifecycle APIs.
type Store interface {
	Create(ctx context.Context, response *StoredResponse) error
	Get(ctx context.Context, id string) (*StoredResponse, error)
	Update(ctx context.Context, response *StoredResponse) error
	Delete(ctx context.Context, id string) error
	Close() error
}

func cloneResponse(src *StoredResponse) (*StoredResponse, error) {
	dst, _, err := cloneResponseWithSize(src)
	return dst, err
}

// DetachedSnapshot is a snapshot captured as its serialized form. Detaching
// serializes exactly once, so a caller that hands the snapshot to another
// goroutine pays no second marshal when the store can persist the bytes
// directly, and no copy of the source can race later mutations. Explicit
// retention values from the source are kept alongside the bytes because
// serialized writes track retention outside the serialized data.
type DetachedSnapshot struct {
	id        string
	data      []byte
	storedAt  time.Time
	expiresAt time.Time
}

// serializedWriter is implemented by stores that can persist an
// already-serialized snapshot without re-marshaling it. Zero retention values
// receive the same defaults the regular Create/Update paths apply.
type serializedWriter interface {
	createSerialized(ctx context.Context, id string, data []byte, storedAt, expiresAt time.Time) error
	updateSerialized(ctx context.Context, id string, data []byte, storedAt, expiresAt time.Time) error
}

// Detach normalizes and serializes a snapshot for a later Persist. The result
// shares no memory with src, so src may be mutated freely afterwards.
func Detach(src *StoredResponse) (*DetachedSnapshot, error) {
	if src == nil || src.Response == nil || src.Response.ID == "" {
		return nil, fmt.Errorf("response id is required")
	}
	normalized := normalizeStoredResponse(src)
	data, err := json.Marshal(normalized)
	if err != nil {
		return nil, fmt.Errorf("marshal response: %w", err)
	}
	return &DetachedSnapshot{
		id:        normalized.Response.ID,
		data:      data,
		storedAt:  normalized.StoredAt,
		expiresAt: normalized.ExpiresAt,
	}, nil
}

// ID returns the response id the snapshot persists under.
func (d *DetachedSnapshot) ID() string {
	return d.id
}

// Persist upserts the snapshot: Create first, falling back to Update when the
// id already holds a live row. Stores that support serialized writes receive
// the detached bytes directly; other stores decode the snapshot once and take
// the regular Create/Update path.
func (d *DetachedSnapshot) Persist(ctx context.Context, store Store) error {
	var createErr error
	if sw, ok := store.(serializedWriter); ok {
		if createErr = sw.createSerialized(ctx, d.id, d.data, d.storedAt, d.expiresAt); createErr == nil {
			return nil
		}
		if updateErr := sw.updateSerialized(ctx, d.id, d.data, d.storedAt, d.expiresAt); updateErr != nil {
			return fmt.Errorf("persist response snapshot: %w", errors.Join(createErr, updateErr))
		}
		return nil
	}

	var stored StoredResponse
	if err := json.Unmarshal(d.data, &stored); err != nil {
		return fmt.Errorf("unmarshal detached snapshot: %w", err)
	}
	if createErr = store.Create(ctx, &stored); createErr == nil {
		return nil
	}
	if updateErr := store.Update(ctx, &stored); updateErr != nil {
		return fmt.Errorf("persist response snapshot: %w", errors.Join(createErr, updateErr))
	}
	return nil
}

// cloneResponseWithSize deep-copies a snapshot and reports its serialized size,
// which the memory store uses for byte-budget accounting.
func cloneResponseWithSize(src *StoredResponse) (*StoredResponse, int64, error) {
	if src == nil {
		return nil, 0, fmt.Errorf("response is nil")
	}
	normalized := normalizeStoredResponse(src)
	b, err := json.Marshal(normalized)
	if err != nil {
		return nil, 0, fmt.Errorf("marshal response: %w", err)
	}
	var dst StoredResponse
	if err := json.Unmarshal(b, &dst); err != nil {
		return nil, 0, fmt.Errorf("unmarshal response: %w", err)
	}
	return &dst, int64(len(b)), nil
}

func normalizeStoredResponse(src *StoredResponse) *StoredResponse {
	if src == nil {
		return nil
	}

	normalized := *src
	normalized.Provider = strings.TrimSpace(normalized.Provider)
	normalized.ProviderName = strings.TrimSpace(normalized.ProviderName)
	normalized.ProviderResponseID = strings.TrimSpace(normalized.ProviderResponseID)
	normalized.RequestID = strings.TrimSpace(normalized.RequestID)
	normalized.UserPath = strings.TrimSpace(normalized.UserPath)
	normalized.WorkflowVersionID = strings.TrimSpace(normalized.WorkflowVersionID)

	if src.Response != nil {
		responseCopy := *src.Response
		if responseCopy.Provider == "" {
			responseCopy.Provider = normalized.Provider
		}
		if normalized.Provider == "" {
			normalized.Provider = strings.TrimSpace(responseCopy.Provider)
		}
		if normalized.ProviderResponseID == "" {
			normalized.ProviderResponseID = strings.TrimSpace(responseCopy.ID)
		}
		normalized.Response = &responseCopy
	}

	if len(src.InputItems) > 0 {
		normalized.InputItems = make([]json.RawMessage, 0, len(src.InputItems))
		for _, item := range src.InputItems {
			normalized.InputItems = append(normalized.InputItems, core.CloneRawJSON(item))
		}
	}

	return &normalized
}
