package metrics

import "testing"

func TestDecimalAndNamed(t *testing.T) {
	v, err := Decimal(81250, -3)
	if err != nil || v != 81.25 {
		t.Fatalf("Decimal(81250, -3) = %v, %v; want 81.25", v, err)
	}
	if _, err := Decimal(1, 20); err == nil {
		t.Fatal("expected out-of-bounds exponent error")
	}

	raw := []map[string]any{
		{"type": float64(1), "value": float64(81250), "unit": float64(-3)},
		{"type": float64(11), "value": float64(62), "unit": float64(0)},
		// Duplicate type 76 simulates segmented readings and must be excluded from whole-body named map.
		{"type": float64(76), "value": float64(10000), "unit": float64(-3), "position": float64(1)},
		{"type": float64(76), "value": float64(10500), "unit": float64(-3), "position": float64(2)},
	}
	named := Named(raw, nil, nil)
	if named["weight_kg"] != 81.25 {
		t.Fatalf("weight_kg = %v, want 81.25", named["weight_kg"])
	}
	if named["heart_rate_bpm"] != 62 {
		t.Fatalf("heart_rate_bpm = %v, want 62", named["heart_rate_bpm"])
	}
	if _, exists := named["muscle_mass_kg"]; exists {
		t.Fatal("segmented duplicate type 76 must not populate whole-body muscle_mass_kg")
	}
}
