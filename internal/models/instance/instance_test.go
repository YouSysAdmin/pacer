// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package instance

import "testing"

func TestInstance_IsRunner(t *testing.T) {
	inst := &Instance{PoolID: "p", GHRunnerID: 7}
	for name, tc := range map[string]struct {
		inst *Instance
		pool string
		id   int64
		want bool
	}{
		"same runner":       {inst, "p", 7, true},
		"other id":          {inst, "p", 8, false},
		"id not sent":       {inst, "p", 0, false},
		"other pool":        {inst, "q", 7, false},
		"id never recorded": {&Instance{PoolID: "p"}, "p", 7, true},
		"no instance":       {nil, "p", 7, false},
	} {
		if got := tc.inst.IsRunner(tc.pool, tc.id); got != tc.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}
