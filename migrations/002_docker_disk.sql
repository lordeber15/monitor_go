-- Espacio usado por Docker (equivalente a `docker system df`), una fila por cálculo
CREATE TABLE IF NOT EXISTS docker_disk_metrics (
    ts                      TIMESTAMPTZ PRIMARY KEY,
    build_cache             BIGINT NOT NULL,
    build_cache_reclaimable BIGINT NOT NULL,
    images                  BIGINT NOT NULL,
    images_reclaimable      BIGINT NOT NULL,
    containers              BIGINT NOT NULL
);
