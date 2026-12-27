// Package allowed deletes a VM the one allowed way; lintrules_test.go requires no finding here.
package allowed

import (
	"context"

	"github.com/gm2211/grove/internal/fleet"
	"github.com/gm2211/grove/internal/orchard"
)

func remove(ctx context.Context, c orchard.Client) error {
	return fleet.RemoveVM(ctx, fleet.Remover{Orchard: c}, fleet.VMRemoval{Name: "vm", Exception: fleet.ExceptOperator})
}
