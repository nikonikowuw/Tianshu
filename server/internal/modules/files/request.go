package files

import (
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"

	"tianshu/internal/platform/storage"
	"tianshu/internal/shared/apperr"
	"tianshu/internal/shared/pagination"
	"tianshu/internal/shared/query"
)

const (
	maxSearchQueryLen      = 100
	maxMultiFilterLen      = 20
	maxMultiFilterRawItems = 100
	maxMIMETypeFilterLen   = 128
)

type createSignedURLRequest struct {
	Disposition string `json:"disposition"`
}

func parseListFilter(c *gin.Context) (ListFilter, error) {
	var fieldErrs []apperr.FieldError

	page, pageSize, pageErrs := query.ParsePagination(c.Query("page"), c.Query("pageSize"), query.PaginationCodes{
		InvalidPage:     ErrCodeInvalidPage,
		InvalidPageSize: ErrCodeInvalidPageSize,
	})
	fieldErrs = append(fieldErrs, pageErrs...)

	categories, catOK := query.SplitMultiValuesWithGuard(c.QueryArray("category"), maxMultiFilterRawItems)
	if !catOK {
		fieldErrs = append(fieldErrs, apperr.FieldError{Field: "category", Message: ErrCodeInvalidCategory})
	}
	mimeTypes, mimeOK := query.SplitMultiValuesWithGuard(c.QueryArray("mimeType"), maxMultiFilterRawItems)
	if !mimeOK {
		fieldErrs = append(fieldErrs, apperr.FieldError{Field: "mimeType", Message: ErrCodeTooManyMIMEFilters})
	}
	drivers, drvOK := query.SplitMultiValuesWithGuard(c.QueryArray("driver"), maxMultiFilterRawItems)
	if !drvOK {
		fieldErrs = append(fieldErrs, apperr.FieldError{Field: "driver", Message: ErrCodeInvalidDriver})
	}

	raw := ListFilter{
		Pagination: pagination.Normalize(page, pageSize),
		Q:          c.Query("q"),
		Categories: categories,
		MIMETypes:  mimeTypes,
		Drivers:    drivers,
		Sort:       c.Query("sort"),
		Order:      c.Query("order"),
	}

	normalized, filterErrs := validateAndNormalizeFilterFields(raw)
	fieldErrs = append(fieldErrs, filterErrs...)
	if len(fieldErrs) > 0 {
		return ListFilter{}, apperr.Validation(fieldErrs)
	}
	return normalized, nil
}

func validateAndNormalizeFilterFields(filter ListFilter) (ListFilter, []apperr.FieldError) {
	var fieldErrs []apperr.FieldError
	out := filter

	out.Q = strings.TrimSpace(filter.Q)
	if !query.IsValidText(out.Q) {
		fieldErrs = append(fieldErrs, apperr.FieldError{Field: "q", Message: apperr.FieldDefault})
	} else if utf8.RuneCountInString(out.Q) > maxSearchQueryLen {
		fieldErrs = append(fieldErrs, apperr.FieldError{Field: "q", Message: ErrCodeQueryTooLong})
	}

	out.Categories = normalizeMultiValues(filter.Categories)
	for _, cat := range out.Categories {
		if cat != CategoryImage && cat != CategoryDocument {
			fieldErrs = append(fieldErrs, apperr.FieldError{Field: "category", Message: ErrCodeInvalidCategory})
			break
		}
	}

	out.Drivers = normalizeMultiValues(filter.Drivers)
	for _, drv := range out.Drivers {
		if drv != storage.DriverLocal && drv != storage.DriverS3 {
			fieldErrs = append(fieldErrs, apperr.FieldError{Field: "driver", Message: ErrCodeInvalidDriver})
			break
		}
	}

	out.MIMETypes = normalizeMultiValues(filter.MIMETypes)
	if len(out.MIMETypes) > maxMultiFilterLen {
		fieldErrs = append(fieldErrs, apperr.FieldError{Field: "mimeType", Message: ErrCodeTooManyMIMEFilters})
	} else {
		for _, mt := range out.MIMETypes {
			if !query.IsValidText(mt) || utf8.RuneCountInString(mt) > maxMIMETypeFilterLen {
				fieldErrs = append(fieldErrs, apperr.FieldError{Field: "mimeType", Message: apperr.FieldDefault})
				break
			}
		}
	}

	sortBy := strings.TrimSpace(filter.Sort)
	if sortBy == "" {
		sortBy = SortCreatedAt
	}
	if sortBy != SortCreatedAt && sortBy != SortOriginalName && sortBy != SortSizeBytes {
		fieldErrs = append(fieldErrs, apperr.FieldError{Field: "sort", Message: apperr.FieldOneOf})
	} else {
		out.Sort = sortBy
	}

	order := strings.ToLower(strings.TrimSpace(filter.Order))
	if order == "" {
		order = OrderDesc
	}
	if order != OrderAsc && order != OrderDesc {
		fieldErrs = append(fieldErrs, apperr.FieldError{Field: "order", Message: apperr.FieldOneOf})
	} else {
		out.Order = order
	}

	return out, fieldErrs
}

func normalizeMultiValues(rawValues []string) []string {
	if len(rawValues) == 0 {
		return nil
	}
	out := make([]string, 0, len(rawValues))
	seen := make(map[string]struct{}, len(rawValues))
	for _, part := range rawValues {
		norm := strings.ToLower(strings.TrimSpace(part))
		if norm == "" {
			continue
		}
		if _, exists := seen[norm]; exists {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	return out
}
