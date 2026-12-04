-- Usuario administrador
CREATE TABLE users (
    id                   BIGSERIAL PRIMARY KEY,
    username             TEXT NOT NULL UNIQUE,
    password_hash        TEXT NOT NULL,
    must_change_password BOOLEAN NOT NULL DEFAULT TRUE,
    failed_attempts      INT NOT NULL DEFAULT 0,
    locked_until         TIMESTAMPTZ,
    last_login_at        TIMESTAMPTZ,
    last_login_ip        TEXT,
    password_changed_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Sesiones (se guarda el SHA-256 del token, nunca el token)
CREATE TABLE sessions (
    id_hash      BYTEA PRIMARY KEY,
    user_id      BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    csrf_token   TEXT NOT NULL,
    ip           TEXT,
    user_agent   TEXT,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_seen_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at   TIMESTAMPTZ NOT NULL
);
CREATE INDEX sessions_user_idx ON sessions(user_id);
CREATE INDEX sessions_expires_idx ON sessions(expires_at);

-- IPs desde las que el admin ya inició sesión
CREATE TABLE known_ips (
    user_id    BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    ip         TEXT NOT NULL,
    first_seen TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_seen  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, ip)
);

-- Auditoría de seguridad
CREATE TABLE audit_log (
    id       BIGSERIAL PRIMARY KEY,
    at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    event    TEXT NOT NULL,
    username TEXT,
    ip       TEXT,
    detail   TEXT
);
CREATE INDEX audit_log_at_idx ON audit_log(at DESC);

-- Configuración editable desde la web
CREATE TABLE settings (
    key        TEXT PRIMARY KEY,
    value      JSONB NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Historial de alertas
CREATE TABLE alert_events (
    id       BIGSERIAL PRIMARY KEY,
    at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    key      TEXT NOT NULL,
    kind     TEXT NOT NULL,
    severity TEXT NOT NULL,
    state    TEXT NOT NULL,          -- firing | resolved | info
    message  TEXT NOT NULL,
    notified BOOLEAN NOT NULL DEFAULT FALSE
);
CREATE INDEX alert_events_at_idx ON alert_events(at DESC);

-- Métricas por minuto
CREATE TABLE host_metrics (
    ts             TIMESTAMPTZ PRIMARY KEY,
    cpu_avg        REAL NOT NULL,
    cpu_max        REAL NOT NULL,
    mem_pct        REAL NOT NULL,
    mem_used       BIGINT NOT NULL,
    rx_bps         DOUBLE PRECISION NOT NULL,
    tx_bps         DOUBLE PRECISION NOT NULL,
    disk_read_bps  DOUBLE PRECISION NOT NULL,
    disk_write_bps DOUBLE PRECISION NOT NULL,
    disk_pct       REAL
);

CREATE TABLE container_metrics (
    ts       TIMESTAMPTZ NOT NULL,
    name     TEXT NOT NULL,
    cpu_pct  REAL NOT NULL,          -- % del total del servidor
    mem_used BIGINT NOT NULL,
    rx_bps   DOUBLE PRECISION NOT NULL,
    tx_bps   DOUBLE PRECISION NOT NULL,
    PRIMARY KEY (name, ts)
);
CREATE INDEX container_metrics_ts_idx ON container_metrics(ts);
