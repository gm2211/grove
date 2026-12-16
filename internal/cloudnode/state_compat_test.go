package cloudnode

import (
	"testing"

	"github.com/gm2211/grove/internal/statecompat"
)

func TestStateCompat(t *testing.T) {
	statecompat.Check(t, "cloud-nodes.json", nil,
		func(path string, v Node) error { return NewStore(path).save([]Node{v}) },
		func(path string) (Node, error) {
			nodes, err := NewStore(path).load()
			if err != nil || len(nodes) != 1 {
				return Node{}, err
			}
			return nodes[0], nil
		})
}
