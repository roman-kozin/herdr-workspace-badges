// Package setup plans and safely applies marker-only sidebar configuration
// edits. It performs no network or session access itself; callers own the
// CLI, confirmation and any Refresh. See docs/ARCHITECTURE.md#setup-и-resetup-46-план.
package setup

import "errors"

var (
	ErrInvalidTOML  = errors.New("invalid TOML; manual repair required")
	ErrOverLimit    = errors.New("layout exceeds native limits; manual repair required")
	ErrAmbiguousDoc = errors.New("ambiguous layout or marker set; manual repair required")
)
