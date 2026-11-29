package files

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"tianshu/internal/shared/apperr"
	"tianshu/internal/shared/pagination"
)

// List returns a paginated slice of ready files with uploader projections hydrated in a single batch.
func (s *Service) List(ctx context.Context, filter ListFilter) (pagination.Result[File], error) {
	normalized, err := normalizeListFilter(filter)
	if err != nil {
		return pagination.Result[File]{}, err
	}

	total, err := s.store.CountReadyFiles(ctx, normalized)
	if err != nil {
		return pagination.Result[File]{}, apperr.Internal(fmt.Errorf("count files: %w", err))
	}
	if total == 0 {
		return pagination.NewResult([]File{}, 0, normalized.Pagination), nil
	}

	items, err := s.store.ListReadyFiles(ctx, normalized)
	if err != nil {
		return pagination.Result[File]{}, apperr.Internal(fmt.Errorf("list files: %w", err))
	}

	s.hydrateUploaders(ctx, items)
	return pagination.NewResult(items, total, normalized.Pagination), nil
}

// Get returns metadata for a single ready file by ID.
func (s *Service) Get(ctx context.Context, id uuid.UUID) (File, error) {
	rec, err := s.store.GetReadyFileByID(ctx, id)
	if errors.Is(err, errRecordNotFound) {
		return File{}, errFileNotFound()
	}
	if err != nil {
		return File{}, apperr.Internal(fmt.Errorf("get file: %w", err))
	}
	items := []File{rec}
	s.hydrateUploaders(ctx, items)
	return items[0], nil
}

// OpenContent opens the stored content stream for a ready file, routing by its persisted storage_driver.
func (s *Service) OpenContent(ctx context.Context, id uuid.UUID, forceDownload bool) (ContentStream, error) {
	rec, err := s.store.GetReadyFileByID(ctx, id)
	if errors.Is(err, errRecordNotFound) {
		return ContentStream{}, errFileNotFound()
	}
	if err != nil {
		return ContentStream{}, apperr.Internal(fmt.Errorf("get file for content: %w", err))
	}

	requested := DispositionInline
	if forceDownload {
		requested = DispositionAttachment
	}
	return s.openFileStream(ctx, rec, requested)
}

// CreateSignedURL mints a short-lived HMAC-signed URL path for safe browser previews and downloads.
func (s *Service) CreateSignedURL(ctx context.Context, id uuid.UUID, requestedDisposition string) (SignedURLResult, error) {
	disp := strings.ToLower(strings.TrimSpace(requestedDisposition))
	if disp != "" && disp != DispositionInline && disp != DispositionAttachment {
		return SignedURLResult{}, apperr.Validation([]apperr.FieldError{{
			Field:   "disposition",
			Message: ErrCodeInvalidDisposition,
		}})
	}

	rec, err := s.store.GetReadyFileByID(ctx, id)
	if errors.Is(err, errRecordNotFound) {
		return SignedURLResult{}, errFileNotFound()
	}
	if err != nil {
		return SignedURLResult{}, apperr.Internal(fmt.Errorf("get file for signed url: %w", err))
	}

	return s.issuer.issue(rec, disp, s.now())
}

// OpenSignedContent verifies a short-lived signed token and streams the underlying file content.
func (s *Service) OpenSignedContent(ctx context.Context, token string) (ContentStream, error) {
	fileID, disposition, err := s.issuer.signer.Verify(token, s.now())
	if err != nil {
		return ContentStream{}, err
	}

	rec, err := s.store.GetReadyFileByID(ctx, fileID)
	if errors.Is(err, errRecordNotFound) {
		return ContentStream{}, errFileNotFound()
	}
	if err != nil {
		return ContentStream{}, apperr.Internal(fmt.Errorf("get signed file: %w", err))
	}
	return s.openFileStream(ctx, rec, disposition)
}

func (s *Service) openFileStream(ctx context.Context, rec File, requestedDisposition string) (ContentStream, error) {
	if s.storage == nil {
		return ContentStream{}, errStorageUnavailable(errors.New("storage registry is nil"))
	}
	drv, err := s.storage.Driver(rec.StorageDriver)
	if err != nil {
		return ContentStream{}, errStorageUnavailable(err)
	}

	rc, err := drv.Get(ctx, rec.ObjectKey)
	if err != nil {
		return ContentStream{}, storageOperationError("open storage object", err, true)
	}

	return ContentStream{
		File:        rec,
		Reader:      rc,
		Disposition: effectiveDisposition(rec.MIMEType, requestedDisposition),
	}, nil
}

func effectiveDisposition(mimeType, requested string) string {
	// Documents and any non-safe-image MIME types are unconditionally forced to download as attachments.
	if !isAllowedImageMIME(mimeType) {
		return DispositionAttachment
	}
	if requested == DispositionAttachment {
		return DispositionAttachment
	}
	return DispositionInline
}

func normalizeListFilter(filter ListFilter) (ListFilter, error) {
	out := filter
	out.Pagination = pagination.Normalize(filter.Pagination.Page, filter.Pagination.PageSize)

	normalized, fieldErrs := validateAndNormalizeFilterFields(out)
	if len(fieldErrs) > 0 {
		return ListFilter{}, apperr.Validation(fieldErrs)
	}
	return normalized, nil
}
