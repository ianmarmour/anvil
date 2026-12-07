package tz

import (
	"testing"
	"time"
)

func TestComputeUTC(t *testing.T) {
	tr, err := Compute("UTC", time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("Compute UTC: %v", err)
	}
	if tr.Goff != 0 || tr.DST != 0 || tr.NGoff != 0 {
		t.Fatalf("unexpected UTC triplet: %+v", tr)
	}
}

func TestComputeAmericaLosAngeles(t *testing.T) {
	tr, err := Compute("America/Los_Angeles", time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("Compute LA: %v", err)
	}
	if tr.Goff != -28800 || tr.NGoff != -25200 || tr.DST == 0 {
		t.Fatalf("unexpected LA winter triplet: %+v", tr)
	}
}
