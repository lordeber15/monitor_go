package main

import (
	"context"
	"log"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Store agrega las muestras en memoria y guarda 1 punto por minuto en Postgres.
type Store struct {
	cfg    Config
	db     *pgxpool.Pool
	alerts *Alerts

	mu     sync.Mutex
	minute time.Time
	host   hostAgg
	cts    map[string]*ctAgg
	ctMin  time.Time
	gpus   map[int]*gpuAgg
	gpuMin time.Time
}

type gpuAgg struct {
	n, nUtil, nPow   int
	util, utilMax    float64
	pow              float64
	memPct           float64
	memUsed          uint64
	temp             float64
	hasUtil, hasTemp bool
}

type hostAgg struct {
	n                      int
	cpuSum, cpuMax, memPct float64
	memUsed                uint64
	rx, tx, dr, dw         float64
	diskPct                float64
	hasDisk                bool
}

type ctAgg struct {
	n           int
	cpu, rx, tx float64
	mem         uint64
}

func NewStore(cfg Config, db *pgxpool.Pool, alerts *Alerts) *Store {
	return &Store{cfg: cfg, db: db, alerts: alerts, cts: map[string]*ctAgg{}, gpus: map[int]*gpuAgg{}}
}

func (s *Store) AddHost(h *HostSample) {
	if h == nil {
		return
	}
	m := time.UnixMilli(h.T).Truncate(time.Minute)
	s.mu.Lock()
	if !s.minute.IsZero() && m.After(s.minute) && s.host.n > 0 {
		agg, ts := s.host, s.minute
		go s.flushHost(ts, agg)
		s.host = hostAgg{}
	}
	s.minute = m
	a := &s.host
	a.n++
	a.cpuSum += h.CPU
	if h.CPU > a.cpuMax {
		a.cpuMax = h.CPU
	}
	a.memPct, a.memUsed = h.MemPct, h.MemUsed // la memoria se guarda como último valor del minuto
	a.rx += h.RxSec
	a.tx += h.TxSec
	a.dr += h.ReadSec
	a.dw += h.WriteSec
	if root := rootDisk(h.Disks); root != nil {
		a.diskPct, a.hasDisk = root.Percent, true
	}
	s.mu.Unlock()
}

func rootDisk(d []Filesystem) *Filesystem {
	for i := range d {
		if d[i].Mount == "/" {
			return &d[i]
		}
	}
	if len(d) > 0 {
		return &d[0]
	}
	return nil
}

func (s *Store) flushHost(ts time.Time, a hostAgg) {
	n := float64(a.n)
	var disk *float64
	if a.hasDisk {
		disk = &a.diskPct
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := s.db.Exec(ctx, `INSERT INTO host_metrics(ts, cpu_avg, cpu_max, mem_pct, mem_used, rx_bps, tx_bps, disk_read_bps, disk_write_bps, disk_pct)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10) ON CONFLICT (ts) DO NOTHING`,
		ts, a.cpuSum/n, a.cpuMax, a.memPct, int64(a.memUsed), a.rx/n, a.tx/n, a.dr/n, a.dw/n, disk)
	if err != nil {
		log.Printf("[historial] no se pudo guardar métricas del servidor: %v", err)
	}
}

func (s *Store) AddDocker(d DockerState) {
	if !d.Available || d.UpdatedAt == 0 {
		return
	}
	m := time.UnixMilli(d.UpdatedAt).Truncate(time.Minute)
	s.mu.Lock()
	if !s.ctMin.IsZero() && m.After(s.ctMin) && len(s.cts) > 0 {
		aggs, ts := s.cts, s.ctMin
		go s.flushContainers(ts, aggs)
		s.cts = map[string]*ctAgg{}
	}
	s.ctMin = m
	for _, c := range d.Containers {
		a := s.cts[c.Name]
		if a == nil {
			a = &ctAgg{}
			s.cts[c.Name] = a
		}
		a.n++
		a.cpu += c.CPU / float64(max(1, c.CPUs)) // % del total del servidor
		a.mem = c.MemUsed
		a.rx += c.RxSec
		a.tx += c.TxSec
	}
	s.mu.Unlock()
}

func (s *Store) flushContainers(ts time.Time, aggs map[string]*ctAgg) {
	batch := &pgx.Batch{}
	for name, a := range aggs {
		n := float64(a.n)
		batch.Queue(`INSERT INTO container_metrics(ts, name, cpu_pct, mem_used, rx_bps, tx_bps) VALUES($1,$2,$3,$4,$5,$6)
			ON CONFLICT (name, ts) DO NOTHING`, ts, name, a.cpu/n, int64(a.mem), a.rx/n, a.tx/n)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.db.SendBatch(ctx, batch).Close(); err != nil {
		log.Printf("[historial] no se pudo guardar métricas de contenedores: %v", err)
	}
}

func (s *Store) AddDF(df DockerDF) {
	if !df.Available || df.UpdatedAt == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := s.db.Exec(ctx, `INSERT INTO docker_disk_metrics(ts, build_cache, build_cache_reclaimable, images, images_reclaimable, containers)
		VALUES($1,$2,$3,$4,$5,$6) ON CONFLICT (ts) DO NOTHING`, time.UnixMilli(df.UpdatedAt),
		int64(df.BuildCache.Size), int64(df.BuildCache.Reclaimable), int64(df.Images.Size), int64(df.Images.Reclaimable), int64(df.Containers.Size))
	if err != nil {
		log.Printf("[historial] no se pudo guardar el espacio de Docker: %v", err)
	}
}

func (s *Store) AddGPU(g GPUState) {
	if !g.Available || g.UpdatedAt == 0 {
		return
	}
	m := time.UnixMilli(g.UpdatedAt).Truncate(time.Minute)
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.gpuMin.IsZero() && m.After(s.gpuMin) && len(s.gpus) > 0 {
		aggs, ts := s.gpus, s.gpuMin
		go s.flushGPU(ts, aggs)
		s.gpus = map[int]*gpuAgg{}
	}
	s.gpuMin = m
	for _, x := range g.GPUs {
		a := s.gpus[x.Index]
		if a == nil {
			a = &gpuAgg{}
			s.gpus[x.Index] = a
		}
		a.n++
		if x.Util != nil {
			a.nUtil++
			a.util += *x.Util
			a.utilMax = max(a.utilMax, *x.Util)
			a.hasUtil = true
		}
		if x.Power != nil {
			a.nPow++
			a.pow += *x.Power
		}
		if x.Temp != nil {
			a.temp = max(a.temp, *x.Temp)
			a.hasTemp = true
		}
		a.memPct, a.memUsed = x.MemPct, x.MemUsed
	}
}

func (s *Store) flushGPU(ts time.Time, aggs map[int]*gpuAgg) {
	batch := &pgx.Batch{}
	for idx, a := range aggs {
		var util, utilMax, temp, pow *float64
		if a.hasUtil {
			u, m := a.util/float64(a.nUtil), a.utilMax
			util, utilMax = &u, &m
		}
		if a.hasTemp {
			t := a.temp
			temp = &t
		}
		if a.nPow > 0 {
			p := a.pow / float64(a.nPow)
			pow = &p
		}
		batch.Queue(`INSERT INTO gpu_metrics(ts, idx, util_avg, util_max, mem_pct, mem_used, temp_max, power_avg)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8) ON CONFLICT (idx, ts) DO NOTHING`, ts, idx, util, utilMax, a.memPct, int64(a.memUsed), temp, pow)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.db.SendBatch(ctx, batch).Close(); err != nil {
		log.Printf("[historial] no se pudo guardar métricas de GPU: %v", err)
	}
}

// Maintenance: retención del historial y verificación periódica de Postgres.
func (s *Store) Maintenance(ctx context.Context) {
	ping := time.NewTicker(30 * time.Second)
	defer ping.Stop()
	lastCleanup := time.Time{}
	for {
		pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := s.db.Ping(pctx)
		cancel()
		if err != nil {
			s.alerts.EvalDB(false, sanitizeErr(err, s.cfg.PG.Password))
		} else {
			s.alerts.EvalDB(true, "")
			if time.Since(lastCleanup) > 6*time.Hour {
				lastCleanup = time.Now()
				cutoff := time.Now().Add(-s.cfg.Retention)
				s.db.Exec(ctx, "DELETE FROM host_metrics WHERE ts < $1", cutoff)
				s.db.Exec(ctx, "DELETE FROM container_metrics WHERE ts < $1", cutoff)
				s.db.Exec(ctx, "DELETE FROM docker_disk_metrics WHERE ts < $1", cutoff)
				s.db.Exec(ctx, "DELETE FROM gpu_metrics WHERE ts < $1", cutoff)
				s.db.Exec(ctx, "DELETE FROM alert_events WHERE at < now() - interval '90 days'")
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ping.C:
		}
	}
}

// ---------- Consultas de historial ----------

type rangeSpec struct {
	dur    time.Duration
	bucket int // segundos por punto
}

var ranges = map[string]rangeSpec{
	"1h":  {time.Hour, 60},
	"6h":  {6 * time.Hour, 60},
	"24h": {24 * time.Hour, 300},
	"7d":  {7 * 24 * time.Hour, 1800},
	"30d": {30 * 24 * time.Hour, 7200},
}

func parseRange(r *http.Request) (rangeSpec, bool) {
	spec, ok := ranges[r.URL.Query().Get("range")]
	return spec, ok
}

type HistPoint struct {
	T   int64    `json:"t"`
	CPU float64  `json:"cpu"`
	Max float64  `json:"cpuMax,omitempty"`
	Mem float64  `json:"mem"`
	Rx  float64  `json:"rx"`
	Tx  float64  `json:"tx"`
	DR  float64  `json:"dr,omitempty"`
	DW  float64  `json:"dw,omitempty"`
	Dsk *float64 `json:"disk,omitempty"`
}

func (s *Store) HandleHostHistory(w http.ResponseWriter, r *http.Request) {
	spec, ok := parseRange(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "bad_range", "Rango inválido (1h, 6h, 24h, 7d, 30d)")
		return
	}
	rows, err := s.db.Query(r.Context(), `
		SELECT to_timestamp(floor(extract(epoch FROM ts) / $2) * $2) AS b,
		       avg(cpu_avg), max(cpu_max), avg(mem_pct), avg(rx_bps), avg(tx_bps),
		       avg(disk_read_bps), avg(disk_write_bps), avg(disk_pct)
		FROM host_metrics WHERE ts >= $1 GROUP BY b ORDER BY b`, time.Now().Add(-spec.dur), spec.bucket)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "Error al consultar el historial")
		return
	}
	pts, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (HistPoint, error) {
		var p HistPoint
		var t time.Time
		err := row.Scan(&t, &p.CPU, &p.Max, &p.Mem, &p.Rx, &p.Tx, &p.DR, &p.DW, &p.Dsk)
		p.T = t.UnixMilli()
		return p, err
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "Error al leer el historial")
		return
	}
	writeJSON(w, map[string]any{"points": pts, "bucketSec": spec.bucket})
}

func (s *Store) HandleContainerHistory(w http.ResponseWriter, r *http.Request) {
	spec, ok := parseRange(r)
	name := r.URL.Query().Get("name")
	if !ok || name == "" || len(name) > 256 {
		writeError(w, http.StatusBadRequest, "bad_request", "Parámetros inválidos")
		return
	}
	rows, err := s.db.Query(r.Context(), `
		SELECT to_timestamp(floor(extract(epoch FROM ts) / $3) * $3) AS b,
		       avg(cpu_pct), avg(mem_used), avg(rx_bps), avg(tx_bps)
		FROM container_metrics WHERE name = $1 AND ts >= $2 GROUP BY b ORDER BY b`, name, time.Now().Add(-spec.dur), spec.bucket)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "Error al consultar el historial")
		return
	}
	type cp struct {
		T   int64   `json:"t"`
		CPU float64 `json:"cpuN"`
		Mem float64 `json:"mem"`
		Rx  float64 `json:"rx"`
		Tx  float64 `json:"tx"`
	}
	pts, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (cp, error) {
		var p cp
		var t time.Time
		err := row.Scan(&t, &p.CPU, &p.Mem, &p.Rx, &p.Tx)
		p.T = t.UnixMilli()
		return p, err
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "Error al leer el historial")
		return
	}
	writeJSON(w, map[string]any{"points": pts, "bucketSec": spec.bucket})
}

func (s *Store) HandleDockerDiskHistory(w http.ResponseWriter, r *http.Request) {
	spec, ok := parseRange(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "bad_range", "Rango inválido (1h, 6h, 24h, 7d, 30d)")
		return
	}
	// Se calcula cada pocos minutos: el punto de cada intervalo es el último valor (max ≈ último, el tamaño cambia lento)
	rows, err := s.db.Query(r.Context(), `
		SELECT to_timestamp(floor(extract(epoch FROM ts) / $2) * $2) AS b,
		       max(build_cache), max(build_cache_reclaimable), max(images), max(images_reclaimable), max(containers)
		FROM docker_disk_metrics WHERE ts >= $1 GROUP BY b ORDER BY b`, time.Now().Add(-spec.dur), spec.bucket)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "Error al consultar el historial")
		return
	}
	type dp struct {
		T    int64 `json:"t"`
		BC   int64 `json:"bc"`
		BCR  int64 `json:"bcr"`
		Img  int64 `json:"img"`
		ImgR int64 `json:"imgr"`
		Cts  int64 `json:"cts"`
	}
	pts, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (dp, error) {
		var p dp
		var t time.Time
		err := row.Scan(&t, &p.BC, &p.BCR, &p.Img, &p.ImgR, &p.Cts)
		p.T = t.UnixMilli()
		return p, err
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "Error al leer el historial")
		return
	}
	writeJSON(w, map[string]any{"points": pts, "bucketSec": spec.bucket})
}

func (s *Store) HandleGPUHistory(w http.ResponseWriter, r *http.Request) {
	spec, ok := parseRange(r)
	idx, err := strconv.Atoi(r.URL.Query().Get("idx"))
	if !ok || err != nil || idx < 0 || idx > 64 {
		writeError(w, http.StatusBadRequest, "bad_request", "Parámetros inválidos")
		return
	}
	rows, err := s.db.Query(r.Context(), `
		SELECT to_timestamp(floor(extract(epoch FROM ts) / $3) * $3) AS b,
		       avg(util_avg), max(util_max), avg(mem_pct), max(temp_max), avg(power_avg)
		FROM gpu_metrics WHERE idx = $1 AND ts >= $2 GROUP BY b ORDER BY b`, idx, time.Now().Add(-spec.dur), spec.bucket)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "Error al consultar el historial")
		return
	}
	type gp struct {
		T       int64    `json:"t"`
		Util    *float64 `json:"util"`
		UtilMax *float64 `json:"utilMax"`
		Mem     float64  `json:"mem"`
		Temp    *float64 `json:"temp"`
		Power   *float64 `json:"power"`
	}
	pts, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (gp, error) {
		var p gp
		var t time.Time
		err := row.Scan(&t, &p.Util, &p.UtilMax, &p.Mem, &p.Temp, &p.Power)
		p.T = t.UnixMilli()
		return p, err
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "Error al leer el historial")
		return
	}
	writeJSON(w, map[string]any{"points": pts, "bucketSec": spec.bucket})
}
