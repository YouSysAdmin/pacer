// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package validation

import "testing"

func TestFriendlyField(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		// Override map cases: tricky abbreviations + non-obvious names
		// users see by their label, not their json tag.
		{"ami_id", "AMI ID"},
		{"iam_instance_profile", "IAM instance profile name"},
		{"runner_group_id", "Runner group ID"},
		{"org_name", "Org login"},
		{"full_name", "Repository"},
		{"max_concurrent_runners", "Max concurrent runners"},
		{"max_runtime_minutes", "Max runtime"},
		{"runner_user", "Run runner as"},
		// Auto-titlecase fallback for plain snake_case fields.
		{"name", "Name"},
		{"priority", "Priority"},
		{"some_new_field", "Some new field"},
		// Empty / malformed inputs degrade gracefully.
		{"", "This field"},
	}
	for _, c := range cases {
		got := friendlyField(c.in)
		if got != c.want {
			t.Errorf("friendlyField(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestSummary(t *testing.T) {
	a := FieldError{Message: "Alg must be one of: rsa, ed25519"}
	b := FieldError{Message: "Name is required"}

	cases := []struct {
		name string
		in   []FieldError
		want string
	}{
		{"empty", nil, "validation failed"},
		{"single", []FieldError{a}, a.Message},
		{"several", []FieldError{a, b}, "validation failed: Alg must be one of: rsa, ed25519. Name is required"},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := Summary(c.in); got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}
