package main

import (
	"strings"
	"testing"
)

func TestMountOf(t *testing.T) {
	disks := []Filesystem{{Mount: "/"}, {Mount: "/var"}, {Mount: "/var/lib/docker"}, {Mount: "/data"}}
	cases := map[string]string{
		"/var/lib/docker":  "/var/lib/docker",
		"/var/lib/docker2": "/var", // no es prefijo de ruta, solo de texto
		"/var/log":         "/var",
		"/home/user":       "/",
		"/data/docker":     "/data",
		"/database/x":      "/",
	}
	for path, want := range cases {
		if got := mountOf(path, disks); got != want {
			t.Errorf("mountOf(%q) = %q, quería %q", path, got, want)
		}
	}
}

func TestDockerHint(t *testing.T) {
	a := &Alerts{df: DockerDF{Available: true, RootDir: "/var/lib/docker",
		BuildCache: DFUsage{Reclaimable: 18 << 30},
		Images:     DFUsage{Reclaimable: 50 << 20}, // menos de 100 MB: no se sugiere
		Containers: DFUsage{Reclaimable: 2 << 30}}}
	disks := []Filesystem{{Mount: "/"}, {Mount: "/boot"}}

	h := a.dockerHint("/", disks)
	if !strings.Contains(h, "docker builder prune") || !strings.Contains(h, "docker container prune") {
		t.Fatalf("faltan comandos en la sugerencia: %q", h)
	}
	if strings.Contains(h, "image prune") {
		t.Fatalf("no debe sugerir limpiezas menores a 100 MB: %q", h)
	}
	if a.dockerHint("/boot", disks) != "" {
		t.Fatal("no debe sugerir limpiar Docker en un disco que no lo contiene")
	}
	a.df.Available = false
	if a.dockerHint("/", disks) != "" {
		t.Fatal("sin datos de Docker no debe sugerir nada")
	}
}

func TestSummarizeDFLegacy(t *testing.T) {
	// API antigua: sin *Usage, se calcula desde las listas
	var r apiDF
	r.BuildCache = append(r.BuildCache,
		struct {
			Size   uint64 `json:"Size"`
			InUse  bool   `json:"InUse"`
			Shared bool   `json:"Shared"`
		}{100, false, false},
		struct {
			Size   uint64 `json:"Size"`
			InUse  bool   `json:"InUse"`
			Shared bool   `json:"Shared"`
		}{50, true, false},
		struct {
			Size   uint64 `json:"Size"`
			InUse  bool   `json:"InUse"`
			Shared bool   `json:"Shared"`
		}{30, false, true})
	bc, _, _ := summarizeDF(r)
	if bc.Size != 180 || bc.Reclaimable != 100 || bc.Active != 1 || bc.Count != 3 {
		t.Fatalf("caché de build mal calculada: %+v", bc)
	}
}
