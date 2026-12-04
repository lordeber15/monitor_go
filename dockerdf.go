package main

import (
	"context"
	"log"
	"net/http"
	"sync"
	"time"
)

// Espacio usado por Docker (equivalente a `docker system df`).
// Solo lectura: el panel muestra los comandos de limpieza pero nunca los ejecuta.

type DFUsage struct {
	Count       int    `json:"count"`
	Active      int    `json:"active"`
	Size        uint64 `json:"size"`
	Reclaimable uint64 `json:"reclaimable"`
}

type DockerDF struct {
	Available  bool    `json:"available"`
	Error      string  `json:"error,omitempty"`
	Pending    bool    `json:"pending,omitempty"` // primer cálculo en curso
	BuildCache DFUsage `json:"buildCache"`
	Images     DFUsage `json:"images"`
	Containers DFUsage `json:"containers"`
	RootDir    string  `json:"rootDir,omitempty"` // p. ej. /var/lib/docker
	DurationMs int64   `json:"durationMs"`
	UpdatedAt  int64   `json:"updatedAt"`
	IntervalS  int64   `json:"intervalSec"`
}

// Respuesta de GET /system/df. Las APIs recientes traen los totales (*Usage);
// en las antiguas se calculan desde las listas, igual que el CLI.
type apiUsage struct {
	ActiveCount int    `json:"ActiveCount"`
	TotalCount  int    `json:"TotalCount"`
	TotalSize   uint64 `json:"TotalSize"`
	Reclaimable uint64 `json:"Reclaimable"`
}

type apiDF struct {
	LayersSize uint64 `json:"LayersSize"`
	Images     []struct {
		Containers int    `json:"Containers"`
		Size       uint64 `json:"Size"`
		SharedSize int64  `json:"SharedSize"`
	} `json:"Images"`
	Containers []struct {
		SizeRw uint64 `json:"SizeRw"`
		State  string `json:"State"`
	} `json:"Containers"`
	BuildCache []struct {
		Size   uint64 `json:"Size"`
		InUse  bool   `json:"InUse"`
		Shared bool   `json:"Shared"`
	} `json:"BuildCache"`
	ImageUsage      *apiUsage `json:"ImageUsage"`
	ContainerUsage  *apiUsage `json:"ContainerUsage"`
	BuildCacheUsage *apiUsage `json:"BuildCacheUsage"`
}

func (u *apiUsage) toDF() DFUsage {
	return DFUsage{Count: u.TotalCount, Active: u.ActiveCount, Size: u.TotalSize, Reclaimable: u.Reclaimable}
}

func summarizeDF(r apiDF) (bc, img, ct DFUsage) {
	if r.BuildCacheUsage != nil {
		bc = r.BuildCacheUsage.toDF()
	} else {
		for _, b := range r.BuildCache {
			bc.Count++
			bc.Size += b.Size
			if b.InUse {
				bc.Active++
			}
			if !b.InUse && !b.Shared {
				bc.Reclaimable += b.Size
			}
		}
	}
	if r.ImageUsage != nil {
		img = r.ImageUsage.toDF()
	} else {
		img.Size = r.LayersSize
		var used uint64
		for _, i := range r.Images {
			img.Count++
			if i.Containers > 0 {
				img.Active++
				used += i.Size - uint64(max(0, i.SharedSize))
			}
		}
		if img.Size > used {
			img.Reclaimable = img.Size - used
		}
	}
	if r.ContainerUsage != nil {
		ct = r.ContainerUsage.toDF()
	} else {
		for _, c := range r.Containers {
			ct.Count++
			ct.Size += c.SizeRw
			if c.State == "running" {
				ct.Active++
			} else {
				ct.Reclaimable += c.SizeRw
			}
		}
	}
	return
}

type DFCollector struct {
	cfg    Config
	client *DockerClient
	mu     sync.RWMutex
	state  DockerDF
}

func NewDFCollector(cfg Config, client *DockerClient) *DFCollector {
	iv := cfg.DockerDFInterval
	if iv < time.Minute {
		iv = time.Minute
	}
	cfg.DockerDFInterval = iv
	return &DFCollector{cfg: cfg, client: client, state: DockerDF{Pending: true, IntervalS: int64(iv.Seconds())}}
}

func (d *DFCollector) State() DockerDF {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.state
}

func (d *DFCollector) sample(ctx context.Context) error {
	start := time.Now()
	var info struct{ DockerRootDir string }
	if err := d.client.get(ctx, "/info", &info); err != nil {
		return err
	}
	var r apiDF
	// Sin volúmenes: calcular su tamaño recorre todos los archivos y es lo más lento
	if err := d.client.getSlow(ctx, "/system/df?type=build-cache&type=image&type=container", &r); err != nil {
		return err
	}
	bc, img, ct := summarizeDF(r)
	d.mu.Lock()
	d.state = DockerDF{Available: true, BuildCache: bc, Images: img, Containers: ct, RootDir: info.DockerRootDir,
		DurationMs: time.Since(start).Milliseconds(), UpdatedAt: time.Now().UnixMilli(), IntervalS: d.state.IntervalS}
	d.mu.Unlock()
	return nil
}

func (d *DFCollector) Run(ctx context.Context, onSample func(DockerDF)) {
	if d.client == nil {
		return
	}
	time.Sleep(10 * time.Second) // deja arrancar primero lo urgente
	for {
		sctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		err := d.sample(sctx)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Printf("[docker-df] %v", err)
			d.mu.Lock()
			d.state.Available = false
			d.state.Pending = false
			d.state.Error = "No se pudo calcular el espacio de Docker. Verifique SYSTEM=1 en el socket-proxy."
			d.mu.Unlock()
		}
		onSample(d.State())
		select {
		case <-ctx.Done():
			return
		case <-time.After(d.cfg.DockerDFInterval):
		}
	}
}

func (d *DFCollector) HandleGet(w http.ResponseWriter, r *http.Request) { writeJSON(w, d.State()) }
