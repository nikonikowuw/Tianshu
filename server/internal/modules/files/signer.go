package files

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"tianshu/internal/shared/apperr"
)

const (
	signerDomainLabel     = "tianshu:files:signed-url:v1"
	minSignedURLSecretLen = 32
)

type signedPayload struct {
	FileID      string `json:"fid"`
	Disposition string `json:"disp"`
	ExpiresAt   int64  `json:"exp"`
}

type urlSigner struct {
	key []byte
}

func newURLSigner(secret string) *urlSigner {
	trimmed := strings.TrimSpace(secret)
	if len(trimmed) < minSignedURLSecretLen {
		return &urlSigner{}
	}
	mac := hmac.New(sha256.New, []byte(trimmed))
	_, _ = mac.Write([]byte(signerDomainLabel))
	return &urlSigner{key: mac.Sum(nil)}
}

func (s *urlSigner) Sign(fileID uuid.UUID, disposition string, expiresAt time.Time) (string, error) {
	if len(s.key) == 0 {
		return "", errors.New("signed url signer key is not configured")
	}
	raw, err := json.Marshal(signedPayload{
		FileID:      fileID.String(),
		Disposition: disposition,
		ExpiresAt:   expiresAt.UTC().Unix(),
	})
	if err != nil {
		return "", err
	}
	encodedPayload := base64.RawURLEncoding.EncodeToString(raw)
	sig := s.computeMAC(encodedPayload)
	return encodedPayload + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

func (s *urlSigner) Verify(token string, now time.Time) (uuid.UUID, string, error) {
	if len(s.key) == 0 {
		return uuid.Nil, "", errInvalidSignedURL()
	}
	encodedPayload, encodedSig, ok := strings.Cut(strings.TrimSpace(token), ".")
	if !ok || encodedPayload == "" || encodedSig == "" || strings.Contains(encodedSig, ".") {
		return uuid.Nil, "", errInvalidSignedURL()
	}

	gotSig, err := base64.RawURLEncoding.DecodeString(encodedSig)
	if err != nil {
		return uuid.Nil, "", errInvalidSignedURL()
	}
	expectedSig := s.computeMAC(encodedPayload)
	if !hmac.Equal(gotSig, expectedSig) {
		return uuid.Nil, "", errInvalidSignedURL()
	}

	rawPayload, err := base64.RawURLEncoding.DecodeString(encodedPayload)
	if err != nil {
		return uuid.Nil, "", errInvalidSignedURL()
	}
	var payload signedPayload
	if err := json.Unmarshal(rawPayload, &payload); err != nil {
		return uuid.Nil, "", errInvalidSignedURL()
	}
	if payload.ExpiresAt <= 0 || now.UTC().Unix() > payload.ExpiresAt {
		return uuid.Nil, "", errInvalidSignedURL()
	}
	fileID, err := uuid.Parse(payload.FileID)
	if err != nil || fileID == uuid.Nil {
		return uuid.Nil, "", errInvalidSignedURL()
	}
	if payload.Disposition != DispositionInline && payload.Disposition != DispositionAttachment {
		return uuid.Nil, "", errInvalidSignedURL()
	}
	return fileID, payload.Disposition, nil
}

func (s *urlSigner) computeMAC(encodedPayload string) []byte {
	mac := hmac.New(sha256.New, s.key)
	_, _ = mac.Write([]byte(encodedPayload))
	return mac.Sum(nil)
}

// signedURLIssuer turns a ready file record into a short-lived signed URL path. It is shared by
// Service and AvatarGateway so signing rules (disposition, TTL, path prefix) have one implementation.
type signedURLIssuer struct {
	signer     *urlSigner
	ttl        time.Duration
	pathPrefix string
}

func newSignedURLIssuer(cfg ServiceConfig) signedURLIssuer {
	ttl := cfg.SignedURLTTL
	if ttl <= 0 {
		ttl = defaultSignedURLTTL
	}
	return signedURLIssuer{
		signer:     newURLSigner(cfg.SignedURLSecret),
		ttl:        ttl,
		pathPrefix: normalizeSignedURLPathPrefix(cfg.SignedURLPathPrefix),
	}
}

// issue signs rec with the effective disposition derived from its MIME type and the requested one.
func (i signedURLIssuer) issue(rec File, requestedDisposition string, now time.Time) (SignedURLResult, error) {
	effective := effectiveDisposition(rec.MIMEType, requestedDisposition)
	expiresAt := now.UTC().Add(i.ttl)
	token, err := i.signer.Sign(rec.ID, effective, expiresAt)
	if err != nil {
		return SignedURLResult{}, apperr.Internal(fmt.Errorf("sign file url: %w", err))
	}
	return SignedURLResult{
		URL:       i.pathPrefix + token,
		ExpiresAt: expiresAt,
	}, nil
}
