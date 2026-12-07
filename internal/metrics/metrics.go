// Package metrics defines documented Withings measurement type metadata and
// exact decimal decoding for scale uploads and API responses.
package metrics

import (
	"fmt"
	"strconv"
)

// Definition describes a documented Withings measurement type.
type Definition struct {
	Type  int    `json:"type"`
	Key   string `json:"key"`
	Label string `json:"label"`
	Unit  string `json:"unit"`
}

// Measure represents a single raw Withings measurement item.
type Measure struct {
	Type     int            `json:"type"`
	Value    int64          `json:"value"`
	Unit     int            `json:"unit"`
	Position *int           `json:"position,omitempty"`
	Extra    map[string]any `json:"-"`
}

// Catalog lists the documented whole-body Withings metric types.
var Catalog = []Definition{
	{Type: 1, Key: "weight_kg", Label: "Weight", Unit: "kg"},
	{Type: 8, Key: "fat_mass_kg", Label: "Fat Mass", Unit: "kg"},
	{Type: 6, Key: "fat_ratio_pct", Label: "Body Fat", Unit: "%"},
	{Type: 5, Key: "fat_free_mass_kg", Label: "Fat-Free Mass", Unit: "kg"},
	{Type: 76, Key: "muscle_mass_kg", Label: "Muscle Mass", Unit: "kg"},
	{Type: 77, Key: "water_mass_kg", Label: "Water Mass", Unit: "kg"},
	{Type: 88, Key: "bone_mass_kg", Label: "Bone Mass", Unit: "kg"},
	{Type: 11, Key: "heart_rate_bpm", Label: "Heart Rate", Unit: "bpm"},
	{Type: 170, Key: "visceral_fat_index", Label: "Visceral Fat Index", Unit: "index"},
	{Type: 226, Key: "basal_metabolic_rate_kcal", Label: "Basal Metabolic Rate", Unit: "kcal/day"},
	{Type: 227, Key: "metabolic_age_years", Label: "Metabolic Age", Unit: "years"},
	{Type: 91, Key: "pulse_wave_velocity_mps", Label: "Pulse Wave Velocity", Unit: "m/s"},
	{Type: 155, Key: "vascular_age_years", Label: "Vascular Age", Unit: "years"},
}

// Decimal converts an integer value and base-10 exponent into a float64 by
// parsing the decimal representation directly to avoid binary fraction drift.
func Decimal(value int64, exponent int) (float64, error) {
	if exponent < -12 || exponent > 12 {
		return 0, fmt.Errorf("metric exponent %d out of bounds [-12, 12]", exponent)
	}
	v, err := strconv.ParseFloat(fmt.Sprintf("%de%d", value, exponent), 64)
	if err != nil {
		return 0, fmt.Errorf("parse metric decimal %de%d: %w", value, exponent, err)
	}
	return v, nil
}

// Named extracts documented whole-body metrics from raw measures.
// If multiple entries share the same type (segmented readings), the type is
// omitted from the whole-body map and preserved in raw measures.
func Named(measures []map[string]any, fallbackWeightVal *int64, fallbackWeightUnit *int) map[string]float64 {
	byType := make(map[int][]struct {
		val int64
		exp int
	})
	for _, m := range measures {
		t, okT := asInt64(m["type"])
		v, okV := asInt64(m["value"])
		u, okU := asInt64(m["unit"])
		if okT && okV && okU {
			byType[int(t)] = append(byType[int(t)], struct {
				val int64
				exp int
			}{val: v, exp: int(u)})
		}
	}

	out := make(map[string]float64)
	for _, def := range Catalog {
		items := byType[def.Type]
		if def.Type == 1 && len(items) == 0 && fallbackWeightVal != nil && fallbackWeightUnit != nil {
			if dec, err := Decimal(*fallbackWeightVal, *fallbackWeightUnit); err == nil {
				out[def.Key] = dec
			}
			continue
		}
		if len(items) == 1 {
			if dec, err := Decimal(items[0].val, items[0].exp); err == nil {
				out[def.Key] = dec
			}
		}
	}
	return out
}

// FilterCatalog returns catalog definitions for the observed type IDs (always including Weight).
func FilterCatalog(observedTypes map[int]bool) []Definition {
	var out []Definition
	for _, def := range Catalog {
		if def.Type == 1 || observedTypes[def.Type] {
			out = append(out, def)
		}
	}
	return out
}

func asInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		if float64(int64(n)) == n {
			return int64(n), true
		}
	case int:
		return int64(n), true
	case int64:
		return n, true
	}
	return 0, false
}
