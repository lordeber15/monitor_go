package main

import (
	"log"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/disk"
	"github.com/shirou/gopsutil/v4/host"
	"github.com/shirou/gopsutil/v4/load"
	"github.com/shirou/gopsutil/v4/mem"
	"github.com/shirou/gopsutil/v4/net"
)

// ---------- Tipos expuestos al frontend ----------

type HostInfo struct {
	Hostname string `json:"hostname"`
	OS       string `json:"os"`
	Platform string `json:"platform"`
	Kernel   string `json:"kernel"`
	Arch     string `json:"arch"`
	CPUModel string `json:"cpuModel"`
	Cores    int    `json:"cores"`
	Physical int    `json:"physicalCores"`
	Virtual  string `json:"virtualization"`
	BootTime int64  `json:"bootTime"`
}

type Filesystem struct {
	Device  string  `json:"device"`
	Mount   string  `json:"mount"`
	FsType  string  `json:"fsType"`
	Total   uint64  `json:"total"`
	Used    uint64  `json:"used"`
	Free    uint64  `json:"free"`
	Percent float64 `json:"percent"`
}

type Iface struct {
	Name  string  `json:"name"`
	RxSec float64 `json:"rxSec"`
	TxSec float64 `json:"txSec"`
	RxTot uint64  `json:"rxTotal"`
	TxTot uint64  `json:"txTotal"`
}

type HostSample struct {
	T         int64        `json:"t"`
	Uptime    uint64       `json:"uptime"`
	CPU       float64      `json:"cpu"`
	Cores     []float64    `json:"cores"`
	Load      []float64    `json:"load"` // 1, 5, 15 min (nil en Windows)
	MemTotal  uint64       `json:"memTotal"`
	MemUsed   uint64       `json:"memUsed"`
	MemCache  uint64       `json:"memCache"`
	MemPct    float64      `json:"memPct"`
	SwapTotal uint64       `json:"swapTotal"`
	SwapUsed  uint64       `json:"swapUsed"`
	RxSec     float64      `json:"rxSec"`
	TxSec     float64      `json:"txSec"`
	Ifaces    []Iface      `json:"ifaces"`
	ReadSec   float64      `json:"readSec"`
	WriteSec  float64      `json:"writeSec"`
	Disks     []Filesystem `json:"disks"`
}

// HostPoint es la versión compacta para el historial.
type HostPoint struct {
	T   int64   `json:"t"`
	CPU float64 `json:"cpu"`
	Mem float64 `json:"mem"`
	Rx  float64 `json:"rx"`
	Tx  float64 `json:"tx"`
	DR  float64 `json:"dr"`
	DW  float64 `json:"dw"`
}

// ---------- Recolector ----------

var (
	virtualIface = regexp.MustCompile(`(?i)^(lo|veth|docker|br-|virbr|cni|flannel|cali|vethernet|loopback|isatap|teredo)`)
	ignoredFs    = map[string]bool{
		"tmpfs": true, "devtmpfs": true, "overlay": true, "squashfs": true, "proc": true,
		"sysfs": true, "cgroup": true, "cgroup2": true, "nsfs": true, "efivarfs": true,
		"autofs": true, "iso9660": true, "udf": true, "devpts": true, "mqueue": true, "tracefs": true, "debugfs": true,
		"securityfs": true, "pstore": true, "bpf": true, "configfs": true, "fusectl": true,
		"hugetlbfs": true, "binfmt_misc": true, "fuse.lxcfs": true, "nfsd": true, "rpc_pipefs": true,
	}
	// Discos físicos en Linux (se excluyen particiones y dm-* para no contar doble)
	physicalDisk = regexp.MustCompile(`^(sd[a-z]+|vd[a-z]+|xvd[a-z]+|hd[a-z]+|nvme\d+n\d+|mmcblk\d+)$`)
)

type HostCollector struct {
	cfg     Config
	mu      sync.RWMutex
	info    HostInfo
	current *HostSample
	history *Ring[HostPoint]

	prevT    time.Time
	prevNet  map[string]net.IOCountersStat
	prevDisk map[string]disk.IOCountersStat
	tick     int
	disks    []Filesystem
}

func NewHostCollector(cfg Config) *HostCollector {
	return &HostCollector{cfg: cfg, history: NewRing[HostPoint](cfg.HistorySize)}
}

func (h *HostCollector) Info() HostInfo {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.info
}

func (h *HostCollector) Current() *HostSample {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.current
}

func (h *HostCollector) History() []HostPoint {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.history.Slice()
}

func (h *HostCollector) loadInfo() {
	info := HostInfo{Arch: runtime.GOARCH}
	if hi, err := host.Info(); err == nil {
		info.Hostname = hi.Hostname
		info.OS = hi.OS
		info.Platform = strings.TrimSpace(hi.Platform + " " + hi.PlatformVersion)
		info.Kernel = hi.KernelVersion
		info.Arch = hi.KernelArch
		info.Virtual = hi.VirtualizationSystem
		info.BootTime = int64(hi.BootTime)
	}
	if ci, err := cpu.Info(); err == nil && len(ci) > 0 {
		info.CPUModel = strings.TrimSpace(ci[0].ModelName)
	}
	info.Cores, _ = cpu.Counts(true)
	info.Physical, _ = cpu.Counts(false)
	if h.cfg.ServerName != "" {
		info.Hostname = h.cfg.ServerName
	}
	if info.Hostname == "" {
		info.Hostname, _ = os.Hostname()
	}
	h.mu.Lock()
	h.info = info
	h.mu.Unlock()
}

func (h *HostCollector) readDisks() []Filesystem {
	parts, err := disk.Partitions(false)
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	var out []Filesystem
	for _, p := range parts {
		if ignoredFs[p.Fstype] || strings.HasPrefix(p.Mountpoint, "/snap/") {
			continue
		}
		path := p.Mountpoint
		if h.cfg.HostRoot != "" {
			path = filepath.Join(h.cfg.HostRoot, p.Mountpoint)
		}
		u, err := disk.Usage(path)
		if err != nil || u.Total == 0 {
			continue
		}
		key := p.Device + "|" + strconv.FormatUint(u.Total, 10)
		if seen[key] {
			continue // mismo dispositivo montado varias veces (bind mounts)
		}
		seen[key] = true
		out = append(out, Filesystem{
			Device: p.Device, Mount: p.Mountpoint, FsType: p.Fstype,
			Total: u.Total, Used: u.Used, Free: u.Free, Percent: u.UsedPercent,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Mount < out[j].Mount })
	return out
}

func (h *HostCollector) sample() {
	now := time.Now()
	s := &HostSample{T: now.UnixMilli()}

	if up, err := host.Uptime(); err == nil {
		s.Uptime = up
	}
	if cores, err := cpu.Percent(0, true); err == nil && len(cores) > 0 {
		s.Cores = cores
		sum := 0.0
		for _, c := range cores {
			sum += c
		}
		s.CPU = sum / float64(len(cores))
	}
	if runtime.GOOS != "windows" {
		if l, err := load.Avg(); err == nil {
			s.Load = []float64{l.Load1, l.Load5, l.Load15}
		}
	}
	if vm, err := mem.VirtualMemory(); err == nil {
		s.MemTotal = vm.Total
		// Total - Available = memoria realmente ocupada (excluye caché recuperable)
		if vm.Available > 0 && vm.Available <= vm.Total {
			s.MemUsed = vm.Total - vm.Available
		} else {
			s.MemUsed = vm.Used
		}
		s.MemCache = vm.Buffers + vm.Cached
		if vm.Total > 0 {
			s.MemPct = float64(s.MemUsed) / float64(vm.Total) * 100
		}
	}
	if sw, err := mem.SwapMemory(); err == nil {
		s.SwapTotal, s.SwapUsed = sw.Total, sw.Used
	}

	dt := now.Sub(h.prevT).Seconds()
	hasPrev := !h.prevT.IsZero() && dt > 0

	// Red
	if counters, err := net.IOCounters(true); err == nil {
		cur := map[string]net.IOCountersStat{}
		for _, c := range counters {
			if virtualIface.MatchString(c.Name) {
				continue
			}
			cur[c.Name] = c
			ifc := Iface{Name: c.Name, RxTot: c.BytesRecv, TxTot: c.BytesSent}
			if p, ok := h.prevNet[c.Name]; ok && hasPrev {
				ifc.RxSec = rate(c.BytesRecv, p.BytesRecv, dt)
				ifc.TxSec = rate(c.BytesSent, p.BytesSent, dt)
			}
			s.RxSec += ifc.RxSec
			s.TxSec += ifc.TxSec
			s.Ifaces = append(s.Ifaces, ifc)
		}
		sort.Slice(s.Ifaces, func(i, j int) bool { return s.Ifaces[i].Name < s.Ifaces[j].Name })
		h.prevNet = cur
	}

	// E/S de disco
	if io, err := disk.IOCounters(); err == nil {
		for name, c := range io {
			if runtime.GOOS == "linux" && !physicalDisk.MatchString(name) {
				continue
			}
			if p, ok := h.prevDisk[name]; ok && hasPrev {
				s.ReadSec += rate(c.ReadBytes, p.ReadBytes, dt)
				s.WriteSec += rate(c.WriteBytes, p.WriteBytes, dt)
			}
		}
		h.prevDisk = io
	}

	// Uso de discos: cada 5 ciclos (es más costoso y cambia lento)
	if h.tick%5 == 0 || h.disks == nil {
		h.disks = h.readDisks()
	}
	s.Disks = h.disks
	h.tick++
	h.prevT = now

	h.mu.Lock()
	h.current = s
	h.history.Push(HostPoint{
		T: s.T, CPU: round1(s.CPU), Mem: round1(s.MemPct),
		Rx: float64(int64(s.RxSec)), Tx: float64(int64(s.TxSec)),
		DR: float64(int64(s.ReadSec)), DW: float64(int64(s.WriteSec)),
	})
	h.mu.Unlock()
}

// Run muestrea en bucle; onSample se invoca tras cada muestra.
func (h *HostCollector) Run(onSample func()) {
	h.loadInfo()
	cpu.Percent(0, true) // línea base para el primer cálculo de CPU
	h.sample()           // inicializa contadores de red/disco
	t := time.NewTicker(h.cfg.HostInterval)
	defer t.Stop()
	for range t.C {
		func() {
			defer func() {
				if r := recover(); r != nil {
					log.Printf("[host] panic recuperado: %v", r)
				}
			}()
			h.sample()
		}()
		onSample()
	}
}

func rate(cur, prev uint64, dt float64) float64 {
	if cur < prev || dt <= 0 {
		return 0 // contador reiniciado
	}
	return float64(cur-prev) / dt
}

func round1(v float64) float64 { return float64(int64(v*10+0.5)) / 10 }
