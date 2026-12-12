package main

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path"
	"sync"
	"syscall"
	"time"
)

//go:embed web
var webFS embed.FS

// Hub reparte eventos SSE a todos los navegadores conectados.
type Hub struct {
	mu      sync.Mutex
	clients map[chan []byte]struct{}
}

func NewHub() *Hub { return &Hub{clients: map[chan []byte]struct{}{}} }

func (h *Hub) Subscribe() chan []byte {
	ch := make(chan []byte, 8)
	h.mu.Lock()
	h.clients[ch] = struct{}{}
	h.mu.Unlock()
	return ch
}

func (h *Hub) Unsubscribe(ch chan []byte) {
	h.mu.Lock()
	delete(h.clients, ch)
	h.mu.Unlock()
}

func (h *Hub) Publish(event string, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		return
	}
	msg := []byte(fmt.Sprintf("event: %s\ndata: %s\n\n", event, data))
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.clients {
		select {
		case ch <- msg:
		default: // cliente lento: se descarta en vez de bloquear
		}
	}
}

func serveStatic(name string) http.HandlerFunc {
	ctype := map[string]string{
		".html": "text/html; charset=utf-8", ".css": "text/css; charset=utf-8",
		".js": "text/javascript; charset=utf-8", ".svg": "image/svg+xml",
	}[path.Ext(name)]
	return func(w http.ResponseWriter, r *http.Request) {
		b, err := webFS.ReadFile("web/" + name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", ctype)
		w.Header().Set("Cache-Control", "no-cache")
		w.Write(b)
	}
}

// healthcheck consulta /healthz en la misma dirección de LISTEN_ADDR (uso: monitoreo healthcheck).
func healthcheck() int {
	host, port, err := net.SplitHostPort(env("LISTEN_ADDR", "127.0.0.1:3900"))
	if err != nil {
		return 1
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	c := http.Client{Timeout: 3 * time.Second}
	resp, err := c.Get("http://" + net.JoinHostPort(host, port) + "/healthz")
	if err != nil {
		return 1
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		os.Exit(healthcheck())
	}
	log.SetFlags(log.LstdFlags)
	cfg, err := loadConfig()
	if err != nil {
		log.Fatalf("configuración: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	db, err := connectDB(ctx, cfg.PG)
	if err != nil {
		log.Fatalf("base de datos: %v", err)
	}
	defer db.Close()

	hostC := NewHostCollector(cfg)
	dockerC := NewDockerCollector(cfg)
	alerts := NewAlerts(cfg, db, func() string { return hostC.Info().Hostname })
	if err := alerts.Load(ctx); err != nil {
		log.Fatalf("alertas: %v", err)
	}
	auth := NewAuth(cfg, db, alerts)
	if err := auth.Bootstrap(ctx); err != nil {
		log.Fatalf("autenticación: %v", err)
	}
	store := NewStore(cfg, db, alerts)
	dfC := NewDFCollector(cfg, dockerC.client)
	gpuC := NewGPUCollector(cfg)
	hub := NewHub()

	go alerts.RunSender(ctx)
	go auth.Janitor(ctx)
	go store.Maintenance(ctx)
	go hostC.Run(func() {
		s := hostC.Current()
		if s == nil {
			return
		}
		hub.Publish("host", s)
		store.AddHost(s)
		alerts.EvalHost(s)
	})
	go dockerC.Run(func() {
		st := dockerC.State()
		hub.Publish("docker", st)
		store.AddDocker(st)
		alerts.EvalDocker(st)
	})

	go dfC.Run(ctx, func(df DockerDF) {
		hub.Publish("dockerdf", df)
		store.AddDF(df)
		alerts.SetDF(df)
	})

	go gpuC.Run(ctx, func(g GPUState) {
		hub.Publish("gpu", g)
		store.AddGPU(g)
		alerts.EvalGPU(g)
	})

	mux := http.NewServeMux()
	req := auth.Require

	// ---- Públicas ----
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	mux.HandleFunc("GET /login", func(w http.ResponseWriter, r *http.Request) {
		if _, err := auth.lookup(r.Context(), r); err == nil {
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		serveStatic("login.html")(w, r)
	})
	for _, f := range []string{"login.js", "styles.css", "theme.js", "favicon.svg"} {
		mux.HandleFunc("GET /"+f, serveStatic(f))
	}
	mux.HandleFunc("POST /api/auth/login", auth.HandleLogin)

	// ---- Requieren sesión (permitidas aunque deba cambiar la contraseña) ----
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		if _, err := auth.lookup(r.Context(), r); err != nil {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		serveStatic("index.html")(w, r)
	})
	mux.HandleFunc("GET /app.js", req(true, serveStatic("app.js")))
	mux.HandleFunc("GET /charts.js", req(true, serveStatic("charts.js")))
	mux.HandleFunc("GET /api/auth/me", req(true, auth.HandleMe))
	mux.HandleFunc("POST /api/auth/logout", req(true, auth.HandleLogout))
	mux.HandleFunc("POST /api/auth/password", req(true, auth.HandlePassword))

	// ---- Requieren sesión completa ----
	mux.HandleFunc("GET /api/snapshot", req(false, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{
			"info":        hostC.Info(),
			"host":        hostC.Current(),
			"hostHistory": hostC.History(),
			"docker":      dockerC.State(),
			"dockerDf":    dfC.State(),
			"gpu":         gpuC.State(),
			"gpuHistory":  gpuC.History(),
			"settings": map[string]any{
				"hostIntervalMs":   cfg.HostInterval.Milliseconds(),
				"dockerIntervalMs": cfg.DockerInterval.Milliseconds(),
				"historySize":      cfg.HistorySize,
				"retentionDays":    int(cfg.Retention.Hours() / 24),
			},
		})
	}))
	mux.HandleFunc("GET /api/containers/{id}/history", req(false, func(w http.ResponseWriter, r *http.Request) {
		h, ok := dockerC.History(r.PathValue("id"))
		if !ok {
			writeError(w, http.StatusNotFound, "not_found", "Contenedor no encontrado")
			return
		}
		writeJSON(w, h)
	}))
	mux.HandleFunc("GET /api/history/host", req(false, store.HandleHostHistory))
	mux.HandleFunc("GET /api/history/container", req(false, store.HandleContainerHistory))
	mux.HandleFunc("GET /api/history/docker-disk", req(false, store.HandleDockerDiskHistory))
	mux.HandleFunc("GET /api/docker/df", req(false, dfC.HandleGet))
	mux.HandleFunc("GET /api/history/gpu", req(false, store.HandleGPUHistory))
	mux.HandleFunc("GET /api/alerts/settings", req(false, alerts.HandleGetSettings))
	mux.HandleFunc("PUT /api/alerts/settings", req(false, alerts.HandlePutSettings))
	mux.HandleFunc("GET /api/alerts/events", req(false, alerts.HandleEvents))
	mux.HandleFunc("POST /api/alerts/test", req(false, alerts.HandleTest))
	mux.HandleFunc("GET /api/audit", req(false, auth.HandleAudit))

	mux.HandleFunc("GET /api/stream", req(false, func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming no soportado", http.StatusInternalServerError)
			return
		}
		sess := sessionFrom(r)
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Accel-Buffering", "no") // nginx: no almacenar en búfer
		// SSE es una conexión larga: se le quita el límite de escritura del servidor
		http.NewResponseController(w).SetWriteDeadline(time.Time{})
		ch := hub.Subscribe()
		defer hub.Unsubscribe(ch)
		fmt.Fprint(w, "retry: 3000\n\n")
		flusher.Flush()
		ping := time.NewTicker(25 * time.Second)
		defer ping.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case msg := <-ch:
				w.Write(msg)
				flusher.Flush()
			case <-ping.C:
				// Revalida la sesión: al cerrar sesión o expirar, el stream se corta
				if !auth.stillValid(r.Context(), sess) {
					fmt.Fprint(w, "event: logout\ndata: {}\n\n")
					flusher.Flush()
					return
				}
				fmt.Fprint(w, ": ping\n\n")
				flusher.Flush()
			}
		}
	}))

	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           securityHeaders(cfg, mux),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    32 << 10,
	}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		srv.Shutdown(sctx)
	}()

	if !cfg.CookieSecure {
		log.Printf("ADVERTENCIA: COOKIE_SECURE=false; úselo solo en pruebas locales sin HTTPS")
	}
	log.Printf("Monitoreo escuchando en %s  (docker: %s, telegram: %v)", cfg.Addr, cfg.DockerHost, alerts.TelegramReady())
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatal(err)
	}
}
