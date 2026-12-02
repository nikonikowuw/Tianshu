package files

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"tianshu/internal/shared/apperr"
)

func TestAvatarGatewayStandalone(t *testing.T) {
	st := newFakeFileStore()
	owner := uuid.Must(uuid.NewV7())
	avatar := File{
		ID:         uuid.Must(uuid.NewV7()),
		ObjectKey:  "avatars/2026/01/a.png",
		MIMEType:   "image/png",
		Status:     StatusReady,
		UploaderID: &owner,
	}
	st.rows[avatar.ID] = avatar

	issuer := newSignedURLIssuer(ServiceConfig{
		SignedURLSecret:     "test-secret-key-at-least-32-bytes",
		SignedURLTTL:        time.Minute,
		SignedURLPathPrefix: "/api/v1/files/signed/",
	})
	gw := newAvatarGatewayWithStore(st, issuer)
	ctx := t.Context()

	if err := gw.ValidateAndLockAvatarFile(ctx, avatar.ID, owner); err != nil {
		t.Fatalf("ValidateAndLockAvatarFile(owner) = %v, want nil", err)
	}
	err := gw.ValidateAndLockAvatarFile(ctx, avatar.ID, uuid.Must(uuid.NewV7()))
	if appErr, ok := apperr.As(err); !ok || appErr.Code != ErrCodeNotFound {
		t.Fatalf("ValidateAndLockAvatarFile(foreign) = %v, want %s", err, ErrCodeNotFound)
	}

	url, err := gw.SignAvatarURL(ctx, avatar.ID)
	if err != nil || !strings.HasPrefix(url, "/api/v1/files/signed/") {
		t.Fatalf("SignAvatarURL() = (%q, %v), want signed prefix", url, err)
	}
	token := strings.TrimPrefix(url, "/api/v1/files/signed/")
	fileID, disp, err := issuer.signer.Verify(token, time.Now())
	if err != nil || fileID != avatar.ID || disp != DispositionInline {
		t.Fatalf("Verify(token) = (%s, %q, %v), want (%s, inline, nil)", fileID, disp, err, avatar.ID)
	}

	if url, err := gw.SignAvatarURL(ctx, uuid.Nil); err != nil || url != "" {
		t.Fatalf("SignAvatarURL(nil) = (%q, %v), want empty", url, err)
	}
	if _, err := gw.SignAvatarURL(ctx, uuid.Must(uuid.NewV7())); err == nil {
		t.Fatal("SignAvatarURL(missing) = nil error, want not found")
	}
}

func TestServiceAvatarGatewayInjection(t *testing.T) {
	cfg := ServiceConfig{SignedURLSecret: "test-secret-key-at-least-32-bytes"}
	st := newFakeFileStore()

	shared := newAvatarGatewayWithStore(st, newSignedURLIssuer(cfg))
	if svc := newServiceWithStore(st, nil, cfg, ServiceDeps{Avatars: shared}); svc.avatars != shared {
		t.Fatal("Service did not adopt the injected AvatarGateway")
	}

	svc := newServiceWithStore(st, nil, cfg, ServiceDeps{})
	if svc.avatars == nil || svc.avatars.store != svc.store {
		t.Fatal("Service must default to an AvatarGateway sharing its own store")
	}
}
