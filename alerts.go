package main

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ---------- Configuración de alertas (editable desde la web) ----------

type Threshold struct {
	Enabled bool    `json:"enabled"`
	Value   float64 `json:"value"`
}

type AlertSettings struct {
	Enabled            bool      `json:"enabled"`
	CPU                Threshold `json:"cpu"`
	Mem                Threshold `json:"mem"`
	Disk               Threshold `json:"disk"`
	Swap               Threshold `json:"swap"`
	DurationMin        int       `json:"durationMin"` // minutos sostenido antes de avisar
	CooldownMin        int       `json:"cooldownMin"` // minutos mínimos entre avisos iguales
	ContainerDown      bool      `json:"containerDown"`
	ContainerUnhealthy bool      `json:"containerUnhealthy"`
	ContainerMem       Threshold `json:"containerMem"` // % del límite de memoria del contenedor
	BuildCacheGB       Threshold `json:"buildCacheGb"` // GB recuperables en la caché de build
	GPUTemp            Threshold `json:"gpuTemp"`      // °C
	GPUMem             Threshold `json:"gpuMem"`       // % de VRAM
	GPUUtil            Threshold `json:"gpuUtil"`      // % de uso sostenido
	IgnoreContainers   []string  `json:"ignoreContainers"`
	DockerDown         bool      `json:"dockerDown"`
	DBDown             bool      `json:"dbDown"`
	LoginFailures      bool      `json:"loginFailures"`
	NewIP              bool      `json:"newIp"`
	NotifyRecovery     bool      `json:"notifyRecovery"`
}

func DefaultAlertSettings() AlertSettings {
	return AlertSettings{
		Enabled:            true,
		CPU:                Threshold{true, 90},
		Mem:                Threshold{true, 90},
		Disk:               Threshold{true, 85},
		Swap:               Threshold{false, 80},
		DurationMin:        5,
		CooldownMin:        30,
		ContainerDown:      true,
		ContainerUnhealthy: true,
		ContainerMem:       Threshold{false, 90},
		BuildCacheGB:       Threshold{true, 20},
		GPUTemp:            Threshold{true, 85},
		GPUMem:             Threshold{true, 90},
		GPUUtil:            Threshold{false, 95},
		IgnoreContainers:   []string{},
		DockerDown:         true,
		DBDown:             true,
		LoginFailures:      true,
		NewIP:              true,
		NotifyRecovery:     true,
	}
}

func (s *AlertSettings) Validate() string {
	if s.GPUTemp.Value < 30 || s.GPUTemp.Value > 120 {
		return "El umbral de temperatura de GPU debe estar entre 30 y 120 °C."
	}
	for name, t := range map[string]Threshold{"CPU": s.CPU, "Memoria": s.Mem, "Disco": s.Disk, "Swap": s.Swap, "Memoria de contenedor": s.ContainerMem,
		"VRAM": s.GPUMem, "uso de GPU": s.GPUUtil} {
		if t.Value < 1 || t.Value > 100 {
			return fmt.Sprintf("El umbral de %s debe estar entre 1 y 100.", name)
		}
	}
	if s.BuildCacheGB.Value < 1 || s.BuildCacheGB.Value > 100000 {
		return "El umbral de la caché de build debe estar entre 1 y 100000 GB."
	}
	if s.DurationMin < 0 || s.DurationMin > 1440 {
		return "La duración debe estar entre 0 y 1440 minutos."
	}
	if s.CooldownMin < 1 || s.CooldownMin > 1440 {
		return "El tiempo entre avisos debe estar entre 1 y 1440 minutos."
	}
	clean := []string{}
	for _, n := range s.IgnoreContainers {
		n = strings.TrimSpace(n)
		if n == "" {
			continue
		}
		if len(n) > 128 || strings.ContainsAny(n, "<>\"'") {
			return "Nombre de contenedor a ignorar inválido."
		}
		clean = append(clean, n)
	}
	if len(clean) > 100 {
		return "Demasiados contenedores ignorados."
	}
	s.IgnoreContainers = clean
	return ""
}

// ---------- Motor de alertas ----------

type condState struct {
	since        time.Time // desde cuándo se cumple la condición
	active       bool      // alerta disparada
	notified     bool      // el disparo se envió a Telegram
	clearSince   time.Time // desde cuándo volvió a la normalidad
	lastNotified time.Time
	firedAt      time.Time // cuándo se disparó la alerta
	message      string
	severity     string
}

type ActiveAlert struct {
	Key      string    `json:"key"`
	Kind     string    `json:"kind"`
	Severity string    `json:"severity"`
	Message  string    `json:"message"`
	Since    time.Time `json:"since"`
}

type Alerts struct {
	cfg      Config
	db       *pgxpool.Pool
	hostname func() string

	mu       sync.Mutex
	settings AlertSettings
	conds    map[string]*condState
	secLast  map[string]time.Time
	prevRun  map[string]bool // contenedores vistos en ejecución
	df       DockerDF        // último cálculo de espacio de Docker
	queue    chan string
	tgClient *http.Client
}

func NewAlerts(cfg Config, db *pgxpool.Pool, hostname func() string) *Alerts {
	a := &Alerts{
		cfg: cfg, db: db, hostname: hostname,
		settings: cfg.AlertDefaults,
		conds:    map[string]*condState{},
		secLast:  map[string]time.Time{},
		queue:    make(chan string, 100),
		tgClient: &http.Client{Timeout: 15 * time.Second},
	}
	return a
}

func (a *Alerts) Load(ctx context.Context) error {
	var raw []byte
	err := a.db.QueryRow(ctx, "SELECT value FROM settings WHERE key='alerts'").Scan(&raw)
	if err == pgx.ErrNoRows {
		b, _ := json.Marshal(a.cfg.AlertDefaults)
		_, err = a.db.Exec(ctx, "INSERT INTO settings(key, value) VALUES('alerts', $1)", b)
		return err
	}
	if err != nil {
		return err
	}
	s := DefaultAlertSettings() // los campos nuevos toman su valor por defecto
	if err := json.Unmarshal(raw, &s); err != nil {
		return err
	}
	if msg := s.Validate(); msg != "" {
		log.Printf("[alertas] configuración guardada inválida (%s); se usan valores por defecto", msg)
		s = a.cfg.AlertDefaults
	}
	a.mu.Lock()
	a.settings = s
	a.mu.Unlock()
	return a.restoreOpen(ctx)
}

// restoreOpen recupera las alertas que quedaron abiertas antes de un reinicio, para que
// al normalizarse se registre y se avise la recuperación (el estado vive en memoria).
func (a *Alerts) restoreOpen(ctx context.Context) error {
	rows, err := a.db.Query(ctx, `SELECT key, severity, message, notified, at FROM (
		SELECT DISTINCT ON (key) key, severity, state, message, notified, at
		FROM alert_events WHERE state IN ('firing','resolved') AND at > now() - interval '7 days'
		ORDER BY key, at DESC) last WHERE state = 'firing'`)
	if err != nil {
		return err
	}
	defer rows.Close()
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for rows.Next() {
		var key, sev, msg string
		var notified bool
		var at time.Time
		if err := rows.Scan(&key, &sev, &msg, &notified, &at); err != nil {
			return err
		}
		st := &condState{active: true, notified: notified, message: msg, severity: sev, firedAt: at}
		if notified {
			st.lastNotified = at
		}
		a.conds[key] = st
		n++
	}
	if n > 0 {
		log.Printf("[alertas] %d alerta(s) abierta(s) recuperada(s) tras el reinicio", n)
	}
	return rows.Err()
}

func (a *Alerts) Settings() AlertSettings {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.settings
}

func (a *Alerts) TelegramReady() bool {
	return a.cfg.TelegramEnabled && a.cfg.TelegramToken != "" && a.cfg.TelegramChatID != ""
}

// eval actualiza una condición. Debe llamarse con a.mu tomado.
func (a *Alerts) eval(key, kind, severity string, cond bool, hold time.Duration, msg, recoveryMsg string) {
	now := time.Now()
	st, ok := a.conds[key]
	if !ok {
		st = &condState{}
		a.conds[key] = st
	}
	cooldown := time.Duration(a.settings.CooldownMin) * time.Minute
	if cond {
		st.clearSince = time.Time{}
		if st.since.IsZero() {
			st.since = now
		}
		st.message, st.severity = msg, severity
		if !st.active && now.Sub(st.since) >= hold {
			st.active = true
			st.firedAt = now
			notify := a.settings.Enabled && now.Sub(st.lastNotified) >= cooldown
			if notify {
				st.lastNotified = now
			}
			st.notified = notify
			a.record(key, kind, severity, "firing", msg, notify)
		}
		return
	}
	st.since = time.Time{}
	if st.active {
		// Histéresis: debe mantenerse normal un tiempo antes de darla por resuelta (evita parpadeo)
		if st.clearSince.IsZero() {
			st.clearSince = now
		}
		if now.Sub(st.clearSince) < resolveHold {
			return
		}
		st.active = false
		st.clearSince = time.Time{}
		// Solo se avisa la recuperación si la alerta llegó a enviarse
		notify := a.settings.Enabled && a.settings.NotifyRecovery && st.notified
		a.record(key, kind, "good", "resolved", recoveryMsg, notify)
	}
	if !st.active && now.Sub(st.lastNotified) > cooldown {
		delete(a.conds, key)
	}
}

// Tiempo que una condición debe mantenerse normal para considerar resuelta la alerta.
const resolveHold = 30 * time.Second

func forDuration(min int) string {
	if min <= 0 {
		return ""
	}
	return fmt.Sprintf(" durante %d min", min)
}

func (a *Alerts) record(key, kind, severity, state, msg string, notify bool) {
	text := msg
	if notify {
		icon := map[string]string{"critical": "🔴", "warning": "🟠", "good": "✅"}[severity]
		if state == "resolved" {
			icon = "✅"
		}
		select {
		case a.queue <- fmt.Sprintf("%s <b>%s</b>\n%s", icon, esc(a.hostname()), text):
		default:
			log.Printf("[alertas] cola de Telegram llena, se descarta: %s", key)
		}
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := a.db.Exec(ctx, "INSERT INTO alert_events(key, kind, severity, state, message, notified) VALUES($1,$2,$3,$4,$5,$6)",
			key, kind, severity, state, stripTags(msg), notify && a.TelegramReady())
		if err != nil {
			log.Printf("[alertas] no se pudo guardar el evento: %v", err)
		}
	}()
}

func (a *Alerts) ignored(name string) bool {
	for _, n := range a.settings.IgnoreContainers {
		if strings.EqualFold(n, name) || (strings.HasSuffix(n, "*") && strings.HasPrefix(strings.ToLower(name), strings.ToLower(strings.TrimSuffix(n, "*")))) {
			return true
		}
	}
	return false
}

func (a *Alerts) EvalHost(s *HostSample) {
	if s == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	st := a.settings
	hold := time.Duration(st.DurationMin) * time.Minute

	a.eval("cpu", "cpu", "critical", st.CPU.Enabled && s.CPU >= st.CPU.Value, hold,
		fmt.Sprintf("CPU al <b>%.1f%%</b> (umbral %.0f%%)%s.", s.CPU, st.CPU.Value, forDuration(st.DurationMin)),
		fmt.Sprintf("CPU normalizada: %.1f%%.", s.CPU))
	a.eval("mem", "mem", "critical", st.Mem.Enabled && s.MemPct >= st.Mem.Value, hold,
		fmt.Sprintf("Memoria al <b>%.1f%%</b> (%s de %s; umbral %.0f%%).", s.MemPct, fmtBytes(s.MemUsed), fmtBytes(s.MemTotal), st.Mem.Value),
		fmt.Sprintf("Memoria normalizada: %.1f%%.", s.MemPct))
	if s.SwapTotal > 0 {
		sp := float64(s.SwapUsed) / float64(s.SwapTotal) * 100
		a.eval("swap", "swap", "warning", st.Swap.Enabled && sp >= st.Swap.Value, hold,
			fmt.Sprintf("Swap al <b>%.1f%%</b> (umbral %.0f%%).", sp, st.Swap.Value),
			fmt.Sprintf("Swap normalizada: %.1f%%.", sp))
	}
	seen := map[string]bool{}
	for _, d := range s.Disks {
		key := "disk:" + d.Mount
		seen[key] = true
		// El disco cambia lento: se avisa sin esperar la duración sostenida
		a.eval(key, "disk", "critical", st.Disk.Enabled && d.Percent >= st.Disk.Value, 0,
			fmt.Sprintf("Disco <b>%s</b> al <b>%.1f%%</b> (libre %s; umbral %.0f%%).%s", esc(d.Mount), d.Percent, fmtBytes(d.Free), st.Disk.Value, a.dockerHint(d.Mount, s.Disks)),
			fmt.Sprintf("Disco %s normalizado: %.1f%%.", esc(d.Mount), d.Percent))
	}
	for k := range a.conds {
		if strings.HasPrefix(k, "disk:") && !seen[k] {
			delete(a.conds, k)
		}
	}
}

func (a *Alerts) EvalDocker(d DockerState) {
	a.mu.Lock()
	defer a.mu.Unlock()
	st := a.settings
	hold := time.Duration(st.DurationMin) * time.Minute

	a.eval("docker", "docker", "critical", st.DockerDown && !d.Available, time.Minute,
		"No se puede consultar Docker: "+esc(d.Error), "Docker vuelve a responder.")
	if !d.Available {
		return // sin datos fiables no se evalúan contenedores
	}

	running := map[string]bool{}
	for _, c := range d.Containers {
		running[c.Name] = true
		if a.ignored(c.Name) {
			continue
		}
		a.eval("ct_health:"+c.Name, "container_unhealthy", "critical", st.ContainerUnhealthy && c.Health == "unhealthy", time.Minute,
			fmt.Sprintf("Contenedor <b>%s</b> está <b>no saludable</b> (healthcheck).", esc(c.Name)),
			fmt.Sprintf("Contenedor %s vuelve a estar saludable.", esc(c.Name)))
		a.eval("ct_mem:"+c.Name, "container_mem", "warning", st.ContainerMem.Enabled && c.MemLimit > 0 && c.MemPct >= st.ContainerMem.Value, hold,
			fmt.Sprintf("Contenedor <b>%s</b> usa <b>%.1f%%</b> de su límite de memoria (%s de %s).", esc(c.Name), c.MemPct, fmtBytes(c.MemUsed), fmtBytes(c.MemLimit)),
			fmt.Sprintf("Memoria del contenedor %s normalizada.", esc(c.Name)))
	}

	stoppedStatus := map[string]string{}
	for _, c := range d.Stopped {
		stoppedStatus[c.Name] = c.Status
	}
	if a.prevRun == nil { // primera muestra: solo se toma la línea base
		a.prevRun = running
		return
	}
	// Se vigilan los que estaban en ejecución y los que ya tienen una alerta abierta
	watch := map[string]bool{}
	for name := range a.prevRun {
		watch[name] = true
	}
	for k := range a.conds {
		if strings.HasPrefix(k, "ct_down:") {
			watch[strings.TrimPrefix(k, "ct_down:")] = true
		}
	}
	for name := range watch {
		key := "ct_down:" + name
		if a.ignored(name) {
			delete(a.conds, key)
			continue
		}
		status, exists := stoppedStatus[name]
		if !exists {
			status = "eliminado"
		}
		// 30 s de gracia para no avisar en recreaciones (docker compose up -d)
		a.eval(key, "container_down", "critical", st.ContainerDown && !running[name], 30*time.Second,
			fmt.Sprintf("Contenedor <b>%s</b> se detuvo (%s).", esc(name), esc(status)),
			fmt.Sprintf("Contenedor %s vuelve a estar en ejecución.", esc(name)))
		// Eliminado del todo: se sigue vigilando 24 h por si se recrea con el mismo nombre
		// (docker compose up --build); pasado ese tiempo se olvida sin avisar.
		if c := a.conds[key]; c != nil && c.active && !running[name] && !exists && time.Since(c.firedAt) > 24*time.Hour {
			delete(a.conds, key)
		}
	}
	a.prevRun = running
}

// EvalGPU evalúa temperatura, VRAM y uso de cada GPU.
func (a *Alerts) EvalGPU(g GPUState) {
	if !g.Available {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	st := a.settings
	hold := time.Duration(st.DurationMin) * time.Minute
	for _, x := range g.GPUs {
		id := strconv.Itoa(x.Index)
		name := fmt.Sprintf("GPU %d (%s)", x.Index, esc(x.Name))
		if x.Temp != nil {
			// La temperatura sube rápido pero puede tener picos: se exige 1 min sostenido
			a.eval("gpu_temp:"+id, "gpu_temp", "critical", st.GPUTemp.Enabled && *x.Temp >= st.GPUTemp.Value, time.Minute,
				fmt.Sprintf("%s a <b>%.0f °C</b> (umbral %.0f °C).", name, *x.Temp, st.GPUTemp.Value),
				fmt.Sprintf("Temperatura de %s normalizada: %.0f °C.", name, *x.Temp))
		}
		if x.MemTotal > 0 {
			a.eval("gpu_mem:"+id, "gpu_mem", "warning", st.GPUMem.Enabled && x.MemPct >= st.GPUMem.Value, hold,
				fmt.Sprintf("VRAM de %s al <b>%.1f%%</b> (%s de %s; umbral %.0f%%).", name, x.MemPct, fmtBytes(x.MemUsed), fmtBytes(x.MemTotal), st.GPUMem.Value),
				fmt.Sprintf("VRAM de %s normalizada: %.1f%%.", name, x.MemPct))
		}
		if x.Util != nil {
			a.eval("gpu_util:"+id, "gpu_util", "warning", st.GPUUtil.Enabled && *x.Util >= st.GPUUtil.Value, hold,
				fmt.Sprintf("Uso de %s al <b>%.0f%%</b> (umbral %.0f%%)%s.", name, *x.Util, st.GPUUtil.Value, forDuration(st.DurationMin)),
				fmt.Sprintf("Uso de %s normalizado: %.0f%%.", name, *x.Util))
		}
	}
}

// SetDF guarda el último cálculo de espacio de Docker y evalúa la alerta de caché de build.
func (a *Alerts) SetDF(df DockerDF) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.df = df
	if !df.Available {
		return // sin datos no se cambia el estado de la alerta
	}
	st := a.settings
	limit := uint64(st.BuildCacheGB.Value * (1 << 30))
	bc := df.BuildCache
	a.eval("docker_buildcache", "docker_space", "warning", st.BuildCacheGB.Enabled && bc.Reclaimable >= limit, 0,
		fmt.Sprintf("La caché de build de Docker tiene <b>%s</b> recuperables (ocupa %s; umbral %.0f GB).\nLibérela con: <code>docker builder prune</code>",
			fmtBytes(bc.Reclaimable), fmtBytes(bc.Size), st.BuildCacheGB.Value),
		fmt.Sprintf("Caché de build de Docker por debajo del umbral (%s recuperables).", fmtBytes(bc.Reclaimable)))
}

// dockerHint añade a la alerta de disco cuánto se puede liberar si Docker guarda sus datos en ese montaje.
func (a *Alerts) dockerHint(mount string, disks []Filesystem) string {
	df := a.df
	if !df.Available || df.RootDir == "" || mountOf(df.RootDir, disks) != mount {
		return ""
	}
	const minUseful = 100 << 20 // no sugerir limpiezas de menos de 100 MB
	var b strings.Builder
	for _, it := range []struct {
		n   uint64
		txt string
		cmd string
	}{
		{df.BuildCache.Reclaimable, "caché de build", "docker builder prune"},
		{df.Images.Reclaimable, "imágenes sin uso", "docker image prune -a"},
		{df.Containers.Reclaimable, "contenedores detenidos", "docker container prune"},
	} {
		if it.n >= minUseful {
			fmt.Fprintf(&b, "\n• %s: %s → <code>%s</code>", fmtBytes(it.n), it.txt, it.cmd)
		}
	}
	if b.Len() == 0 {
		return ""
	}
	return "\nDocker (" + esc(df.RootDir) + ") puede liberar:" + b.String()
}

// mountOf devuelve el montaje que contiene la ruta (el prefijo más largo).
func mountOf(path string, disks []Filesystem) string {
	best := ""
	for _, d := range disks {
		m := d.Mount
		if (path == m || m == "/" || strings.HasPrefix(path, strings.TrimSuffix(m, "/")+"/")) && len(m) > len(best) {
			best = m
		}
	}
	return best
}

func (a *Alerts) EvalDB(ok bool, errMsg string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.eval("db", "db", "critical", a.settings.DBDown && !ok, time.Minute,
		"No hay conexión con PostgreSQL: "+esc(errMsg), "La conexión con PostgreSQL se restableció.")
}

// Security envía avisos de seguridad (respetan el tiempo entre avisos por clave).
func (a *Alerts) Security(key, kind, msg string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	st := a.settings
	enabled := (kind == "new_ip" && st.NewIP) || (kind != "new_ip" && st.LoginFailures)
	cooldown := time.Duration(st.CooldownMin) * time.Minute
	notify := st.Enabled && enabled && time.Since(a.secLast[key]) >= cooldown
	if notify {
		a.secLast[key] = time.Now()
	}
	a.record(key, kind, "warning", "info", msg, notify)
}

func (a *Alerts) Active() []ActiveAlert {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := []ActiveAlert{}
	for k, s := range a.conds {
		if s.active {
			kind := strings.SplitN(k, ":", 2)[0]
			out = append(out, ActiveAlert{Key: k, Kind: kind, Severity: s.severity, Message: stripTags(s.message), Since: s.since})
		}
	}
	return out
}

// ---------- Telegram ----------

func (a *Alerts) RunSender(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case msg := <-a.queue:
			if !a.TelegramReady() {
				continue
			}
			if err := a.sendTelegram(ctx, msg); err != nil {
				log.Printf("[telegram] %v", err)
			}
		}
	}
}

func (a *Alerts) sendTelegram(ctx context.Context, text string) error {
	endpoint := fmt.Sprintf("%s/bot%s/sendMessage", a.cfg.TelegramAPI, a.cfg.TelegramToken)
	form := url.Values{
		"chat_id":                  {a.cfg.TelegramChatID},
		"text":                     {text},
		"parse_mode":               {"HTML"},
		"disable_web_page_preview": {"true"},
	}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err := a.tgClient.Do(req)
		if err != nil {
			// El error de net/http incluye la URL con el token: no se registra tal cual
			lastErr = fmt.Errorf("error de red al contactar Telegram")
		} else {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			var r struct {
				OK          bool   `json:"ok"`
				Description string `json:"description"`
				Parameters  struct {
					RetryAfter int `json:"retry_after"`
				} `json:"parameters"`
			}
			json.Unmarshal(body, &r)
			if r.OK {
				return nil
			}
			lastErr = fmt.Errorf("Telegram respondió %d: %s", resp.StatusCode, r.Description)
			if resp.StatusCode == 429 && r.Parameters.RetryAfter > 0 {
				time.Sleep(time.Duration(r.Parameters.RetryAfter) * time.Second)
				continue
			}
			if resp.StatusCode >= 400 && resp.StatusCode < 500 {
				return lastErr // token o chat inválido: no reintentar
			}
		}
		time.Sleep(time.Duration(2<<attempt) * time.Second)
	}
	return lastErr
}

// ---------- Handlers HTTP ----------

func (a *Alerts) HandleGetSettings(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{
		"settings":       a.Settings(),
		"telegram":       a.TelegramReady(),
		"telegramChatId": maskChat(a.cfg.TelegramChatID),
	})
}

func (a *Alerts) HandlePutSettings(w http.ResponseWriter, r *http.Request) {
	var s AlertSettings
	if !readJSON(w, r, &s) {
		return
	}
	if msg := s.Validate(); msg != "" {
		writeError(w, http.StatusBadRequest, "invalid", msg)
		return
	}
	b, _ := json.Marshal(s)
	if _, err := a.db.Exec(r.Context(), `INSERT INTO settings(key, value, updated_at) VALUES('alerts', $1, now())
		ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value, updated_at=now()`, b); err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "No se pudo guardar")
		return
	}
	a.mu.Lock()
	a.settings = s
	a.mu.Unlock()
	if sess := sessionFrom(r); sess != nil {
		a.db.Exec(r.Context(), "INSERT INTO audit_log(event, username, ip, detail) VALUES('settings_changed',$1,$2,'alertas')",
			sess.Username, clientIP(r, a.cfg.TrustedProxies))
	}
	writeJSON(w, map[string]any{"ok": true, "settings": s})
}

func (a *Alerts) HandleTest(w http.ResponseWriter, r *http.Request) {
	if !a.TelegramReady() {
		writeError(w, http.StatusBadRequest, "telegram_disabled", "Telegram no está configurado en el .env (TELEGRAM_ENABLED, TELEGRAM_BOT_TOKEN, TELEGRAM_CHAT_ID).")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	err := a.sendTelegram(ctx, fmt.Sprintf("🧪 <b>%s</b>\nMensaje de prueba del panel de monitoreo.", esc(a.hostname())))
	if err != nil {
		writeError(w, http.StatusBadGateway, "telegram_error", err.Error())
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

func (a *Alerts) HandleEvents(w http.ResponseWriter, r *http.Request) {
	rows, err := a.db.Query(r.Context(), "SELECT at, kind, severity, state, message, notified FROM alert_events ORDER BY at DESC LIMIT 100")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "Error interno")
		return
	}
	type ev struct {
		At       time.Time `json:"at"`
		Kind     string    `json:"kind"`
		Severity string    `json:"severity"`
		State    string    `json:"state"`
		Message  string    `json:"message"`
		Notified bool      `json:"notified"`
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (ev, error) {
		var e ev
		err := row.Scan(&e.At, &e.Kind, &e.Severity, &e.State, &e.Message, &e.Notified)
		return e, err
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "Error interno")
		return
	}
	writeJSON(w, map[string]any{"events": list, "active": a.Active()})
}

// ---------- utilidades ----------

func esc(s string) string { return html.EscapeString(s) }

func stripTags(s string) string {
	s = strings.NewReplacer("<b>", "", "</b>", "", "<code>", "", "</code>", "").Replace(s)
	return html.UnescapeString(s)
}

func maskChat(id string) string {
	if len(id) <= 4 {
		return id
	}
	return strings.Repeat("•", len(id)-4) + id[len(id)-4:]
}

func fmtBytes(b uint64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := uint64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(b)/float64(div), "KMGTPE"[exp])
}
