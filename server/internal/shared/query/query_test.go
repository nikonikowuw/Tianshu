package query_test

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/google/uuid"

	"tianshu/internal/shared/query"
)

func TestEscapeILIKEAndTextValidation(t *testing.T) {
	if got := query.EscapeILIKE(`100%_a\b`); got != `100\%\_a\\b` {
		t.Fatalf("EscapeILIKE() = %q", got)
	}
	if !query.IsValidText("hello") || query.IsValidText("bad\x00text") || query.IsValidText("\xff") {
		t.Fatal("unexpected IsValidText behavior")
	}
}

func TestDedupeUUIDs(t *testing.T) {
	id1 := uuid.New()
	id2 := uuid.New()
	got := query.DedupeUUIDs([]uuid.UUID{id1, id2, id1})
	if !slices.Equal(got, []uuid.UUID{id1, id2}) {
		t.Fatalf("DedupeUUIDs() = %v", got)
	}
	if empty := query.DedupeUUIDs(nil); empty == nil || len(empty) != 0 {
		t.Fatalf("DedupeUUIDs(nil) = %#v, want non-nil empty slice", empty)
	}
}

func TestParsePagination(t *testing.T) {
	codes := query.PaginationCodes{
		InvalidNumber:   "INVALID_NUM",
		InvalidPage:     "INVALID_PAGE",
		InvalidPageSize: "INVALID_SIZE",
	}
	fallbackCodes := query.PaginationCodes{InvalidPage: "P_ERR", InvalidPageSize: "S_ERR"}

	cases := []struct {
		name      string
		rawPage   string
		rawSize   string
		codes     query.PaginationCodes
		wantPage  int
		wantSize  int
		wantField []string
		wantMsg   []string
	}{
		{
			name:     "blank uses defaults",
			rawPage:  "",
			rawSize:  "",
			codes:    codes,
			wantPage: 1,
			wantSize: 20,
		},
		{
			name:     "valid lower and upper boundaries with whitespace",
			rawPage:  " 1 ",
			rawSize:  " 10 ",
			codes:    codes,
			wantPage: 1,
			wantSize: 10,
		},
		{
			name:     "valid max page size boundary",
			rawPage:  "2",
			rawSize:  "100",
			codes:    codes,
			wantPage: 2,
			wantSize: 100,
		},
		{
			name:      "page zero and pageSize above max rejected",
			rawPage:   "0",
			rawSize:   "101",
			codes:     codes,
			wantField: []string{"page", "pageSize"},
			wantMsg:   []string{"INVALID_PAGE", "INVALID_SIZE"},
		},
		{
			name:      "negative page and pageSize below min rejected",
			rawPage:   "-1",
			rawSize:   "9",
			codes:     codes,
			wantField: []string{"page", "pageSize"},
			wantMsg:   []string{"INVALID_PAGE", "INVALID_SIZE"},
		},
		{
			name:      "non-numeric page with below-min pageSize uses InvalidNumber",
			rawPage:   "abc",
			rawSize:   "5",
			codes:     codes,
			wantField: []string{"page", "pageSize"},
			wantMsg:   []string{"INVALID_NUM", "INVALID_SIZE"},
		},
		{
			name:      "non-numeric values fall back to page/pageSize codes when InvalidNumber empty",
			rawPage:   "abc",
			rawSize:   "xyz",
			codes:     fallbackCodes,
			wantField: []string{"page", "pageSize"},
			wantMsg:   []string{"P_ERR", "S_ERR"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			page, size, errs := query.ParsePagination(tc.rawPage, tc.rawSize, tc.codes)
			if len(errs) != len(tc.wantField) {
				t.Fatalf("ParsePagination(%q, %q) errs = %+v, want %d errors", tc.rawPage, tc.rawSize, errs, len(tc.wantField))
			}
			for i := range errs {
				if errs[i].Field != tc.wantField[i] || errs[i].Message != tc.wantMsg[i] {
					t.Fatalf("err[%d] = %+v, want field=%q msg=%q", i, errs[i], tc.wantField[i], tc.wantMsg[i])
				}
			}
			if len(tc.wantField) == 0 && (page != tc.wantPage || size != tc.wantSize) {
				t.Fatalf("ParsePagination(%q, %q) = (%d, %d), want (%d, %d)", tc.rawPage, tc.rawSize, page, size, tc.wantPage, tc.wantSize)
			}
		})
	}
}

func TestSplitMultiValuesWithGuardAndOptionalNullableString(t *testing.T) {
	splitCases := []struct {
		name        string
		raw         []string
		maxRawItems int
		want        []string
		wantOK      bool
	}{
		{
			name:        "nil input returns nil ok",
			raw:         nil,
			maxRawItems: 4,
			want:        nil,
			wantOK:      true,
		},
		{
			name:        "empty slice returns nil ok",
			raw:         []string{},
			maxRawItems: 4,
			want:        nil,
			wantOK:      true,
		},
		{
			name:        "trims whitespace and skips blank tokens",
			raw:         []string{" a, b ", "", "c"},
			maxRawItems: 4,
			want:        []string{"a", "b", "c"},
			wantOK:      true,
		},
		{
			name:        "exact maxRawItems boundary is accepted",
			raw:         []string{"a,b", "c"},
			maxRawItems: 3,
			want:        []string{"a", "b", "c"},
			wantOK:      true,
		},
		{
			name:        "exceeding maxRawItems across commas is rejected",
			raw:         []string{"a,b,c"},
			maxRawItems: 2,
			want:        nil,
			wantOK:      false,
		},
		{
			name:        "len(raw) exceeding maxRawItems is rejected early",
			raw:         []string{"a", "b", "c"},
			maxRawItems: 2,
			want:        nil,
			wantOK:      false,
		},
		{
			name:        "pure comma and whitespace segments still count toward maxRawItems",
			raw:         []string{",,,"},
			maxRawItems: 2,
			want:        nil,
			wantOK:      false,
		},
		{
			name:        "non-positive maxRawItems disables cap",
			raw:         []string{"a,b,c", "d"},
			maxRawItems: 0,
			want:        []string{"a", "b", "c", "d"},
			wantOK:      true,
		},
	}

	for _, tc := range splitCases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := query.SplitMultiValuesWithGuard(tc.raw, tc.maxRawItems)
			if ok != tc.wantOK || !slices.Equal(got, tc.want) {
				t.Fatalf("SplitMultiValuesWithGuard(%v, %d) = (%v, %v), want (%v, %v)", tc.raw, tc.maxRawItems, got, ok, tc.want, tc.wantOK)
			}
		})
	}

	var payload struct {
		A query.OptionalNullableString `json:"a"`
		B query.OptionalNullableString `json:"b"`
		C query.OptionalNullableString `json:"c"`
	}
	if err := json.Unmarshal([]byte(`{"a":null,"b":"val"}`), &payload); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !payload.A.Set || payload.A.Value != nil {
		t.Fatalf("A = %+v, want Set=true Value=nil", payload.A)
	}
	if !payload.B.Set || payload.B.Value == nil || *payload.B.Value != "val" {
		t.Fatalf("B = %+v, want Set=true Value=val", payload.B)
	}
	if payload.C.Set {
		t.Fatalf("C = %+v, want Set=false", payload.C)
	}

	var badPayload struct {
		A query.OptionalNullableString `json:"a"`
	}
	if err := json.Unmarshal([]byte(`{"a":123}`), &badPayload); err == nil {
		t.Fatal("expected error unmarshaling non-string JSON into OptionalNullableString")
	}
}
