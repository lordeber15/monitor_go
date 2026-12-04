package main

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"log"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

var identRe = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

// connectDB abre el pool y reintenta hasta que Postgres responda.
func connectDB(ctx context.Context, pg PGConfig) (*pgxpool.Pool, error) {
	if pg.Schema != "" && !identRe.MatchString(pg.Schema) {
		return nil, fmt.Errorf("POSTGRES_SCHEMA inválido (solo minúsculas, números y _): %q", pg.Schema)
	}
	cfg, err := pgxpool.ParseConfig(pg.ConnString())
	if err != nil {
		return nil, fmt.Errorf("configuración de Postgres inválida: %w", err)
	}
	cfg.MaxConns = pg.MaxConns
	cfg.MaxConnIdleTime = 5 * time.Minute
	if pg.Schema != "" {
		cfg.ConnConfig.RuntimeParams["search_path"] = pg.Schema
	}

	var pool *pgxpool.Pool
	for attempt := 1; ; attempt++ {
		pool, err = pgxpool.NewWithConfig(ctx, cfg)
		if err == nil {
			pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			err = pool.Ping(pctx)
			cancel()
			if err == nil {
				break
			}
			pool.Close()
		}
		// Nunca registrar la cadena de conexión (contiene la contraseña)
		log.Printf("[db] no se pudo conectar a %s:%s/%s (intento %d): %v", pg.Host, pg.Port, pg.DB, attempt, sanitizeErr(err, pg.Password))
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}

	if pg.Schema != "" {
		if _, err := pool.Exec(ctx, "CREATE SCHEMA IF NOT EXISTS "+pgx.Identifier{pg.Schema}.Sanitize()); err != nil {
			pool.Close()
			return nil, fmt.Errorf("no se pudo crear el esquema %s: %w", pg.Schema, err)
		}
	}
	if err := migrate(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}
	log.Printf("[db] conectado a %s:%s/%s", pg.Host, pg.Port, pg.DB)
	return pool, nil
}

func sanitizeErr(err error, secret string) string {
	if err == nil {
		return ""
	}
	s := err.Error()
	if secret != "" {
		s = strings.ReplaceAll(s, secret, "****")
	}
	return s
}

// migrate aplica en orden los archivos migrations/NNN_*.sql pendientes.
func migrate(ctx context.Context, pool *pgxpool.Pool) error {
	if _, err := pool.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version INT PRIMARY KEY, applied_at TIMESTAMPTZ NOT NULL DEFAULT now())`); err != nil {
		return fmt.Errorf("migraciones: %w", err)
	}
	files, _ := fs.Glob(migrationsFS, "migrations/*.sql")
	sort.Strings(files)
	for _, f := range files {
		base := strings.TrimPrefix(f, "migrations/")
		v, err := strconv.Atoi(strings.SplitN(base, "_", 2)[0])
		if err != nil {
			return fmt.Errorf("nombre de migración inválido: %s", base)
		}
		var exists bool
		if err := pool.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE version=$1)", v).Scan(&exists); err != nil {
			return err
		}
		if exists {
			continue
		}
		sqlBytes, _ := migrationsFS.ReadFile(f)
		tx, err := pool.Begin(ctx)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, string(sqlBytes)); err != nil {
			tx.Rollback(ctx)
			return fmt.Errorf("migración %s: %w", base, err)
		}
		if _, err := tx.Exec(ctx, "INSERT INTO schema_migrations(version) VALUES($1)", v); err != nil {
			tx.Rollback(ctx)
			return err
		}
		if err := tx.Commit(ctx); err != nil {
			return err
		}
		log.Printf("[db] migración aplicada: %s", base)
	}
	return nil
}
