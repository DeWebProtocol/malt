package planner

import (
	"testing"

	"github.com/dewebprotocol/malt-client/unixfs"
)

// Pin Map layout 1 projection roots for both backends and application layouts,
// including the directory's @payload binding.
func TestPlannerPinnedProjectionRoots(t *testing.T) {
	vectors := []struct {
		backend    string
		layout     unixfs.LayoutKind
		base, root string
	}{
		{"kzg", unixfs.LayoutFlatV1, "bagbifqabaazacmemozf3wgitwkrh6kvwb4flz5iroaon255prynvnrjwafdoadxtpzmerwjvknndophihblh34wbn3xq", "bagbifqabaazacmffbyxr67q4zc24i3lcllbp5fhprbglxnemgjivb6ahf7qbdofkpvp2mp6f2shoxuq7j4v6kjpwgtuq"},
		{"kzg", unixfs.LayoutRootedV1, "bagbifqabaazacmfiekfaen2joykcwfoyr5bbtq5l75u4b5c5qlckmtx53455pbjtfs4os75arlil7l2fnzucqigo2smq", "bagbifqabaazacmem4y5yknsaqv34y37gd4xzo6cmd3pl7v6snqowhrq5rvluwg7qr4lgkdebcmwjjcnyp5bk2c7jvnga"},
		{"ipa", unixfs.LayoutFlatV1, "bagbifqabaaraeiab3raop6y6dhq3exhxrn24wknygju7xajzn24mqqh2fp4dx7sp6e", "bagbifqabaaraeia5f64uaiw55lwf3aatoz7bwcy5hkz22gmzxjjybfj2o66flquqyy"},
		{"ipa", unixfs.LayoutRootedV1, "bagbifqabaaraeicsstdfm4icm6r5aen4uy4idcpcfiwacedkictj7ss3ym722kr7zu", "bagbifqabaaraeidrtnbqgqlsb2s2fxigxjxlzg6udba3zxq3e5hhhc3mqrkjpg65aq"},
	}
	for _, v := range vectors {
		t.Run(v.backend+"/"+string(v.layout), func(t *testing.T) {
			f := newPlannerFixture(t, v.layout, plannerScheme(t, v.backend))
			if f.root.String() != v.base {
				t.Fatalf("base %s != %s", f.root, v.base)
			}
			payload := f.blocks.putRaw(t, []byte("typed migration body"))
			candidates, required, root, err := f.planner(t).Plan(t.Context(), f.root, plannerOperations(f.root, payload))
			if err != nil {
				t.Fatal(err)
			}
			if root.String() != v.root || !containsPayload(required, payload) {
				t.Fatalf("candidate %s != %s", root, v.root)
			}
			f.install(t, candidates, root)
		})
	}
}
