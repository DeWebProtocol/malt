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
		{"kzg", unixfs.LayoutHybridV1, "bagbifqabaazacmfucn3z3kj4t62gcch6lhtzcycifbsqfd2geshtaekganm43p5dyvbvuscioozj3osxvt77j3pr5teq", "bagbifqabaazacmfkyxn6uvbvc3slzc2c6i2uy4q5rlvuliqf4tzh3kzokjaxti7ykblkltoitpzfwfcyx6cz27jihq2a"},
		{"ipa", unixfs.LayoutFlatV1, "bagbifqabaaraeiab3raop6y6dhq3exhxrn24wknygju7xajzn24mqqh2fp4dx7sp6e", "bagbifqabaaraeia5f64uaiw55lwf3aatoz7bwcy5hkz22gmzxjjybfj2o66flquqyy"},
		{"ipa", unixfs.LayoutHybridV1, "bagbifqabaaraeicgtof4wqf4m2rwywpsvo22znokozfonad3agae7gdram6cqonmaa", "bagbifqabaaraeibnxftmx4rqmizyx6tedbxav5sfnvgiclldtfisbkiyjlkrv2vwiu"},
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
