package files

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"tianshu/internal/platform/database"
	"tianshu/internal/platform/logger"
	"tianshu/internal/platform/storage"
	"tianshu/internal/shared/apperr"
	"tianshu/internal/shared/auditlog"
	"tianshu/internal/shared/authctx"
)

const (
	defaultSignedURLPathPrefix = "/api/v1/files/signed/"

	defaultMaxFileSizeBytes     = int64(10 << 20)
	defaultMaxAvatarSizeBytes   = int64(2 << 20)
	defaultSignedURLTTL         = 5 * time.Minute
	defaultCleanupBatchSize     = int32(100)
	defaultPendingCleanupTTL    = 15 * time.Minute
	defaultDeletingCleanupGrace = time.Minute
	defaultCompensationTimeout  = 10 * time.Second

	auditResourceFile       = "file"
	auditActionUpload       = "file.upload"
	auditActionUploadAvatar = "file.upload_avatar"
	auditActionDelete       = "file.delete"
	auditStatusSuccess      = "success"
)

// ServiceConfig configures file size limits, upload rate limit, extra allowed MIME types, and signed URL parameters.
type ServiceConfig struct {
	MaxFileSizeBytes    int64
	MaxAvatarSizeBytes  int64
	UploadRateLimit     int
	AllowedMIMETypes    []string
	SignedURLSecret     string
	SignedURLTTL        time.Duration
	SignedURLPathPrefix string
}

// Service orchestrates file validation, multi-driver storage persistence, signed URLs, and orphan cleanup.
type Service struct {
	store               store
	storage             *storage.Registry
	tx                  TxRunner
	audit               auditlog.Recorder
	log                 *slog.Logger
	issuer              signedURLIssuer
	maxFileSizeBytes    int64
	maxAvatarSizeBytes  int64
	uploadRateLimitPerM int
	allowedMIMETypes    map[string]mimeRule
	allowedExtensions   []string
	now                 func() time.Time
}

// NewService constructs a PostgreSQL-backed files Service.
func NewService(
	pool *pgxpool.Pool,
	reg *storage.Registry,
	cfg ServiceConfig,
	deps ...ServiceDeps,
) *Service {
	var d ServiceDeps
	if len(deps) > 0 {
		d = deps[0]
	}
	if pool != nil && d.Tx == nil {
		d.Tx = database.NewTxManager(pool)
	}
	return newServiceWithStore(newStore(pool), reg, cfg, d)
}

func newServiceWithStore(
	s store,
	reg *storage.Registry,
	cfg ServiceConfig,
	deps ServiceDeps,
) *Service {
	maxFile := cfg.MaxFileSizeBytes
	if maxFile <= 0 {
		maxFile = defaultMaxFileSizeBytes
	}
	maxAvatar := cfg.MaxAvatarSizeBytes
	if maxAvatar <= 0 {
		maxAvatar = defaultMaxAvatarSizeBytes
	}
	uploadRateLimit := cfg.UploadRateLimit
	if uploadRateLimit < 1 {
		uploadRateLimit = uploadRateLimitPerMinute
	}
	log := deps.Log
	if log == nil {
		log = slog.Default()
	}

	allowedMIMETypes := buildAllowedMIMEMap(cfg.AllowedMIMETypes)
	return &Service{
		store:               s,
		storage:             reg,
		tx:                  deps.Tx,
		audit:               deps.Audit,
		log:                 log,
		issuer:              newSignedURLIssuer(cfg),
		maxFileSizeBytes:    maxFile,
		maxAvatarSizeBytes:  maxAvatar,
		uploadRateLimitPerM: uploadRateLimit,
		allowedMIMETypes:    allowedMIMETypes,
		allowedExtensions:   buildAllowedExtensions(allowedMIMETypes),
		now:                 time.Now,
	}
}

func (s *Service) uploadRateLimit() int {
	if s.uploadRateLimitPerM < 1 {
		return uploadRateLimitPerMinute
	}
	return s.uploadRateLimitPerM
}

func normalizeSignedURLPathPrefix(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return defaultSignedURLPathPrefix
	}
	if !strings.HasPrefix(trimmed, "/") {
		trimmed = "/" + trimmed
	}
	return strings.TrimRight(trimmed, "/") + "/"
}

// MaxFileSizeBytes returns the configured general upload byte limit.
func (s *Service) MaxFileSizeBytes() int64 {
	return s.maxFileSizeBytes
}

// MaxAvatarSizeBytes returns the configured avatar upload byte limit.
func (s *Service) MaxAvatarSizeBytes() int64 {
	return s.maxAvatarSizeBytes
}

// UploadPolicy returns the configured limits and accepted extensions for client pre-checks.
func (s *Service) UploadPolicy() UploadPolicy {
	return UploadPolicy{
		MaxFileSizeBytes:   s.maxFileSizeBytes,
		MaxAvatarSizeBytes: s.maxAvatarSizeBytes,
		AllowedExtensions:  slices.Clone(s.allowedExtensions),
	}
}

// Upload validates, sniffs, hashes, and persists a general file using a pending->ready two-phase write.
func (s *Service) Upload(ctx context.Context, input UploadInput) (File, error) {
	prepared, err := prepareGeneralUpload(input.Filename, input.Reader, s.maxFileSizeBytes, s.allowedMIMETypes)
	if err != nil {
		var appErr *apperr.Error
		if errors.As(err, &appErr) {
			return File{}, appErr
		}
		return File{}, apperr.Internal(err)
	}
	defer prepared.Close()

	return s.persistPreparedUpload(ctx, prepared, PurposeGeneral, "", auditActionUpload, input.UploaderID, input.UploaderUsername, input.Meta)
}

// UploadAvatar validates an image, strips EXIF via pure-Go re-encoding (<=512px PNG), and stores it as an avatar asset.
func (s *Service) UploadAvatar(ctx context.Context, input UploadInput) (File, error) {
	if input.UploaderID == nil || *input.UploaderID == uuid.Nil {
		return File{}, apperr.Unauthorized(apperr.CodeUnauthorized)
	}

	prepared, err := prepareAvatarUpload(input.Filename, input.Reader, s.maxAvatarSizeBytes)
	if err != nil {
		var appErr *apperr.Error
		if errors.As(err, &appErr) {
			return File{}, appErr
		}
		return File{}, apperr.Internal(err)
	}
	defer prepared.Close()

	return s.persistPreparedUpload(ctx, prepared, PurposeAvatar, "avatars", auditActionUploadAvatar, input.UploaderID, input.UploaderUsername, input.Meta)
}

// ValidateAndLockAvatarFile acquires a FOR SHARE row lock on fileID within the caller's
// transaction and verifies that it is a ready avatar asset uploaded by ownerID.
func (s *Service) ValidateAndLockAvatarFile(ctx context.Context, fileID, ownerID uuid.UUID) error {
	if fileID == uuid.Nil || ownerID == uuid.Nil {
		return errFileNotFound()
	}
	rec, err := s.store.GetFileByIDForShare(ctx, fileID)
	if errors.Is(err, errRecordNotFound) {
		return errFileNotFound()
	}
	if err != nil {
		return apperr.Internal(fmt.Errorf("lock avatar file %s: %w", fileID, err))
	}
	if rec.Purpose != PurposeAvatar ||
		rec.Status != StatusReady ||
		!isAllowedImageMIME(rec.MIMEType) ||
		!strings.HasPrefix(rec.ObjectKey, "avatars/") ||
		rec.UploaderID == nil ||
		*rec.UploaderID != ownerID {
		return errFileNotFound()
	}
	return nil
}

// SignAvatarURL mints a short-lived inline signed URL path for a ready avatar asset.
func (s *Service) SignAvatarURL(ctx context.Context, fileID uuid.UUID) (string, error) {
	if fileID == uuid.Nil {
		return "", nil
	}
	rec, err := s.store.GetReadyAvatarFileByID(ctx, fileID)
	if errors.Is(err, errRecordNotFound) {
		return "", errFileNotFound()
	}
	if err != nil {
		return "", apperr.Internal(fmt.Errorf("get avatar file for signed url: %w", err))
	}
	res, err := s.issuer.issue(rec, DispositionInline, s.now())
	if err != nil {
		return "", err
	}
	return res.URL, nil
}

// ScheduleAvatarDelete marks a superseded ready avatar asset as deleting within the caller's
// transaction so the orphan janitor removes its storage object and metadata row asynchronously.
func (s *Service) ScheduleAvatarDelete(ctx context.Context, fileID uuid.UUID) error {
	if fileID == uuid.Nil {
		return nil
	}
	if _, err := s.store.MarkAvatarDeleting(ctx, fileID); err != nil {
		return apperr.Internal(fmt.Errorf("mark avatar file %s deleting: %w", fileID, err))
	}
	return nil
}

func (s *Service) persistPreparedUpload(
	ctx context.Context,
	prepared *preparedUpload,
	purpose string,
	keyPrefix string,
	auditAction string,
	uploaderID *uuid.UUID,
	uploaderUsername string,
	meta RequestMeta,
) (File, error) {
	if s.storage == nil || s.storage.Default() == nil {
		return File{}, errStorageUnavailable(errors.New("default storage driver is nil"))
	}

	id, err := uuid.NewV7()
	if err != nil {
		return File{}, apperr.Internal(fmt.Errorf("generate file uuid: %w", err))
	}

	datePrefix := s.now().UTC().Format("2006/01")
	objectKey := datePrefix + "/" + id.String() + prepared.ext
	if keyPrefix != "" {
		objectKey = keyPrefix + "/" + objectKey
	}

	actorUsername := resolveUsername(ctx, uploaderID, uploaderUsername)
	activeStore := s.storage.Default()
	pending := File{
		ID:               id,
		UploaderID:       cloneUUIDPtr(uploaderID),
		UploaderUsername: actorUsername,
		Purpose:          purpose,
		StorageDriver:    activeStore.Driver(),
		ObjectKey:        objectKey,
		OriginalName:     prepared.originalName,
		MIMEType:         prepared.mimeType,
		SizeBytes:        prepared.sizeBytes,
		SHA256:           prepared.sha256,
		Status:           StatusPending,
	}

	// Phase 1: persist pending metadata row before writing binary bytes so failed writes stay trackable.
	if _, err := s.store.InsertPendingFile(ctx, pending); err != nil {
		return File{}, apperr.Internal(fmt.Errorf("insert pending file: %w", err))
	}

	// Phase 2: write binary payload to the active storage driver.
	if _, err := activeStore.Put(ctx, objectKey, prepared.file); err != nil {
		s.compensateFailedUpload(ctx, activeStore, id, objectKey)
		return File{}, storageOperationError("put file object", err, false)
	}

	// Phase 3: promote status to ready and record audit atomically.
	var ready File
	err = s.runInTx(ctx, func(txCtx context.Context) error {
		var markErr error
		ready, markErr = s.store.MarkFileReady(txCtx, id)
		if markErr != nil {
			return apperr.Internal(fmt.Errorf("mark file ready: %w", markErr))
		}
		if s.audit != nil {
			if auditErr := s.audit.Record(txCtx, auditlog.Entry{
				ActorID:       cloneUUIDPtr(uploaderID),
				ActorUsername: actorUsername,
				Action:        auditAction,
				Resource:      auditResourceFile,
				ResourceID:    id.String(),
				Status:        auditStatusSuccess,
				IPAddress:     meta.IPAddress,
				UserAgent:     meta.UserAgent,
				Metadata: map[string]any{
					"originalName":  ready.OriginalName,
					"mimeType":      ready.MIMEType,
					"sizeBytes":     ready.SizeBytes,
					"storageDriver": ready.StorageDriver,
					"sha256":        ready.SHA256,
				},
			}); auditErr != nil {
				return apperr.Internal(fmt.Errorf("record file upload audit: %w", auditErr))
			}
		}
		return nil
	})
	if err != nil {
		s.compensateFailedUpload(ctx, activeStore, id, objectKey)
		return File{}, err
	}

	if uploaderID != nil && *uploaderID != uuid.Nil && ready.Uploader == nil {
		ready.Uploader = &UploaderRef{
			ID:       *uploaderID,
			Username: actorUsername,
		}
	}
	return ready, nil
}

func (s *Service) compensateFailedUpload(ctx context.Context, drv storage.Storage, fileID uuid.UUID, objectKey string) {
	compCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultCompensationTimeout)
	defer cancel()

	log := s.ctxLog(ctx)
	if err := drv.Delete(compCtx, objectKey); err != nil {
		log.Warn("failed to delete orphan object during upload compensation",
			"file_id", fileID.String(),
			"storage_driver", drv.Driver(),
			"object_key", objectKey,
			"error", err,
		)
	}
	if err := s.store.MarkFileStatus(compCtx, fileID, StatusFailed); err != nil {
		log.Warn("failed to mark file status failed during upload compensation",
			"file_id", fileID.String(),
			"error", err,
		)
	}
}

// storageOperationError classifies driver failures so infrastructure outages surface as the
// documented 503 FILES_STORAGE_UNAVAILABLE instead of an opaque internal error.
func storageOperationError(operation string, err error, notFoundAs404 bool) *apperr.Error {
	wrapped := fmt.Errorf("%s: %w", operation, err)
	switch {
	case notFoundAs404 && errors.Is(err, storage.ErrNotFound):
		return errFileNotFound()
	case errors.Is(err, storage.ErrInvalidKey):
		return apperr.Internal(wrapped)
	case errors.Is(err, context.Canceled):
		return apperr.Internal(wrapped)
	default:
		return errStorageUnavailable(wrapped)
	}
}

func (s *Service) ctxLog(ctx context.Context) *slog.Logger {
	return logger.FromContext(ctx, s.log)
}

func (s *Service) runInTx(ctx context.Context, fn func(ctx context.Context) error) error {
	if s.tx == nil {
		return apperr.Internal(errors.New("files service: tx runner not configured"))
	}
	err := s.tx.WithinTx(ctx, fn)
	if err != nil {
		if appErr, ok := apperr.As(err); ok {
			return appErr
		}
		return apperr.Internal(err)
	}
	return nil
}

func resolveUsername(ctx context.Context, userID *uuid.UUID, explicit string) string {
	if trimmed := strings.TrimSpace(explicit); trimmed != "" {
		return trimmed
	}
	if userID == nil || *userID == uuid.Nil {
		return ""
	}
	if id, ok := authctx.IdentityFromContext(ctx); ok && id.UserID == *userID && strings.TrimSpace(id.Username) != "" {
		return strings.TrimSpace(id.Username)
	}
	return ""
}

func cloneUUIDPtr(id *uuid.UUID) *uuid.UUID {
	if id == nil || *id == uuid.Nil {
		return nil
	}
	copied := *id
	return &copied
}
