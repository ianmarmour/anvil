// Package tz converts IANA time zones into Withings' (goff, dst, ngoff) triplet.
package tz

import (
	"fmt"
	"time"
)

// Triplet represents the Withings clock timezone payload:
//   - Goff: current UTC offset in seconds
//   - DST: Unix timestamp of the next offset transition (0 if none)
//   - NGoff: UTC offset in seconds after the transition
type Triplet struct {
	Goff  int32  `json:"goff"`
	DST   uint32 `json:"dst"`
	NGoff int32  `json:"ngoff"`
}

// Compute returns the Withings timezone triplet for an IANA zone name at time t.
func Compute(zoneName string, t time.Time) (Triplet, error) {
	if zoneName == "" {
		zoneName = "UTC"
	}
	loc, err := time.LoadLocation(zoneName)
	if err != nil {
		return Triplet{}, fmt.Errorf("load time zone %q: %w", zoneName, err)
	}
	local := t.In(loc)
	_, goff := local.Zone()
	_, end := local.ZoneBounds()
	if end.IsZero() {
		return Triplet{
			Goff:  int32(goff),
			DST:   0,
			NGoff: int32(goff),
		}, nil
	}
	_, ngoff := end.In(loc).Zone()
	if ngoff == goff {
		return Triplet{
			Goff:  int32(goff),
			DST:   0,
			NGoff: int32(goff),
		}, nil
	}
	return Triplet{
		Goff:  int32(goff),
		DST:   uint32(end.Unix()),
		NGoff: int32(ngoff),
	}, nil
}
