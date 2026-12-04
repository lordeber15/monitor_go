package main

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Config agrupa todas las opciones; todas se leen de variables de entorno.
type Config struct {
	Addr             string
	HostInterval     time.Duration
	DockerInterval   time.Duration
	DockerDFInterval time.Duration
	GPUInterval      time.Duration
	GPUMonitor       bool // false si GPU_MONITOR=off
	HistorySize      int
	DockerHost       string
	ServerName       string
	HostRoot         string

	// Seguridad
	TrustedProxies []*net.IPNet
	CookieSecure   bool
	SessionIdle    time.Duration
	SessionMax     time.Duration
	AdminUser      string
	AdminPassword  string
	AdminReset     bool

	// PostgreSQL
	PG PGConfig

	// Historial persistente
	Retention time.Duration

	// Telegram
	TelegramEnabled bool
	TelegramToken   string
	TelegramChatID  string
	TelegramAPI     string

	// Valores iniciales de alertas (luego se editan desde la web)
	AlertDefaults AlertSettings
}

type PGConfig struct {
	Host, Port, DB, User, Password, SSLMode, Schema string
	MaxConns                                        int32
}

func (p PGConfig) ConnString() string {
	u := url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(p.User, p.Password),
		Host:   net.JoinHostPort(p.Host, p.Port),
		Path:   "/" + p.DB,
	}
	q := url.Values{}
	q.Set("sslmode", p.SSLMode)
	q.Set("application_name", "monitoreo")
	q.Set("connect_timeout", "10")
	u.RawQuery = q.Encode()
	return u.String()
}

func loadConfig() (Config, error) {
	defaultDocker := "unix:///var/run/docker.sock"
	if runtime.GOOS == "windows" {
		defaultDocker = "tcp://localhost:2375"
	}
	c := Config{
		Addr:             env("LISTEN_ADDR", "127.0.0.1:3900"),
		HostInterval:     envDuration("HOST_INTERVAL", 2*time.Second),
		DockerInterval:   envDuration("DOCKER_INTERVAL", 3*time.Second),
		DockerDFInterval: envDuration("DOCKER_DF_INTERVAL", 10*time.Minute),
		GPUInterval:      envDuration("GPU_INTERVAL", 5*time.Second),
		GPUMonitor:       !strings.EqualFold(os.Getenv("GPU_MONITOR"), "off"),
		HistorySize:      envInt("HISTORY_SIZE", 300),
		DockerHost:       env("DOCKER_HOST", defaultDocker),
		ServerName:       os.Getenv("SERVER_NAME"),
		HostRoot:         os.Getenv("HOST_ROOT"),

		CookieSecure:  envBool("COOKIE_SECURE", true),
		SessionIdle:   envDuration("SESSION_IDLE", 30*time.Minute),
		SessionMax:    envDuration("SESSION_MAX", 12*time.Hour),
		AdminUser:     env("ADMIN_USER", "admin"),
		AdminPassword: os.Getenv("ADMIN_PASSWORD"),
		AdminReset:    envBool("ADMIN_RESET_PASSWORD", false),

		PG: PGConfig{
			Host:     os.Getenv("POSTGRES_HOST"),
			Port:     env("POSTGRES_PORT", "5432"),
			DB:       os.Getenv("POSTGRES_DB"),
			User:     os.Getenv("POSTGRES_USER"),
			Password: os.Getenv("POSTGRES_PASSWORD"),
			SSLMode:  env("POSTGRES_SSLMODE", "prefer"),
			Schema:   os.Getenv("POSTGRES_SCHEMA"),
			MaxConns: int32(envInt("POSTGRES_MAX_CONNS", 10)),
		},
		Retention: envDuration("HISTORY_RETENTION", 30*24*time.Hour),

		TelegramEnabled: envBool("TELEGRAM_ENABLED", false),
		TelegramToken:   os.Getenv("TELEGRAM_BOT_TOKEN"),
		TelegramChatID:  os.Getenv("TELEGRAM_CHAT_ID"),
		TelegramAPI:     strings.TrimRight(env("TELEGRAM_API_URL", "https://api.telegram.org"), "/"),
	}

	d := DefaultAlertSettings()
	d.CPU.Value = envFloat("ALERT_CPU", d.CPU.Value)
	d.Mem.Value = envFloat("ALERT_MEM", d.Mem.Value)
	d.Disk.Value = envFloat("ALERT_DISK", d.Disk.Value)
	d.DurationMin = int(envDuration("ALERT_DURATION", time.Duration(d.DurationMin)*time.Minute) / time.Minute)
	d.CooldownMin = int(envDuration("ALERT_COOLDOWN", time.Duration(d.CooldownMin)*time.Minute) / time.Minute)
	c.AlertDefaults = d

	for _, s := range strings.Split(os.Getenv("TRUSTED_PROXY"), ",") {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if !strings.Contains(s, "/") {
			if strings.Contains(s, ":") {
				s += "/128"
			} else {
				s += "/32"
			}
		}
		_, n, err := net.ParseCIDR(s)
		if err != nil {
			return c, fmt.Errorf("TRUSTED_PROXY inválido %q: %w", s, err)
		}
		c.TrustedProxies = append(c.TrustedProxies, n)
	}

	var missing []string
	for k, v := range map[string]string{"POSTGRES_HOST": c.PG.Host, "POSTGRES_DB": c.PG.DB, "POSTGRES_USER": c.PG.User, "POSTGRES_PASSWORD": c.PG.Password} {
		if v == "" {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		return c, fmt.Errorf("faltan variables de entorno: %s", strings.Join(missing, ", "))
	}
	if c.TelegramEnabled && (c.TelegramToken == "" || c.TelegramChatID == "") {
		return c, fmt.Errorf("TELEGRAM_ENABLED=true requiere TELEGRAM_BOT_TOKEN y TELEGRAM_CHAT_ID")
	}
	return c, nil
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(key)); err == nil && v > 0 {
		return v
	}
	return def
}

func envFloat(key string, def float64) float64 {
	if v, err := strconv.ParseFloat(os.Getenv(key), 64); err == nil && v > 0 {
		return v
	}
	return def
}

func envBool(key string, def bool) bool {
	if v, err := strconv.ParseBool(os.Getenv(key)); err == nil {
		return v
	}
	return def
}

// envDuration acepta "30s", "5m", "2h" y también "30d".
func envDuration(key string, def time.Duration) time.Duration {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	if strings.HasSuffix(v, "d") {
		if n, err := strconv.Atoi(strings.TrimSuffix(v, "d")); err == nil && n > 0 {
			return time.Duration(n) * 24 * time.Hour
		}
	}
	if d, err := time.ParseDuration(v); err == nil && d > 0 {
		return d
	}
	return def
}
