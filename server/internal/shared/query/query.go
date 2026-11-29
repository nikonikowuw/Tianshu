// Package query provides domain-agnostic HTTP request/query parsing primitives shared across
// backend modules: pagination and multi-value query parsing, PostgreSQL ILIKE escaping,
// UTF-8/NUL text validation, UUID list deduplication, and three-state PATCH string decoding.
// Keep this package strictly limited to reusable request-parameter primitives without business logic.
package query

import (
	"encoding/json"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"tianshu/internal/shared/apperr"
	"tianshu/internal/shared/pagination"
)

var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

// EscapeILIKE escapes PostgreSQL LIKE/ILIKE wildcard characters using '\' as the escape character.
func EscapeILIKE(s string) string {
	return likeEscaper.Replace(s)
}

// IsValidText reports whether s is valid UTF-8 without NUL bytes.
func IsValidText(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

// DedupeUUIDs removes duplicate UUIDs while preserving first-seen order.
func DedupeUUIDs(in []uuid.UUID) []uuid.UUID {
	if len(in) == 0 {
		return make([]uuid.UUID, 0)
	}
	seen := make(map[uuid.UUID]struct{}, len(in))
	out := make([]uuid.UUID, 0, len(in))
	for _, id := range in {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

// ParseOptionalInt parses a trimmed base-10 integer, returning fallback when raw is blank.
func ParseOptionalInt(raw string, fallback int) (int, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return fallback, true
	}
	v, err := strconv.Atoi(trimmed)
	if err != nil {
		return 0, false
	}
	return v, true
}

// PaginationCodes defines module-specific error codes for invalid page and pageSize query values.
type PaginationCodes struct {
	InvalidNumber   string
	InvalidPage     string
	InvalidPageSize string
}

// ParsePagination parses and validates page and pageSize query parameters.
// When codes.InvalidNumber is empty, non-integer values report codes.InvalidPage / codes.InvalidPageSize.
func ParsePagination(rawPage, rawPageSize string, codes PaginationCodes) (int, int, []apperr.FieldError) {
	var fieldErrs []apperr.FieldError

	page, pageOK := ParseOptionalInt(rawPage, pagination.DefaultPage)
	if !pageOK {
		msg := codes.InvalidNumber
		if msg == "" {
			msg = codes.InvalidPage
		}
		fieldErrs = append(fieldErrs, apperr.FieldError{Field: "page", Message: msg})
	} else if page < pagination.DefaultPage {
		fieldErrs = append(fieldErrs, apperr.FieldError{Field: "page", Message: codes.InvalidPage})
	}

	pageSize, pageSizeOK := ParseOptionalInt(rawPageSize, pagination.DefaultPageSize)
	if !pageSizeOK {
		msg := codes.InvalidNumber
		if msg == "" {
			msg = codes.InvalidPageSize
		}
		fieldErrs = append(fieldErrs, apperr.FieldError{Field: "pageSize", Message: msg})
	} else if pageSize < pagination.MinPageSize || pageSize > pagination.MaxPageSize {
		fieldErrs = append(fieldErrs, apperr.FieldError{Field: "pageSize", Message: codes.InvalidPageSize})
	}

	return page, pageSize, fieldErrs
}

// SplitMultiValuesWithGuard splits repeated and comma-separated query values while capping
// total raw comma-delimited segments at maxRawItems to prevent unbounded query parameter expansion.
func SplitMultiValuesWithGuard(raw []string, maxRawItems int) ([]string, bool) {
	if len(raw) == 0 {
		return nil, true
	}
	if maxRawItems > 0 && len(raw) > maxRawItems {
		return nil, false
	}
	out := make([]string, 0, len(raw))
	rawSegments := 0
	for _, entry := range raw {
		for part := range strings.SplitSeq(entry, ",") {
			rawSegments++
			if maxRawItems > 0 && rawSegments > maxRawItems {
				return nil, false
			}
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				out = append(out, trimmed)
			}
		}
	}
	return out, true
}

// OptionalNullableString distinguishes an omitted JSON field from an explicit null or string value.
type OptionalNullableString struct {
	Set   bool
	Value *string
}

// UnmarshalJSON tracks field presence while preserving explicit null vs string values.
func (o *OptionalNullableString) UnmarshalJSON(data []byte) error {
	o.Set = true
	if string(data) == "null" {
		o.Value = nil
		return nil
	}
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	o.Value = &s
	return nil
}
