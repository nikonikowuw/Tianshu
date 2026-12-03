package files

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"tianshu/internal/shared/apperr"
)

// AvatarGateway validates/locks avatar files and mints short-lived inline URLs.
// It depends only on the files store and URL signer (never on identity), so internal/app can
// construct it before identity.Service and inject it into identity and auth without creating a
// runtime cycle with files.Service. All methods participate in the caller's transaction via ctx.
type AvatarGateway struct {
	store  store
	issuer signedURLIssuer
	now    func() time.Time
}

// NewAvatarGateway creates a PostgreSQL-backed AvatarGateway. Only the signed URL fields of cfg are used;
// pass the same ServiceConfig as files.NewService so both mint identical URLs.
func NewAvatarGateway(pool *pgxpool.Pool, cfg ServiceConfig) *AvatarGateway {
	return newAvatarGatewayWithStore(newStore(pool), newSignedURLIssuer(cfg))
}

func newAvatarGatewayWithStore(s store, issuer signedURLIssuer) *AvatarGateway {
	return &AvatarGateway{store: s, issuer: issuer, now: time.Now}
}

// ValidateAndLockAvatarFile acquires a FOR SHARE row lock on fileID within the caller's
// transaction and verifies that it is a ready avatar image uploaded by ownerID.
func (g *AvatarGateway) ValidateAndLockAvatarFile(ctx context.Context, fileID, ownerID uuid.UUID) error {
	if fileID == uuid.Nil || ownerID == uuid.Nil {
		return errFileNotFound()
	}
	rec, err := g.store.GetFileByIDForShare(ctx, fileID)
	if errors.Is(err, errRecordNotFound) {
		return errFileNotFound()
	}
	if err != nil {
		return apperr.Internal(fmt.Errorf("lock avatar file %s: %w", fileID, err))
	}
	if rec.Status != StatusReady ||
		!isAllowedImageMIME(rec.MIMEType) ||
		!strings.HasPrefix(rec.ObjectKey, "avatars/") ||
		rec.UploaderID == nil ||
		*rec.UploaderID != ownerID {
		return errFileNotFound()
	}
	return nil
}

// SignAvatarURL mints a short-lived inline signed URL path for a ready avatar file.
func (g *AvatarGateway) SignAvatarURL(ctx context.Context, fileID uuid.UUID) (string, error) {
	return g.signAvatarURLAt(ctx, fileID, g.now())
}

func (g *AvatarGateway) signAvatarURLAt(ctx context.Context, fileID uuid.UUID, now time.Time) (string, error) {
	if fileID == uuid.Nil {
		return "", nil
	}
	rec, err := g.store.GetReadyFileByID(ctx, fileID)
	if errors.Is(err, errRecordNotFound) {
		return "", errFileNotFound()
	}
	if err != nil {
		return "", apperr.Internal(fmt.Errorf("get file for signed url: %w", err))
	}
	res, err := g.issuer.issue(rec, DispositionInline, now)
	if err != nil {
		return "", err
	}
	return res.URL, nil
}
