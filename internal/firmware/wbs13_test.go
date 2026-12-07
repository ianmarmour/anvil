package firmware

import "testing"

func TestAllEmbeddedRecipes(t *testing.T) {
	models := Models()
	if len(models) != 6 {
		t.Fatalf("expected 6 models, got %d (%v)", len(models), models)
	}
	for _, m := range models {
		r, err := RecipeFor(m)
		if err != nil {
			t.Fatalf("RecipeFor(%s): %v", m, err)
		}
		if len(r.Writes) == 0 || len(r.Resources) != 3 {
			t.Fatalf("%s unexpected recipe writes=%d resources=%d", m, len(r.Writes), len(r.Resources))
		}
	}
}
