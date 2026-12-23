package edenai

import (
	"net/http"
	"strings"
)

const ocrJobRoute = "ocr/ocr_async"

// JobRoute identifies a Universal AI v3 or multi-page OCR v2 submission or poll.
type JobRoute struct {
	name string
	id   string
}

func (r JobRoute) Name() string       { return r.name }
func (r JobRoute) IsSubmission() bool { return r.id == "" }

func validJobID(id string) bool {
	return id != "" && id != "." && id != ".." && !strings.ContainsAny(id, "/\x00")
}

// MatchJobRoute keeps repeatable status reads out of per-request accounting.
func MatchJobRoute(provider, method, endpoint string) *JobRoute {
	if provider != providerType {
		return nil
	}
	path, _, _ := strings.Cut(endpoint, "?")
	path = strings.Trim(path, "/")
	var id string
	switch method {
	case http.MethodGet:
		i := strings.LastIndexByte(path, '/')
		if i < 0 || !validJobID(path[i+1:]) {
			return nil
		}
		path, id = path[:i], path[i+1:]
	case http.MethodPost:
	default:
		return nil
	}
	if path != "universal-ai/async" && path != ocrJobRoute {
		return nil
	}
	return &JobRoute{name: path, id: id}
}

// Parse returns the accepted job ID even if the result is still pending.
// Only successful results supply a cost for validation by usage accounting.
func (r JobRoute) Parse(body map[string]any) (id, model string, cost any) {
	id, _ = body["public_id"].(string)
	if r.IsSubmission() {
		if !validJobID(id) {
			return "", "", nil
		}
	} else {
		if id != "" && id != r.id {
			return "", "", nil
		}
		id = r.id
	}
	if r.name == ocrJobRoute {
		results, _ := body["results"].(map[string]any)
		if body["status"] == "finished" && len(results) == 1 {
			for provider, value := range results {
				result, _ := value.(map[string]any)
				if result["final_status"] == "succeeded" {
					return id, ocrJobRoute + "/" + provider, result[costField]
				}
			}
		}
	} else if body["status"] == "success" {
		model, _ = body["model"].(string)
		return id, model, body[costField]
	}
	return id, "", nil
}
