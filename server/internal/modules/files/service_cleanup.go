package files

import (
	"context"
	"errors"
	"fmt"
	"time"

	"tianshu/internal/shared/apperr"
	"tianshu/internal/shared/auditlog"
)

// Delete removes a file after verifying no active user avatar references it.
// Metadata transitions to "deleting" in a transaction with an audit entry first; physical storage
// deletion runs immediately after commit, and any storage failure is retried by CleanupOrphans.
func (s *Service) Delete(ctx context.Context, input DeleteInput) error {
	var target File
	actorUsername := s.resolveUsername(ctx, input.ActorID, input.ActorUsername)

	err := s.runInTx(ctx, func(txCtx context.Context) error {
		rec, lockErr := s.store.GetFileByIDForUpdate(txCtx, input.FileID)
		if errors.Is(lockErr, errRecordNotFound) || (lockErr == nil && rec.Status != StatusReady) {
			return errFileNotFound()
		}
		if lockErr != nil {
			return apperr.Internal(fmt.Errorf("lock file for delete: %w", lockErr))
		}

		if s.avatarRef != nil {
			inUse, refErr := s.avatarRef.IsAvatarFileInUse(txCtx, rec.ID)
			if refErr != nil {
				return apperr.Internal(fmt.Errorf("check avatar reference: %w", refErr))
			}
			if inUse {
				return errFileInUse()
			}
		}

		if markErr := s.store.MarkFileStatus(txCtx, rec.ID, StatusDeleting); markErr != nil {
			return apperr.Internal(fmt.Errorf("mark file deleting: %w", markErr))
		}

		if s.audit != nil {
			if auditErr := s.audit.Record(txCtx, auditlog.Entry{
				ActorID:       cloneUUIDPtr(input.ActorID),
				ActorUsername: actorUsername,
				Action:        auditActionDelete,
				Resource:      auditResourceFile,
				ResourceID:    rec.ID.String(),
				Status:        auditStatusSuccess,
				IPAddress:     input.Meta.IPAddress,
				UserAgent:     input.Meta.UserAgent,
				Metadata: map[string]any{
					"originalName":  rec.OriginalName,
					"mimeType":      rec.MIMEType,
					"sizeBytes":     rec.SizeBytes,
					"storageDriver": rec.StorageDriver,
				},
			}); auditErr != nil {
				return apperr.Internal(fmt.Errorf("record file delete audit: %w", auditErr))
			}
		}

		target = rec
		return nil
	})
	if err != nil {
		return err
	}

	if s.storage == nil {
		return nil
	}
	log := s.ctxLog(ctx)
	drv, err := s.storage.Driver(target.StorageDriver)
	if err != nil {
		log.Warn("storage driver unavailable during delete; deferred to orphan janitor",
			"file_id", target.ID.String(),
			"storage_driver", target.StorageDriver,
			"error", err,
		)
		return nil
	}

	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultCompensationTimeout)
	defer cancel()

	if err := drv.Delete(cleanupCtx, target.ObjectKey); err != nil {
		log.Warn("storage delete failed; deferred to orphan janitor",
			"file_id", target.ID.String(),
			"storage_driver", target.StorageDriver,
			"object_key", target.ObjectKey,
			"error", err,
		)
		return nil
	}

	if _, err := s.store.DeleteFileRow(cleanupCtx, target.ID); err != nil {
		log.Warn("failed to delete finalized file row after object removal; deferred to janitor",
			"file_id", target.ID.String(),
			"error", err,
		)
	}
	return nil
}

// CleanupOrphans deletes expired pending uploads, failed rows, and pending-delete objects in bounded batches.
func (s *Service) CleanupOrphans(ctx context.Context, pendingTTL time.Duration, batchLimit int32) (int64, error) {
	if s.storage == nil {
		return 0, nil
	}
	if pendingTTL <= 0 {
		pendingTTL = defaultPendingCleanupTTL
	}
	if batchLimit <= 0 {
		batchLimit = defaultCleanupBatchSize
	}

	driverMap := s.storage.Drivers()
	driverNames := make([]string, 0, len(driverMap))
	for name := range driverMap {
		driverNames = append(driverNames, name)
	}
	if len(driverNames) == 0 {
		return 0, nil
	}

	now := s.now().UTC()
	pendingCutoff := now.Add(-pendingTTL)
	deletingCutoff := now.Add(-defaultDeletingCleanupGrace)
	candidates, err := s.store.ListCleanupCandidates(ctx, driverNames, pendingCutoff, deletingCutoff, batchLimit)
	if err != nil {
		return 0, apperr.Internal(fmt.Errorf("list file cleanup candidates: %w", err))
	}

	log := s.ctxLog(ctx)
	var cleaned int64
	for _, rec := range candidates {
		if err := ctx.Err(); err != nil {
			return cleaned, apperr.Internal(err)
		}

		// Atomically claim expired pending rows before touching storage to prevent TOCTOU deletion
		// of an upload that transitioned to ready after ListCleanupCandidates returned.
		if rec.Status == StatusPending {
			claimed, claimErr := s.store.ClaimExpiredPendingFile(ctx, rec.ID, pendingCutoff)
			if claimErr != nil {
				log.Warn("failed to claim expired pending file",
					"file_id", rec.ID.String(),
					"error", claimErr,
				)
				continue
			}
			if !claimed {
				continue
			}
		}

		drv, err := s.storage.Driver(rec.StorageDriver)
		if err != nil {
			log.Warn("skipping orphan cleanup for unconfigured storage driver",
				"file_id", rec.ID.String(),
				"storage_driver", rec.StorageDriver,
			)
			continue
		}
		if err := drv.Delete(ctx, rec.ObjectKey); err != nil {
			log.Warn("failed to delete orphan storage object",
				"file_id", rec.ID.String(),
				"storage_driver", rec.StorageDriver,
				"object_key", rec.ObjectKey,
				"error", err,
			)
			// Push failing candidates to the back of the queue to avoid head-of-line blocking.
			if touchErr := s.store.TouchCleanupCandidate(ctx, rec.ID); touchErr != nil {
				log.Warn("failed to touch cleanup candidate after storage delete failure",
					"file_id", rec.ID.String(),
					"error", touchErr,
				)
			}
			continue
		}
		deleted, err := s.store.DeleteFileRow(ctx, rec.ID)
		if err != nil {
			log.Warn("failed to delete orphan file row",
				"file_id", rec.ID.String(),
				"error", err,
			)
			if touchErr := s.store.TouchCleanupCandidate(ctx, rec.ID); touchErr != nil {
				log.Warn("failed to touch cleanup candidate after db delete failure",
					"file_id", rec.ID.String(),
					"error", touchErr,
				)
			}
			continue
		}
		if deleted {
			cleaned++
		}
	}
	return cleaned, nil
}
