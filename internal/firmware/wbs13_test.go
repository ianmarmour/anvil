package firmware

import "testing"

func TestWBS13Recipe(t *testing.T) {
	r, err := WBS13Recipe()
	if err != nil {
		t.Fatalf("WBS13Recipe: %v", err)
	}
	if r.Model != "WBS13" || r.Version != 103 || r.StockVersion != 1311 || r.Bootloader != 2 {
		t.Fatalf("unexpected recipe header: %+v", r)
	}
	if len(r.Writes) == 0 || len(r.Resources) != 3 {
		t.Fatalf("unexpected recipe writes=%d resources=%d", len(r.Writes), len(r.Resources))
	}
}
