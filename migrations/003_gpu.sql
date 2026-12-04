-- Métricas de GPU, 1 punto por minuto y por GPU
CREATE TABLE IF NOT EXISTS gpu_metrics (
    ts        TIMESTAMPTZ NOT NULL,
    idx       SMALLINT    NOT NULL,
    util_avg  REAL,
    util_max  REAL,
    mem_pct   REAL        NOT NULL,
    mem_used  BIGINT      NOT NULL,
    temp_max  REAL,
    power_avg REAL,
    PRIMARY KEY (idx, ts)
);
