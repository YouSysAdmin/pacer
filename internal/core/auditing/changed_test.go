// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package auditing

import (
	"slices"
	"testing"
	"time"
)

func TestChangedFields(t *testing.T) {
	type row struct {
		Name      string            `json:"name"`
		Tags      map[string]string `json:"tags"`
		List      []string          `json:"list,omitempty"`
		Version   int               `json:"version"`
		UpdatedAt time.Time         `json:"updated_at"`
	}
	before := row{Name: "a", Tags: map[string]string{}, Version: 1}
	for name, tc := range map[string]struct {
		after row
		want  []string
	}{
		"nothing":     {row{Name: "a", Version: 2, UpdatedAt: time.Now()}, []string{}},
		"two fields":  {row{Name: "b", Tags: map[string]string{"k": "v"}}, []string{"name", "tags"}},
		"field added": {row{Name: "a", List: []string{"x"}}, []string{"list"}},
	} {
		if got := ChangedFields(before, tc.after, "version"); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v", name, got)
		}

		if back := ChangedFields(tc.after, before, "version"); !slices.Equal(back, tc.want) {
			t.Errorf("%s reversed: %v", name, back)
		}
	}
}
