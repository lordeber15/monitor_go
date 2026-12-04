package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// ---------- Cliente mínimo de la API de Docker ----------

type DockerClient struct {
	http *http.Client
	slow *http.Client // sin timeout global: lo limita el contexto (p. ej. /system/df)
	base string
}

func NewDockerClient(dockerHost string) (*DockerClient, error) {
	u, err := url.Parse(dockerHost)
	if err != nil {
		return nil, err
	}
	tr := &http.Transport{MaxIdleConnsPerHost: 16, IdleConnTimeout: 60 * time.Second}
	base := ""
	switch u.Scheme {
	case "unix":
		sock := u.Path
		tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sock)
		}
		base = "http://docker"
	case "tcp", "http":
		base = "http://" + u.Host
	case "https":
		base = "https://" + u.Host
	default:
		return nil, fmt.Errorf("DOCKER_HOST no soportado: %s", dockerHost)
	}
	return &DockerClient{http: &http.Client{Transport: tr, Timeout: 15 * time.Second}, slow: &http.Client{Transport: tr}, base: base}, nil
}

func (c *DockerClient) get(ctx context.Context, path string, out any) error {
	return c.do(ctx, c.http, path, out)
}

func (c *DockerClient) getSlow(ctx context.Context, path string, out any) error {
	return c.do(ctx, c.slow, path, out)
}

func (c *DockerClient) do(ctx context.Context, hc *http.Client, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("docker %s: %s %s", path, resp.Status, strings.TrimSpace(string(b)))
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// Estructuras parciales de la API de Docker (solo lo que usamos)

type apiContainer struct {
	ID      string            `json:"Id"`
	Names   []string          `json:"Names"`
	Image   string            `json:"Image"`
	State   string            `json:"State"`
	Status  string            `json:"Status"`
	Created int64             `json:"Created"`
	Labels  map[string]string `json:"Labels"`
	Ports   []struct {
		PrivatePort int    `json:"PrivatePort"`
		PublicPort  int    `json:"PublicPort"`
		Type        string `json:"Type"`
	} `json:"Ports"`
}

type cpuStats struct {
	CPUUsage struct {
		TotalUsage  uint64   `json:"total_usage"`
		PercpuUsage []uint64 `json:"percpu_usage"`
	} `json:"cpu_usage"`
	SystemUsage uint64 `json:"system_cpu_usage"`
	OnlineCPUs  int    `json:"online_cpus"`
}

type apiStats struct {
	CPUStats    cpuStats `json:"cpu_stats"`
	PreCPUStats cpuStats `json:"precpu_stats"`
	MemoryStats struct {
		Usage uint64            `json:"usage"`
		Limit uint64            `json:"limit"`
		Stats map[string]uint64 `json:"stats"`
	} `json:"memory_stats"`
	Networks map[string]struct {
		RxBytes uint64 `json:"rx_bytes"`
		TxBytes uint64 `json:"tx_bytes"`
	} `json:"networks"`
	BlkioStats struct {
		IOServiceBytesRecursive []struct {
			Op    string `json:"op"`
			Value uint64 `json:"value"`
		} `json:"io_service_bytes_recursive"`
	} `json:"blkio_stats"`
	PidsStats struct {
		Current uint64 `json:"current"`
	} `json:"pids_stats"`
}

// ---------- Tipos expuestos al frontend ----------

type ContainerSample struct {
	ID         string   `json:"id"`
	ShortID    string   `json:"shortId"`
	Name       string   `json:"name"`
	Image      string   `json:"image"`
	State      string   `json:"state"`
	Status     string   `json:"status"`
	Health     string   `json:"health,omitempty"`
	Created    int64    `json:"created"`
	Project    string   `json:"project,omitempty"`
	Ports      []string `json:"ports"`
	CPU        float64  `json:"cpu"`  // % (100% = 1 núcleo, igual que `docker stats`)
	CPUs       int      `json:"cpus"` // núcleos visibles
	MemUsed    uint64   `json:"memUsed"`
	MemLimit   uint64   `json:"memLimit"`
	MemPct     float64  `json:"memPct"`
	RxSec      float64  `json:"rxSec"`
	TxSec      float64  `json:"txSec"`
	RxTotal    uint64   `json:"rxTotal"`
	TxTotal    uint64   `json:"txTotal"`
	ReadSec    float64  `json:"readSec"`
	WriteSec   float64  `json:"writeSec"`
	ReadTotal  uint64   `json:"readTotal"`
	WriteTotal uint64   `json:"writeTotal"`
	Pids       uint64   `json:"pids"`
}

type StoppedContainer struct {
	ID      string `json:"id"`
	ShortID string `json:"shortId"`
	Name    string `json:"name"`
	Image   string `json:"image"`
	State   string `json:"state"`
	Status  string `json:"status"`
}

type EngineInfo struct {
	Version       string `json:"version"`
	APIVersion    string `json:"apiVersion"`
	OS            string `json:"os"`
	Images        int    `json:"images"`
	StorageDriver string `json:"storageDriver"`
}

type ContainerPoint struct {
	T   int64   `json:"t"`
	CPU float64 `json:"cpu"`
	Mem uint64  `json:"mem"`
	Rx  float64 `json:"rx"`
	Tx  float64 `json:"tx"`
}

type DockerState struct {
	Available  bool               `json:"available"`
	Error      string             `json:"error,omitempty"`
	Engine     *EngineInfo        `json:"engine,omitempty"`
	Containers []ContainerSample  `json:"containers"`
	Stopped    []StoppedContainer `json:"stopped"`
	UpdatedAt  int64              `json:"updatedAt"`
}

// ---------- Recolector ----------

type counters struct {
	t          time.Time
	rx, tx     uint64
	read, wrte uint64
}

type DockerCollector struct {
	cfg     Config
	client  *DockerClient
	mu      sync.RWMutex
	state   DockerState
	history map[string]*Ring[ContainerPoint]
	prev    map[string]counters
}

var healthRe = regexp.MustCompile(`\((healthy|unhealthy|health: starting)\)`)

func NewDockerCollector(cfg Config) *DockerCollector {
	d := &DockerCollector{
		cfg:     cfg,
		history: map[string]*Ring[ContainerPoint]{},
		prev:    map[string]counters{},
		state:   DockerState{Containers: []ContainerSample{}, Stopped: []StoppedContainer{}},
	}
	c, err := NewDockerClient(cfg.DockerHost)
	if err != nil {
		d.state.Error = err.Error()
	}
	d.client = c
	return d
}

func (d *DockerCollector) State() DockerState {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.state
}

func (d *DockerCollector) History(id string) ([]ContainerPoint, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	r, ok := d.history[id]
	if !ok {
		return nil, false
	}
	return r.Slice(), true
}

func (d *DockerCollector) loadEngine(ctx context.Context) (*EngineInfo, error) {
	var v struct{ Version, ApiVersion string }
	var info struct {
		OperatingSystem string
		Images          int
		Driver          string
	}
	if err := d.client.get(ctx, "/version", &v); err != nil {
		return nil, err
	}
	if err := d.client.get(ctx, "/info", &info); err != nil {
		return nil, err
	}
	return &EngineInfo{Version: v.Version, APIVersion: v.ApiVersion, OS: info.OperatingSystem,
		Images: info.Images, StorageDriver: info.Driver}, nil
}

func (d *DockerCollector) statsFor(ctx context.Context, c apiContainer) (ContainerSample, error) {
	var s apiStats
	// stream=false devuelve una sola muestra con precpu_stats ya calculado (~1 s)
	if err := d.client.get(ctx, "/containers/"+c.ID+"/stats?stream=false", &s); err != nil {
		return ContainerSample{}, err
	}
	now := time.Now()

	out := ContainerSample{
		ID: c.ID, ShortID: c.ID[:12], Name: cleanName(c.Names), Image: c.Image,
		State: c.State, Status: c.Status, Created: c.Created * 1000,
		Project: c.Labels["com.docker.compose.project"], Ports: []string{},
		Pids: s.PidsStats.Current,
	}
	if m := healthRe.FindStringSubmatch(c.Status); m != nil {
		out.Health = strings.TrimPrefix(m[1], "health: ")
	}
	seenPort := map[string]bool{}
	for _, p := range c.Ports {
		if p.PublicPort == 0 {
			continue
		}
		v := fmt.Sprintf("%d→%d/%s", p.PublicPort, p.PrivatePort, p.Type)
		if !seenPort[v] {
			seenPort[v] = true
			out.Ports = append(out.Ports, v)
		}
	}

	// CPU: mismo cálculo que `docker stats`
	cpus := s.CPUStats.OnlineCPUs
	if cpus == 0 {
		cpus = len(s.CPUStats.CPUUsage.PercpuUsage)
	}
	if cpus == 0 {
		cpus = 1
	}
	out.CPUs = cpus
	cpuDelta := float64(s.CPUStats.CPUUsage.TotalUsage) - float64(s.PreCPUStats.CPUUsage.TotalUsage)
	sysDelta := float64(s.CPUStats.SystemUsage) - float64(s.PreCPUStats.SystemUsage)
	if sysDelta > 0 && cpuDelta > 0 {
		out.CPU = cpuDelta / sysDelta * float64(cpus) * 100
	}

	// Memoria: se descuenta la caché de páginas (cgroup v2: inactive_file, v1: total_inactive_file/cache)
	st := s.MemoryStats.Stats
	cache := st["inactive_file"]
	if cache == 0 {
		cache = st["total_inactive_file"]
	}
	if cache == 0 {
		cache = st["cache"]
	}
	if s.MemoryStats.Usage > cache {
		out.MemUsed = s.MemoryStats.Usage - cache
	}
	out.MemLimit = s.MemoryStats.Limit
	if out.MemLimit > 0 {
		out.MemPct = float64(out.MemUsed) / float64(out.MemLimit) * 100
	}

	for _, n := range s.Networks {
		out.RxTotal += n.RxBytes
		out.TxTotal += n.TxBytes
	}
	for _, e := range s.BlkioStats.IOServiceBytesRecursive {
		switch strings.ToLower(e.Op) {
		case "read":
			out.ReadTotal += e.Value
		case "write":
			out.WriteTotal += e.Value
		}
	}

	d.mu.Lock()
	if p, ok := d.prev[c.ID]; ok {
		dt := now.Sub(p.t).Seconds()
		out.RxSec = rate(out.RxTotal, p.rx, dt)
		out.TxSec = rate(out.TxTotal, p.tx, dt)
		out.ReadSec = rate(out.ReadTotal, p.read, dt)
		out.WriteSec = rate(out.WriteTotal, p.wrte, dt)
	}
	d.prev[c.ID] = counters{t: now, rx: out.RxTotal, tx: out.TxTotal, read: out.ReadTotal, wrte: out.WriteTotal}
	d.mu.Unlock()
	return out, nil
}

func (d *DockerCollector) sample(ctx context.Context, refreshEngine bool) error {
	if d.client == nil {
		return fmt.Errorf("cliente Docker no configurado")
	}
	var engine *EngineInfo
	if refreshEngine {
		e, err := d.loadEngine(ctx)
		if err != nil {
			return err
		}
		engine = e
	}

	var list []apiContainer
	if err := d.client.get(ctx, "/containers/json?all=true", &list); err != nil {
		return err
	}

	var running []apiContainer
	stopped := []StoppedContainer{}
	for _, c := range list {
		if c.State == "running" {
			running = append(running, c)
		} else {
			stopped = append(stopped, StoppedContainer{ID: c.ID, ShortID: c.ID[:12], Name: cleanName(c.Names),
				Image: c.Image, State: c.State, Status: c.Status})
		}
	}

	// Stats en paralelo (cada llamada tarda ~1 s); máximo 16 simultáneas
	results := make([]*ContainerSample, len(running))
	sem := make(chan struct{}, 16)
	var wg sync.WaitGroup
	for i, c := range running {
		wg.Add(1)
		go func(i int, c apiContainer) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if s, err := d.statsFor(ctx, c); err == nil {
				results[i] = &s
			}
		}(i, c)
	}
	wg.Wait()

	now := time.Now()
	containers := []ContainerSample{}
	alive := map[string]bool{}
	for _, r := range results {
		if r != nil {
			containers = append(containers, *r)
			alive[r.ID] = true
		}
	}
	sort.Slice(containers, func(i, j int) bool { return containers[i].Name < containers[j].Name })
	sort.Slice(stopped, func(i, j int) bool { return stopped[i].Name < stopped[j].Name })

	d.mu.Lock()
	defer d.mu.Unlock()
	for _, c := range containers {
		r, ok := d.history[c.ID]
		if !ok {
			r = NewRing[ContainerPoint](d.cfg.HistorySize)
			d.history[c.ID] = r
		}
		r.Push(ContainerPoint{T: now.UnixMilli(), CPU: round1(c.CPU), Mem: c.MemUsed,
			Rx: float64(int64(c.RxSec)), Tx: float64(int64(c.TxSec))})
	}
	for id := range d.history {
		if !alive[id] {
			delete(d.history, id)
			delete(d.prev, id)
		}
	}
	if engine != nil {
		d.state.Engine = engine
	}
	d.state.Available = true
	d.state.Error = ""
	d.state.Containers = containers
	d.state.Stopped = stopped
	d.state.UpdatedAt = now.UnixMilli()
	return nil
}

func (d *DockerCollector) Run(onSample func()) {
	for tick := 0; ; tick++ {
		start := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		d.mu.RLock()
		needEngine := d.state.Engine == nil || tick%20 == 0
		d.mu.RUnlock()
		err := d.sample(ctx, needEngine)
		cancel()
		if err != nil {
			msg := err.Error()
			if strings.Contains(msg, "connect:") || strings.Contains(msg, "dial") {
				msg = fmt.Sprintf("No se pudo conectar a Docker (%s). ¿Está corriendo el daemon y hay permisos sobre el socket?", d.cfg.DockerHost)
			}
			d.mu.Lock()
			d.state.Available = false
			d.state.Error = msg
			d.mu.Unlock()
			if tick%10 == 0 {
				log.Printf("[docker] %s", err)
			}
		}
		onSample()
		if wait := d.cfg.DockerInterval - time.Since(start); wait > 0 {
			time.Sleep(wait)
		}
	}
}

func cleanName(names []string) string {
	if len(names) == 0 {
		return ""
	}
	return strings.TrimPrefix(names[0], "/")
}
