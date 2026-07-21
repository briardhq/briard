// Package arch holds executable architecture guards — run as
// `go test ./internal/arch/`. They turn the AGENTS.md §4 invariants into
// failing tests: host seam discipline, failover-is-observe-only, and no
// force-promotion anywhere in the codebase.
package arch
