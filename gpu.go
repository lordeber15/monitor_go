package main

import (
	"context"
	"encoding/csv"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Métricas de GPU NVIDIA mediante nvidia-smi (lo inyecta el NVIDIA Container Toolkit
// cuando el contenedor se crea con acceso a la GPU). Sin nvidia-smi la sección no se muestra.

type GPUSample struct {
	Index      int      `json:"index"`
	UUID       string   `json:"uuid"`
	Name       string   `json:"name"`
	Driver     string   `json:"driver"`
	Util       *float64 `json:"util"`    // % de uso del núcleo
	MemUtil    *float64 `json:"memUtil"` // % de uso del controlador de memoria
	MemTotal   uint64   `json:"memTotal"`
	MemUsed    uint64   `json:"memUsed"`
	MemPct     float64  `json:"memPct"`
	Temp       *float64 `json:"temp"`  // °C
	Power      *float64 `json:"power"` // W (algunas tarjetas no lo informan)
	PowerLimit *float64 `json:"powerLimit"`
	Fan        *float64 `json:"fan"` // %
	ClockSM    *float64 `json:"clockSm"`
	PState     string   `json:"pstate"`
}

type GPUProcess struct {
	GPU         int    `json:"gpu"`
	PID         int    `json:"pid"`
	MemUsed     uint64 `json:"memUsed"`
	ContainerID string `json:"containerId,omitempty"`
}

type GPUPoint struct {
	T    int64    `json:"t"`
	Util *float64 `json:"util"`
	Mem  float64  `json:"mem"`
	Temp *float64 `json:"temp"`
}

type GPUState struct {
	Present   bool         `json:"present"` // hay nvidia-smi y al menos una GPU
	Available bool         `json:"available"`
	Error     string       `json:"error,omitempty"`
	GPUs      []GPUSample  `json:"gpus"`
	Processes []GPUProcess `json:"processes"`
	UpdatedAt int64        `json:"updatedAt"`
}

type GPUCollector struct {
	cfg     Config
	bin     string
	proc    string
	mu      sync.RWMutex
	state   GPUState
	history map[int]*Ring[GPUPoint]
}

func NewGPUCollector(cfg Config) *GPUCollector {
	g := &GPUCollector{cfg: cfg, history: map[int]*Ring[GPUPoint]{},
		state: GPUState{GPUs: []GPUSample{}, Processes: []GPUProcess{}}}
	g.proc = os.Getenv("HOST_PROC")
	if g.proc == "" {
		g.proc = "/proc"
	}
	if cfg.GPUMonitor {
		if p, err := exec.LookPath("nvidia-smi"); err == nil {
			g.bin = p
		}
	}
	return g
}

func (g *GPUCollector) Enabled() bool { return g.bin != "" }

func (g *GPUCollector) State() GPUState {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.state
}

func (g *GPUCollector) History() map[int][]GPUPoint {
	g.mu.RLock()
	defer g.mu.RUnlock()
	out := map[int][]GPUPoint{}
	for i, r := range g.history {
		out[i] = r.Slice()
	}
	return out
}

const gpuFields = "index,uuid,name,driver_version,utilization.gpu,utilization.memory,memory.total,memory.used,temperature.gpu,power.draw,power.limit,fan.speed,clocks.sm,pstate"

func (g *GPUCollector) query(ctx context.Context, args ...string) ([][]string, error) {
	cmd := exec.CommandContext(ctx, g.bin, append(args, "--format=csv,noheader,nounits")...)
	out, err := cmd.Output()
	if err != nil {
		msg := err.Error()
		if ee, ok := err.(*exec.ExitError); ok && len(ee.Stderr) > 0 {
			msg = strings.TrimSpace(string(ee.Stderr))
		} else if len(out) > 0 {
			msg = strings.TrimSpace(string(out)) // nvidia-smi escribe sus errores en stdout
		}
		return nil, fmt.Errorf("nvidia-smi: %s", truncate(msg, 200))
	}
	r := csv.NewReader(strings.NewReader(string(out)))
	r.TrimLeadingSpace = true
	r.FieldsPerRecord = -1
	return r.ReadAll()
}

// num interpreta un valor de nvidia-smi; "[N/A]" o "[Not Supported]" → nil
func num(s string) *float64 {
	s = strings.TrimSpace(s)
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return nil
	}
	return &v
}

func mib(s string) uint64 {
	if v := num(s); v != nil && *v > 0 {
		return uint64(*v * (1 << 20))
	}
	return 0
}

func parseGPUs(rows [][]string) []GPUSample {
	out := []GPUSample{}
	for _, f := range rows {
		if len(f) < 14 {
			continue
		}
		idx, err := strconv.Atoi(strings.TrimSpace(f[0]))
		if err != nil {
			continue
		}
		s := GPUSample{Index: idx, UUID: f[1], Name: f[2], Driver: f[3],
			Util: num(f[4]), MemUtil: num(f[5]), MemTotal: mib(f[6]), MemUsed: mib(f[7]),
			Temp: num(f[8]), Power: num(f[9]), PowerLimit: num(f[10]), Fan: num(f[11]), ClockSM: num(f[12]),
			PState: strings.TrimSpace(f[13])}
		if s.MemTotal > 0 {
			s.MemPct = round1(float64(s.MemUsed) / float64(s.MemTotal) * 100)
		}
		out = append(out, s)
	}
	return out
}

var containerIDRe = regexp.MustCompile(`[0-9a-f]{64}`)

// containerOf busca el ID del contenedor de un proceso en su cgroup (cgroup v1 y v2).
func (g *GPUCollector) containerOf(pid int) string {
	b, err := os.ReadFile(filepath.Join(g.proc, strconv.Itoa(pid), "cgroup"))
	if err != nil {
		return ""
	}
	return containerIDRe.FindString(string(b))
}

func (g *GPUCollector) sample(ctx context.Context) error {
	rows, err := g.query(ctx, "--query-gpu="+gpuFields)
	if err != nil {
		return err
	}
	gpus := parseGPUs(rows)
	byUUID := map[string]int{}
	for _, s := range gpus {
		byUUID[s.UUID] = s.Index
	}
	procs := []GPUProcess{}
	if rows, err := g.query(ctx, "--query-compute-apps=gpu_uuid,pid,used_memory"); err == nil {
		for _, f := range rows {
			if len(f) < 3 {
				continue
			}
			pid, err := strconv.Atoi(strings.TrimSpace(f[1]))
			if err != nil {
				continue
			}
			idx, ok := byUUID[strings.TrimSpace(f[0])]
			if !ok {
				continue
			}
			procs = append(procs, GPUProcess{GPU: idx, PID: pid, MemUsed: mib(f[2]), ContainerID: g.containerOf(pid)})
		}
	}

	now := time.Now()
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, s := range gpus {
		r := g.history[s.Index]
		if r == nil {
			r = NewRing[GPUPoint](g.cfg.HistorySize)
			g.history[s.Index] = r
		}
		r.Push(GPUPoint{T: now.UnixMilli(), Util: s.Util, Mem: s.MemPct, Temp: s.Temp})
	}
	g.state = GPUState{Present: len(gpus) > 0, Available: true, GPUs: gpus, Processes: procs, UpdatedAt: now.UnixMilli()}
	return nil
}

func (g *GPUCollector) Run(ctx context.Context, onSample func(GPUState)) {
	if !g.Enabled() {
		if g.cfg.GPUMonitor {
			log.Printf("[gpu] nvidia-smi no disponible: monitoreo de GPU desactivado")
		}
		return
	}
	log.Printf("[gpu] usando %s cada %s", g.bin, g.cfg.GPUInterval)
	t := time.NewTicker(g.cfg.GPUInterval)
	defer t.Stop()
	fails := 0
	for {
		sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := g.sample(sctx)
		cancel()
		if err != nil {
			fails++
			if fails == 1 || fails%60 == 0 {
				log.Printf("[gpu] %v", err)
			}
			g.mu.Lock()
			g.state.Available = false
			g.state.Error = "No se pudo leer la GPU: " + err.Error()
			g.mu.Unlock()
		} else {
			fails = 0
		}
		onSample(g.State())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
