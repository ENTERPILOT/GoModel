package server

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/filestore"
)

// scopedFile returns the mapping of a file a scoped caller may use: one the
// gateway tracks inside scope. Anything else is reported like a missing file
// and no provider is consulted, so the ID leaks nothing. When ownership
// cannot be established the lookup fails rather than fall through.
func scopedFile(ctx context.Context, store filestore.Store, scope core.AccessScope, id string) (*filestore.StoredFile, error) {
	notFound := core.NewNotFoundError("file not found: " + id)
	if store == nil {
		return nil, notFound
	}
	stored, err := store.Get(ctx, id)
	if errors.Is(err, filestore.ErrNotFound) {
		return nil, notFound
	}
	if err != nil {
		return nil, core.NewProviderError("file_store", http.StatusInternalServerError, "failed to look up file provider mapping", err)
	}
	if stored == nil || strings.TrimSpace(stored.ProviderType) == "" || !scope.Allows(stored.UserPath) {
		return nil, notFound
	}
	return stored, nil
}

// listScopedFiles serves GET /v1/files from the gateway's ownership records.
// Provider listings are not tenant-aware, so a scoped caller (or a model-scoped
// caller without whole-provider access) sees only the tracked files inside its
// scope on providers it may use. Paging is exact and the cursor must be one of
// the caller's visible files. Without a file store nothing is provably owned,
// so the listing is empty.
func (s *nativeFileService) listScopedFiles(ctx context.Context, scope core.AccessScope, providerType, purpose string, limit int, after string) (*core.FileListResponse, error) {
	resp := &core.FileListResponse{Object: "list", Data: []core.FileObject{}}
	if s.fileStore == nil {
		return resp, nil
	}
	filter := filestore.ListFilter{UserPath: scope.UserPath, ProviderType: providerType, Purpose: purpose}
	if providerType != "" || s.modelAuthorizer == nil {
		items, err := s.fileStore.List(ctx, filter, limit+1, after)
		if err != nil {
			if errors.Is(err, filestore.ErrNotFound) {
				return nil, core.NewNotFoundError("after cursor file not found: " + after)
			}
			return nil, core.NewProviderError("file_store", http.StatusInternalServerError, "failed to list file provider mappings", err)
		}
		return buildScopedFileListResponse(resp, items, limit), nil
	}

	allowedByType := make(map[string]bool, 4)
	allowsProvider := func(pt string) bool {
		pt = strings.TrimSpace(pt)
		if ok, seen := allowedByType[pt]; seen {
			return ok
		}
		ok := s.validateFileProviderAccess(ctx, pt) == nil
		allowedByType[pt] = ok
		return ok
	}

	after = strings.TrimSpace(after)
	if after != "" {
		cursorFile, err := s.fileStore.Get(ctx, after)
		if err != nil {
			if errors.Is(err, filestore.ErrNotFound) {
				return nil, core.NewNotFoundError("after cursor file not found: " + after)
			}
			return nil, core.NewProviderError("file_store", http.StatusInternalServerError, "failed to list file provider mappings", err)
		}
		if cursorFile == nil || (!scope.Global() && !scope.Allows(cursorFile.UserPath)) ||
			(purpose != "" && cursorFile.Purpose != purpose) || !allowsProvider(cursorFile.ProviderType) {
			return nil, core.NewNotFoundError("after cursor file not found: " + after)
		}
	}

	pageSize := limit + 1
	kept := make([]*filestore.StoredFile, 0, pageSize)
	cursor := after
	for len(kept) <= limit {
		batch, err := s.fileStore.List(ctx, filter, pageSize, cursor)
		if err != nil {
			if errors.Is(err, filestore.ErrNotFound) {
				return nil, core.NewNotFoundError("after cursor file not found: " + cursor)
			}
			return nil, core.NewProviderError("file_store", http.StatusInternalServerError, "failed to list file provider mappings", err)
		}
		for _, item := range batch {
			if allowsProvider(item.ProviderType) {
				kept = append(kept, item)
				if len(kept) > limit {
					break
				}
			}
		}
		if len(batch) < pageSize {
			break
		}
		cursor = batch[len(batch)-1].ID
	}
	return buildScopedFileListResponse(resp, kept, limit), nil
}

func buildScopedFileListResponse(resp *core.FileListResponse, items []*filestore.StoredFile, limit int) *core.FileListResponse {
	if len(items) > limit {
		resp.HasMore = true
		items = items[:limit]
	}
	for _, item := range items {
		resp.Data = append(resp.Data, core.FileObject{
			ID:        item.ID,
			Object:    "file",
			Bytes:     item.Bytes,
			CreatedAt: item.CreatedAt,
			Filename:  item.Filename,
			Purpose:   item.Purpose,
			Provider:  item.ProviderType,
		})
	}
	return resp
}
