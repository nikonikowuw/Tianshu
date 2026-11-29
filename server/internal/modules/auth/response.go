package auth

import (
	"time"

	"github.com/google/uuid"
)

type authUserResponse struct {
	ID           string  `json:"id"`
	Username     string  `json:"username"`
	Email        string  `json:"email"`
	DisplayName  string  `json:"displayName"`
	AvatarFileID *string `json:"avatarFileId"`
	AvatarURL    *string `json:"avatarUrl"`
}

type loginResponse struct {
	AccessToken string           `json:"accessToken"`
	ExpiresAt   string           `json:"expiresAt"`
	User        authUserResponse `json:"user"`
	Roles       []string         `json:"roles"`
	Permissions []string         `json:"permissions"`
}

type refreshResponse struct {
	AccessToken string `json:"accessToken"`
	ExpiresAt   string `json:"expiresAt"`
}

type meResponse struct {
	User        authUserResponse `json:"user"`
	Roles       []string         `json:"roles"`
	Permissions []string         `json:"permissions"`
}

type sessionResponse struct {
	ID         string `json:"id"`
	IPAddress  string `json:"ipAddress"`
	UserAgent  string `json:"userAgent"`
	IsCurrent  bool   `json:"isCurrent"`
	LastUsedAt string `json:"lastUsedAt"`
	CreatedAt  string `json:"createdAt"`
	ExpiresAt  string `json:"expiresAt"`
}

type sessionsListResponse struct {
	Items []sessionResponse `json:"items"`
}

type revokeOtherSessionsResponse struct {
	RevokedSessions int64 `json:"revokedSessions"`
}

func toAuthUserResponse(u User) authUserResponse {
	var avatarFileID *string
	if u.AvatarFileID != nil && *u.AvatarFileID != uuid.Nil {
		s := u.AvatarFileID.String()
		avatarFileID = &s
	}
	return authUserResponse{
		ID:           u.ID.String(),
		Username:     u.Username,
		Email:        u.Email,
		DisplayName:  u.DisplayName,
		AvatarFileID: avatarFileID,
		AvatarURL:    u.AvatarURL,
	}
}

func toLoginResponse(res LoginResult) loginResponse {
	return loginResponse{
		AccessToken: res.AccessToken,
		ExpiresAt:   res.ExpiresAt.UTC().Format(time.RFC3339),
		User:        toAuthUserResponse(res.User),
		Roles:       nonNilStrings(res.Roles),
		Permissions: nonNilStrings(res.Permissions),
	}
}

func toRefreshResponse(res RefreshResult) refreshResponse {
	return refreshResponse{
		AccessToken: res.AccessToken,
		ExpiresAt:   res.ExpiresAt.UTC().Format(time.RFC3339),
	}
}

func toMeResponse(res MeResult) meResponse {
	return meResponse{
		User:        toAuthUserResponse(res.User),
		Roles:       nonNilStrings(res.Roles),
		Permissions: nonNilStrings(res.Permissions),
	}
}

func toSessionsListResponse(sessions []ActiveSession) sessionsListResponse {
	items := make([]sessionResponse, 0, len(sessions))
	for _, s := range sessions {
		items = append(items, sessionResponse{
			ID:         s.ID.String(),
			IPAddress:  s.IPAddress,
			UserAgent:  s.UserAgent,
			IsCurrent:  s.IsCurrent,
			LastUsedAt: s.LastUsedAt.UTC().Format(time.RFC3339),
			CreatedAt:  s.CreatedAt.UTC().Format(time.RFC3339),
			ExpiresAt:  s.ExpiresAt.UTC().Format(time.RFC3339),
		})
	}
	return sessionsListResponse{Items: items}
}
