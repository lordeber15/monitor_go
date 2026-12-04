package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/argon2"
)

// ---------- Argon2id ----------

const (
	argonTime    = 3
	argonMemory  = 64 * 1024 // 64 MB
	argonThreads = 2
	argonKeyLen  = 32
	minPassLen   = 12
	maxFailures  = 5                // intentos fallidos antes de bloquear la cuenta
	lockDuration = 15 * time.Minute // duración del bloqueo
)

// Un solo cálculo de Argon2 (64 MB) a la vez: limita la memoria y frena ataques de fuerza bruta en paralelo.
var argonSem = make(chan struct{}, 1)

func hashPassword(pw string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	argonSem <- struct{}{}
	key := argon2.IDKey([]byte(pw), salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	<-argonSem
	b64 := base64.RawStdEncoding
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version, argonMemory, argonTime, argonThreads,
		b64.EncodeToString(salt), b64.EncodeToString(key)), nil
}

func verifyPassword(pw, encoded string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[1] != "argon2id" {
		return false
	}
	var m, t uint32
	var p uint8
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &m, &t, &p); err != nil {
		return false
	}
	b64 := base64.RawStdEncoding
	salt, err1 := b64.DecodeString(parts[4])
	want, err2 := b64.DecodeString(parts[5])
	if err1 != nil || err2 != nil {
		return false
	}
	argonSem <- struct{}{}
	got := argon2.IDKey([]byte(pw), salt, t, m, p, uint32(len(want)))
	<-argonSem
	return subtle.ConstantTimeCompare(got, want) == 1
}

func validateNewPassword(username, pw string) string {
	if utf8.RuneCountInString(pw) < minPassLen {
		return fmt.Sprintf("La contraseña debe tener al menos %d caracteres.", minPassLen)
	}
	if len(pw) > 256 {
		return "La contraseña es demasiado larga."
	}
	if strings.Contains(strings.ToLower(pw), strings.ToLower(username)) {
		return "La contraseña no puede contener el nombre de usuario."
	}
	classes := 0
	for _, f := range []func(rune) bool{isLower, isUpper, isDigit, isOther} {
		for _, r := range pw {
			if f(r) {
				classes++
				break
			}
		}
	}
	if classes < 3 {
		return "Use al menos 3 de: minúsculas, mayúsculas, números y símbolos."
	}
	return ""
}

func isLower(r rune) bool { return r >= 'a' && r <= 'z' }
func isUpper(r rune) bool { return r >= 'A' && r <= 'Z' }
func isDigit(r rune) bool { return r >= '0' && r <= '9' }
func isOther(r rune) bool { return !isLower(r) && !isUpper(r) && !isDigit(r) }

func randomToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func tokenHash(tok string) []byte {
	h := sha256.Sum256([]byte(tok))
	return h[:]
}

// ---------- Servicio de autenticación ----------

type Session struct {
	UserID       int64
	Username     string
	CSRF         string
	MustChange   bool
	CreatedAt    time.Time
	LastSeen     time.Time
	tokenHashVal []byte
}

type ctxKey struct{}

func sessionFrom(r *http.Request) *Session {
	s, _ := r.Context().Value(ctxKey{}).(*Session)
	return s
}

type Auth struct {
	cfg        Config
	db         *pgxpool.Pool
	alerts     *Alerts
	ipFails    *RateLimiter // intentos fallidos por IP
	ipRequests *RateLimiter // peticiones de login por IP (cualquier resultado)
	dummyHash  string
}

func NewAuth(cfg Config, db *pgxpool.Pool, alerts *Alerts) *Auth {
	dummy, _ := hashPassword(randomToken(16))
	return &Auth{
		cfg: cfg, db: db, alerts: alerts,
		ipFails:    NewRateLimiter(10, 15*time.Minute),
		ipRequests: NewRateLimiter(30, time.Minute),
		dummyHash:  dummy,
	}
}

func (a *Auth) cookieName() string {
	if a.cfg.CookieSecure {
		return "__Host-mon_session" // el prefijo __Host- exige Secure, Path=/ y sin Domain
	}
	return "mon_session"
}

func (a *Auth) audit(ctx context.Context, event, user, ip, detail string) {
	_, err := a.db.Exec(ctx, "INSERT INTO audit_log(event, username, ip, detail) VALUES($1,$2,$3,$4)", event, user, ip, detail)
	if err != nil {
		log.Printf("[auth] no se pudo registrar auditoría: %v", err)
	}
}

// Bootstrap crea el admin inicial desde ADMIN_USER / ADMIN_PASSWORD.
func (a *Auth) Bootstrap(ctx context.Context) error {
	var count int
	if err := a.db.QueryRow(ctx, "SELECT count(*) FROM users").Scan(&count); err != nil {
		return err
	}
	if count == 0 {
		if a.cfg.AdminPassword == "" {
			return errors.New("no existe ningún usuario: defina ADMIN_USER y ADMIN_PASSWORD para crear el administrador")
		}
		if msg := validateNewPassword(a.cfg.AdminUser, a.cfg.AdminPassword); msg != "" {
			return fmt.Errorf("ADMIN_PASSWORD no cumple la política: %s", msg)
		}
		h, err := hashPassword(a.cfg.AdminPassword)
		if err != nil {
			return err
		}
		if _, err := a.db.Exec(ctx, "INSERT INTO users(username, password_hash, must_change_password) VALUES($1,$2,TRUE)", a.cfg.AdminUser, h); err != nil {
			return err
		}
		a.audit(ctx, "admin_created", a.cfg.AdminUser, "", "creado desde variables de entorno")
		log.Printf("[auth] administrador %q creado; deberá cambiar la contraseña en el primer ingreso", a.cfg.AdminUser)
		return nil
	}
	if a.cfg.AdminReset {
		if a.cfg.AdminPassword == "" {
			return errors.New("ADMIN_RESET_PASSWORD=true requiere ADMIN_PASSWORD")
		}
		if msg := validateNewPassword(a.cfg.AdminUser, a.cfg.AdminPassword); msg != "" {
			return fmt.Errorf("ADMIN_PASSWORD no cumple la política: %s", msg)
		}
		h, err := hashPassword(a.cfg.AdminPassword)
		if err != nil {
			return err
		}
		tag, err := a.db.Exec(ctx, `UPDATE users SET password_hash=$2, must_change_password=TRUE, failed_attempts=0,
			locked_until=NULL, password_changed_at=now() WHERE username=$1`, a.cfg.AdminUser, h)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("ADMIN_RESET_PASSWORD: no existe el usuario %q", a.cfg.AdminUser)
		}
		a.db.Exec(ctx, "DELETE FROM sessions")
		a.audit(ctx, "admin_reset", a.cfg.AdminUser, "", "contraseña restablecida desde variables de entorno")
		log.Printf("[auth] contraseña de %q restablecida. Quite ADMIN_RESET_PASSWORD del .env.", a.cfg.AdminUser)
	}
	return nil
}

// ---------- Sesiones ----------

func (a *Auth) createSession(ctx context.Context, w http.ResponseWriter, r *http.Request, userID int64, ip string) error {
	tok := randomToken(32)
	csrf := randomToken(32)
	ua := r.UserAgent()
	if len(ua) > 300 {
		ua = ua[:300]
	}
	_, err := a.db.Exec(ctx, `INSERT INTO sessions(id_hash, user_id, csrf_token, ip, user_agent, expires_at)
		VALUES($1,$2,$3,$4,$5,$6)`, tokenHash(tok), userID, csrf, ip, ua, time.Now().Add(a.cfg.SessionMax))
	if err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{
		Name: a.cookieName(), Value: tok, Path: "/", HttpOnly: true,
		Secure: a.cfg.CookieSecure, SameSite: http.SameSiteStrictMode,
		MaxAge: int(a.cfg.SessionMax.Seconds()),
	})
	return nil
}

func (a *Auth) clearCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: a.cookieName(), Value: "", Path: "/", HttpOnly: true,
		Secure: a.cfg.CookieSecure, SameSite: http.SameSiteStrictMode, MaxAge: -1})
}

// lookup valida el token de la cookie; renueva last_seen como máximo una vez por minuto.
func (a *Auth) lookup(ctx context.Context, r *http.Request) (*Session, error) {
	c, err := r.Cookie(a.cookieName())
	if err != nil || c.Value == "" || len(c.Value) > 100 {
		return nil, errors.New("sin sesión")
	}
	h := tokenHash(c.Value)
	s := &Session{tokenHashVal: h}
	var expires time.Time
	err = a.db.QueryRow(ctx, `SELECT s.user_id, u.username, s.csrf_token, u.must_change_password, s.created_at, s.last_seen_at, s.expires_at
		FROM sessions s JOIN users u ON u.id = s.user_id WHERE s.id_hash=$1`, h).
		Scan(&s.UserID, &s.Username, &s.CSRF, &s.MustChange, &s.CreatedAt, &s.LastSeen, &expires)
	if err != nil {
		return nil, errors.New("sesión inválida")
	}
	now := time.Now()
	if now.After(expires) || now.Sub(s.LastSeen) > a.cfg.SessionIdle {
		a.db.Exec(ctx, "DELETE FROM sessions WHERE id_hash=$1", h)
		return nil, errors.New("sesión expirada")
	}
	if now.Sub(s.LastSeen) > time.Minute {
		a.db.Exec(ctx, "UPDATE sessions SET last_seen_at=now() WHERE id_hash=$1", h)
	}
	return s, nil
}

// stillValid se usa en conexiones largas (SSE): no renueva la actividad.
func (a *Auth) stillValid(ctx context.Context, s *Session) bool {
	var ok bool
	err := a.db.QueryRow(ctx, "SELECT expires_at > now() FROM sessions WHERE id_hash=$1", s.tokenHashVal).Scan(&ok)
	return err == nil && ok
}

// Require protege rutas: exige sesión, token CSRF en métodos que modifican y contraseña ya cambiada.
func (a *Auth) Require(allowMustChange bool, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s, err := a.lookup(r.Context(), r)
		if err != nil {
			a.clearCookie(w)
			writeError(w, http.StatusUnauthorized, "unauthorized", "Sesión no válida o expirada")
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			tok := r.Header.Get("X-CSRF-Token")
			if !sameOrigin(r) || subtle.ConstantTimeCompare([]byte(tok), []byte(s.CSRF)) != 1 {
				writeError(w, http.StatusForbidden, "csrf", "Token CSRF inválido")
				return
			}
		}
		if s.MustChange && !allowMustChange {
			writeError(w, http.StatusForbidden, "password_change_required", "Debe cambiar la contraseña")
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, s)))
	}
}

// ---------- Handlers ----------

func (a *Auth) HandleLogin(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r, a.cfg.TrustedProxies)
	if !sameOrigin(r) {
		writeError(w, http.StatusForbidden, "origin", "Origen no permitido")
		return
	}
	if blocked, _ := a.ipRequests.Blocked(ip); blocked {
		writeError(w, http.StatusTooManyRequests, "rate_limited", "Demasiadas solicitudes. Espere un momento.")
		return
	}
	a.ipRequests.Hit(ip)
	if blocked, wait := a.ipFails.Blocked(ip); blocked {
		w.Header().Set("Retry-After", fmt.Sprint(int(wait.Seconds())+1))
		writeError(w, http.StatusTooManyRequests, "rate_limited",
			fmt.Sprintf("Demasiados intentos fallidos. Intente en %d min.", int(wait.Minutes())+1))
		return
	}

	var in struct{ Username, Password string }
	if !readJSON(w, r, &in) {
		return
	}
	in.Username = strings.TrimSpace(in.Username)
	if in.Username == "" || in.Password == "" || len(in.Username) > 64 || len(in.Password) > 256 {
		writeError(w, http.StatusBadRequest, "bad_request", "Ingrese usuario y contraseña")
		return
	}

	ctx := r.Context()
	var (
		id          int64
		hash        string
		failed      int
		lockedUntil *time.Time
	)
	err := a.db.QueryRow(ctx, "SELECT id, password_hash, failed_attempts, locked_until FROM users WHERE username=$1", in.Username).
		Scan(&id, &hash, &failed, &lockedUntil)
	userExists := err == nil
	if errors.Is(err, pgx.ErrNoRows) || !userExists {
		hash = a.dummyHash // mismo costo de cómputo para no revelar si el usuario existe
	}

	locked := userExists && lockedUntil != nil && lockedUntil.After(time.Now())
	ok := verifyPassword(in.Password, hash) && userExists && !locked

	if !ok {
		n := a.ipFails.Hit(ip)
		detail := "credenciales inválidas"
		if locked {
			detail = "cuenta bloqueada"
		} else if userExists {
			failed++
			if failed >= maxFailures {
				a.db.Exec(ctx, "UPDATE users SET failed_attempts=0, locked_until=$2 WHERE id=$1", id, time.Now().Add(lockDuration))
				a.audit(ctx, "account_locked", in.Username, ip, fmt.Sprintf("bloqueada %s tras %d intentos", lockDuration, maxFailures))
				a.alerts.Security("lock:"+in.Username, "lockout",
					fmt.Sprintf("🔒 Cuenta <b>%s</b> bloqueada %d min tras %d intentos fallidos (IP %s).", esc(in.Username), int(lockDuration.Minutes()), maxFailures, esc(ip)))
			} else {
				a.db.Exec(ctx, "UPDATE users SET failed_attempts=$2 WHERE id=$1", id, failed)
			}
		}
		a.audit(ctx, "login_failed", in.Username, ip, detail)
		if n == maxFailures {
			a.alerts.Security("fail:"+ip, "login_failures",
				fmt.Sprintf("⚠️ %d intentos de login fallidos desde la IP <b>%s</b> (último usuario: %s).", n, esc(ip), esc(in.Username)))
		}
		// Respuesta idéntica para usuario inexistente, clave errónea o cuenta bloqueada
		writeError(w, http.StatusUnauthorized, "invalid_credentials", "Usuario o contraseña incorrectos")
		return
	}

	a.ipFails.Reset(ip)
	a.db.Exec(ctx, "UPDATE users SET failed_attempts=0, locked_until=NULL, last_login_at=now(), last_login_ip=$2 WHERE id=$1", id, ip)
	var isNew bool
	a.db.QueryRow(ctx, `INSERT INTO known_ips(user_id, ip) VALUES($1,$2)
		ON CONFLICT (user_id, ip) DO UPDATE SET last_seen=now() RETURNING (xmax = 0)`, id, ip).Scan(&isNew)
	if err := a.createSession(ctx, w, r, id, ip); err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "No se pudo iniciar sesión")
		return
	}
	a.audit(ctx, "login_ok", in.Username, ip, r.UserAgent())
	if isNew {
		a.alerts.Security("newip:"+ip, "new_ip",
			fmt.Sprintf("🔑 Inicio de sesión de <b>%s</b> desde una IP nueva: <b>%s</b>", esc(in.Username), esc(ip)))
	}
	writeJSON(w, map[string]any{"ok": true})
}

func (a *Auth) HandleLogout(w http.ResponseWriter, r *http.Request) {
	s := sessionFrom(r)
	a.db.Exec(r.Context(), "DELETE FROM sessions WHERE id_hash=$1", s.tokenHashVal)
	a.clearCookie(w)
	a.audit(r.Context(), "logout", s.Username, clientIP(r, a.cfg.TrustedProxies), "")
	writeJSON(w, map[string]any{"ok": true})
}

func (a *Auth) HandleMe(w http.ResponseWriter, r *http.Request) {
	s := sessionFrom(r)
	writeJSON(w, map[string]any{
		"username": s.Username, "csrf": s.CSRF, "mustChangePassword": s.MustChange,
		"idleTimeoutSec": int(a.cfg.SessionIdle.Seconds()),
	})
}

func (a *Auth) HandlePassword(w http.ResponseWriter, r *http.Request) {
	s := sessionFrom(r)
	ip := clientIP(r, a.cfg.TrustedProxies)
	var in struct{ Current, New string }
	if !readJSON(w, r, &in) {
		return
	}
	if blocked, _ := a.ipFails.Blocked(ip); blocked {
		writeError(w, http.StatusTooManyRequests, "rate_limited", "Demasiados intentos. Espere unos minutos.")
		return
	}
	ctx := r.Context()
	var hash string
	if err := a.db.QueryRow(ctx, "SELECT password_hash FROM users WHERE id=$1", s.UserID).Scan(&hash); err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "Error interno")
		return
	}
	if !verifyPassword(in.Current, hash) {
		a.ipFails.Hit(ip)
		a.audit(ctx, "password_change_failed", s.Username, ip, "contraseña actual incorrecta")
		writeError(w, http.StatusBadRequest, "invalid_current", "La contraseña actual es incorrecta")
		return
	}
	if msg := validateNewPassword(s.Username, in.New); msg != "" {
		writeError(w, http.StatusBadRequest, "weak_password", msg)
		return
	}
	if in.New == in.Current {
		writeError(w, http.StatusBadRequest, "weak_password", "La nueva contraseña debe ser distinta de la actual.")
		return
	}
	nh, err := hashPassword(in.New)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "Error interno")
		return
	}
	a.db.Exec(ctx, "UPDATE users SET password_hash=$2, must_change_password=FALSE, password_changed_at=now() WHERE id=$1", s.UserID, nh)
	// Cierra todas las sesiones y crea una nueva (rotación del identificador)
	a.db.Exec(ctx, "DELETE FROM sessions WHERE user_id=$1", s.UserID)
	if err := a.createSession(ctx, w, r, s.UserID, ip); err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "Error interno")
		return
	}
	a.audit(ctx, "password_changed", s.Username, ip, "")
	writeJSON(w, map[string]any{"ok": true})
}

func (a *Auth) HandleAudit(w http.ResponseWriter, r *http.Request) {
	rows, err := a.db.Query(r.Context(), "SELECT at, event, coalesce(username,''), coalesce(ip,''), coalesce(detail,'') FROM audit_log ORDER BY at DESC LIMIT 50")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "Error interno")
		return
	}
	type entry struct {
		At     time.Time `json:"at"`
		Event  string    `json:"event"`
		User   string    `json:"user"`
		IP     string    `json:"ip"`
		Detail string    `json:"detail"`
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (entry, error) {
		var e entry
		err := row.Scan(&e.At, &e.Event, &e.User, &e.IP, &e.Detail)
		return e, err
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "Error interno")
		return
	}
	writeJSON(w, out)
}

// Limpieza periódica de sesiones expiradas y auditoría antigua.
func (a *Auth) Janitor(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		a.db.Exec(ctx, "DELETE FROM sessions WHERE expires_at < now() OR last_seen_at < now() - make_interval(secs => $1)", a.cfg.SessionIdle.Seconds())
		a.db.Exec(ctx, "DELETE FROM audit_log WHERE at < now() - interval '180 days'")
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
