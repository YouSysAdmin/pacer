// SPDX-License-Identifier: LicenseRef-DSL-1.0
// Deferred Source License (DSL)
// Pacer, Copyright (c) 2026 YouSysAdmin

package pool

// Shared with the external test package, which can import the packages
// that depend on this one.
var (
	MustPutPool      = mustPutPool
	InsertJob        = insertJob
	InsertInstance   = insertInstance
	HasDuplicateName = (*Handler).hasDuplicateName
)
