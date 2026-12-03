package auth

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"tianshu/internal/platform/config"
)

func TestSessionRegistryStandalone(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	st := newFakeAuthStore(func() time.Time { return now })
	reg := newSessionRegistryWithStore(st)

	userID := uuid.Must(uuid.NewV7())
	keep := uuid.Must(uuid.NewV7())
	other := uuid.Must(uuid.NewV7())
	for _, id := range []uuid.UUID{keep, other} {
		st.sessions[id] = sessionRecord{ID: id, UserID: userID, ExpiresAt: now.Add(time.Hour)}
	}

	ctx := t.Context()
	if active, err := reg.IsSessionActive(ctx, userID, keep); err != nil || !active {
		t.Fatalf("IsSessionActive(keep) = (%v, %v), want (true, nil)", active, err)
	}
	if active, err := reg.LockActiveSessionForShare(ctx, userID, uuid.Nil); err != nil || active {
		t.Fatalf("LockActiveSessionForShare(nil session) = (%v, %v), want (false, nil)", active, err)
	}
	if n, err := reg.RevokeOtherUserSessions(ctx, userID, keep); err != nil || n != 1 {
		t.Fatalf("RevokeOtherUserSessions() = (%d, %v), want (1, nil)", n, err)
	}
	if active, _ := reg.IsSessionActive(ctx, userID, other); active {
		t.Fatal("other session still active after RevokeOtherUserSessions")
	}
	if err := reg.RevokeAllUserSessions(ctx, userID); err != nil {
		t.Fatalf("RevokeAllUserSessions() = %v", err)
	}
	if active, _ := reg.LockActiveSessionForShare(ctx, userID, keep); active {
		t.Fatal("kept session still active after RevokeAllUserSessions")
	}
}

func TestServiceUsesInjectedSessionRegistry(t *testing.T) {
	now := time.Now().UTC()
	shared := newFakeAuthStore(func() time.Time { return now })
	reg := newSessionRegistryWithStore(shared)
	svc := newServiceWithStore(config.AuthConfig{}, newFakeAuthStore(func() time.Time { return now }), ServiceDeps{Sessions: reg})

	if svc.sessions != reg {
		t.Fatal("Service did not adopt the injected SessionRegistry")
	}

	userID, sessionID := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	shared.sessions[sessionID] = sessionRecord{ID: sessionID, UserID: userID, ExpiresAt: now.Add(time.Hour)}
	if active, err := svc.IsSessionActive(t.Context(), userID, sessionID); err != nil || !active {
		t.Fatalf("Service.IsSessionActive via registry = (%v, %v), want (true, nil)", active, err)
	}
}

func TestServiceBuildsDefaultSessionRegistry(t *testing.T) {
	svc := newServiceWithStore(config.AuthConfig{}, newFakeAuthStore(time.Now), ServiceDeps{})
	if svc.sessions == nil || svc.sessions.store != svc.store {
		t.Fatal("Service must default to a SessionRegistry sharing its own store")
	}
}
