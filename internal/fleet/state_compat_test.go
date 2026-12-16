package fleet

import (
	"testing"

	"github.com/gm2211/grove/internal/statecompat"
)

func TestStateCompat(t *testing.T) {
	statecompat.Check(t, "images.json", func(v *imageHoldsFile) { v.Version = imageHoldsVersion },
		func(path string, v imageHoldsFile) error {
			return (&ImageHolds{path: path, pools: v.Pools}).saveLocked()
		},
		func(path string) (imageHoldsFile, error) {
			h, err := OpenImageHolds(path)
			if err != nil {
				return imageHoldsFile{}, err
			}
			return imageHoldsFile{Version: imageHoldsVersion, Pools: h.pools}, nil
		})
}
