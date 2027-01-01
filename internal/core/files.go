package core

import (
	"encoding/base64"
	"io"
	"strings"
)

const (
	// FileActionCreate represents POST /v1/files.
	FileActionCreate = "create"
	// FileActionList represents GET /v1/files.
	FileActionList = "list"
	// FileActionGet represents GET /v1/files/{id}.
	FileActionGet = "get"
	// FileActionDelete represents DELETE /v1/files/{id}.
	FileActionDelete = "delete"
	// FileActionContent represents GET /v1/files/{id}/content.
	FileActionContent = "content"
)

// FileCreateRequest represents an OpenAI-compatible file upload request.
// The actual request is multipart/form-data; Content is not serialized.
type FileCreateRequest struct {
	Purpose       string    `json:"purpose"`
	Filename      string    `json:"filename,omitempty"`
	Content       []byte    `json:"-"`
	ContentReader io.Reader `json:"-"`
}

// FileRouteInfo is sparse canonical metadata the gateway can derive for /v1/files* routes.
// It intentionally excludes file bytes, which remain transport data rather than semantic data.
type FileRouteInfo struct {
	Action   string
	Provider string
	Purpose  string
	Filename string
	FileID   string
	After    string
	LimitRaw string
	Limit    int
	HasLimit bool
}

func (req *FileRouteInfo) ensureParsedLimit() error {
	if req == nil || req.LimitRaw == "" || req.HasLimit {
		return nil
	}
	parsed, err := parseRouteLimit(req.LimitRaw)
	if err != nil {
		return err
	}
	req.Limit = parsed
	req.HasLimit = true
	return nil
}

// FileMultipartMetadataReader exposes the small subset of multipart form data
// needed for sparse file-create semantics.
type FileMultipartMetadataReader interface {
	Value(name string) string
	Filename(name string) (string, bool)
}

// EnrichFileCreateRouteInfo enriches req with provider, purpose, and
// filename metadata extracted from a multipart reader for file-create requests.
// It returns req unchanged when req is nil, req.Action is not FileActionCreate,
// or reader is nil.
func EnrichFileCreateRouteInfo(req *FileRouteInfo, reader FileMultipartMetadataReader) *FileRouteInfo {
	if req == nil || req.Action != FileActionCreate || reader == nil {
		return req
	}

	if req.Provider == "" {
		req.Provider = strings.TrimSpace(reader.Value("provider"))
	}
	if req.Purpose == "" {
		req.Purpose = strings.TrimSpace(reader.Value("purpose"))
	}
	if req.Filename == "" {
		if filename, ok := reader.Filename("file"); ok {
			req.Filename = strings.TrimSpace(filename)
		}
	}
	return req
}

// FileObject represents an OpenAI-compatible file object.
type FileObject struct {
	ID            string  `json:"id"`
	Object        string  `json:"object"`
	Bytes         int64   `json:"bytes"`
	CreatedAt     int64   `json:"created_at"`
	Filename      string  `json:"filename"`
	Purpose       string  `json:"purpose"`
	Status        string  `json:"status,omitempty"`
	StatusDetails *string `json:"status_details,omitempty"`

	// Gateway enrichment for multi-provider deployments.
	Provider string `json:"provider,omitempty"`
}

// FileListResponse is returned by GET /v1/files.
type FileListResponse struct {
	Object  string       `json:"object"`
	Data    []FileObject `json:"data"`
	HasMore bool         `json:"has_more,omitempty"`
}

// FileDeleteResponse is returned by DELETE /v1/files/{id}.
type FileDeleteResponse struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Deleted bool   `json:"deleted"`
}

// FileContentResponse wraps raw file bytes with response metadata.
type FileContentResponse struct {
	ID          string
	Filename    string
	ContentType string
	Data        []byte
}

// DecodeInlineTextDataURL decodes a base64 data URL with a text/* media type
// and UTF-8 (or omitted) charset.
func DecodeInlineTextDataURL(fileData string) (string, bool) {
	trimmed := strings.TrimSpace(fileData)
	if len(trimmed) < len("data:") || !strings.EqualFold(trimmed[:len("data:")], "data:") {
		return "", false
	}
	header, data, ok := strings.Cut(trimmed[len("data:"):], ",")
	if !ok {
		return "", false
	}
	lowerHeader := strings.ToLower(header)
	if !strings.HasPrefix(lowerHeader, "text/") || !strings.HasSuffix(lowerHeader, ";base64") {
		return "", false
	}
	for param := range strings.SplitSeq(lowerHeader, ";") {
		if cs, found := strings.CutPrefix(strings.TrimSpace(param), "charset="); found {
			if strings.HasPrefix(cs, `"`) || strings.HasSuffix(cs, `"`) {
				if len(cs) < 2 || cs[0] != '"' || cs[len(cs)-1] != '"' {
					return "", false
				}
				cs = cs[1 : len(cs)-1]
			}
			if cs == "" || (cs != "utf-8" && cs != "utf8" && cs != "us-ascii") {
				return "", false
			}
		}
	}
	decoded, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		decoded, err = base64.RawStdEncoding.DecodeString(data)
		if err != nil {
			return "", false
		}
	}
	return string(decoded), true
}
