package main

import (
	"encoding/csv"
	"strings"
	"testing"
)

func TestParseGPUs(t *testing.T) {
	// Salida real de nvidia-smi (NVIDIA T1000, sin lectura de consumo)
	line := "0, GPU-680f29da-73b0-cda5-b90b-69d7c929ff43, NVIDIA T1000, 621.14, 25, 20, 4096, 1014, 59.80, [N/A], 50.00, 42, 810, P5\n"
	r := csv.NewReader(strings.NewReader(line))
	r.TrimLeadingSpace = true
	rows, err := r.ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	g := parseGPUs(rows)
	if len(g) != 1 {
		t.Fatalf("esperaba 1 GPU, hay %d", len(g))
	}
	x := g[0]
	if x.Name != "NVIDIA T1000" || x.Util == nil || *x.Util != 25 || x.Temp == nil || *x.Temp != 59.8 {
		t.Fatalf("valores mal leídos: %+v", x)
	}
	if x.Power != nil {
		t.Fatal("[N/A] debe quedar como nil")
	}
	if x.MemTotal != 4096<<20 || x.MemPct != 24.8 {
		t.Fatalf("memoria mal calculada: total=%d pct=%v", x.MemTotal, x.MemPct)
	}
}
