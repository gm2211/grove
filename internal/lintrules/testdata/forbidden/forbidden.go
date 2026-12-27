// Package forbidden breaks the F7 lint rule on purpose: lintrules_test.go requires golangci-lint
// to report each call below.
package forbidden

import (
	"context"

	"github.com/gm2211/grove/internal/orchard"
)

// narrow is the kind of interface a new delete path might declare to dodge a type-based rule.
type narrow interface {
	DeleteVM(ctx context.Context, name string) error
}

func direct(ctx context.Context, c orchard.Client) error { return c.DeleteVM(ctx, "vm") }

func viaNarrow(ctx context.Context, c narrow) error { return c.DeleteVM(ctx, "vm") }

func methodValue(c orchard.Client) func(context.Context, string) error { return c.DeleteVM }
