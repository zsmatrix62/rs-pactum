package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/zsmatrix62/rs-pactum/migrations"
)

type Migration struct {
	Version  uint32
	Name     string
	SQL      string
	Checksum [32]byte
}

type MigrationPlan struct {
	Version  uint32
	Name     string
	Checksum [32]byte
	Applied  bool
}

type SchemaMismatchError struct{ Detail string }

func (e *SchemaMismatchError) Error() string { return "schema mismatch: " + e.Detail }

func loadMigrations() ([]Migration, error) {
	entries, err := migrations.FS.ReadDir(".")
	if err != nil {
		return nil, err
	}
	var list []Migration
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		name := e.Name()
		parts := strings.SplitN(name, "_", 2)
		if len(parts) < 2 {
			return nil, fmt.Errorf("invalid migration name %s", name)
		}
		v, err := strconv.ParseUint(parts[0], 10, 32)
		if err != nil || v == 0 {
			return nil, fmt.Errorf("invalid migration version in %s", name)
		}
		raw, err := migrations.FS.ReadFile(name)
		if err != nil {
			return nil, err
		}
		list = append(list, Migration{Version: uint32(v), Name: name, SQL: string(raw), Checksum: sha256.Sum256(raw)})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Version < list[j].Version })
	if len(list) == 0 {
		return nil, fmt.Errorf("no migrations embedded")
	}
	return list, nil
}

func lockName(prefix, serverUUID, dbName string) string {
	h := sha256.Sum256([]byte(serverUUID + ":" + dbName))
	return prefix + fmt.Sprintf("%x", h[:8])
}

func tableMissing(err error) bool {
	var me *mysql.MySQLError
	if errors.As(err, &me) {
		return me.Number == 1146
	}
	return false
}

func splitSQL(raw string) []string {
	var out []string
	var b strings.Builder
	inSingle, inDouble := false, false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		switch {
		case c == '\'' && !inDouble:
			inSingle = !inSingle
			b.WriteByte(c)
		case c == '"' && !inSingle:
			inDouble = !inDouble
			b.WriteByte(c)
		case c == '-' && !inSingle && !inDouble && i+1 < len(raw) && raw[i+1] == '-':
			for i < len(raw) && raw[i] != '\n' {
				i++
			}
			b.WriteByte('\n')
		default:
			b.WriteByte(c)
		}
		if c == ';' && !inSingle && !inDouble {
			stmt := strings.TrimSpace(strings.TrimSuffix(b.String(), ";"))
			if stmt != "" {
				out = append(out, stmt)
			}
			b.Reset()
		}
	}
	if stmt := strings.TrimSpace(b.String()); stmt != "" {
		out = append(out, stmt)
	}
	return out
}

// Migrate applies pending migrations. dryRun validates without applying DDL.
func Migrate(ctx context.Context, rawDSN string, dryRun bool) ([]MigrationPlan, error) {
	st, err := Open(ctx, rawDSN)
	if err != nil {
		return nil, err
	}
	defer st.Close()
	serverUUID, err := st.AssertSession(ctx)
	if err != nil {
		return nil, err
	}
	migs, err := loadMigrations()
	if err != nil {
		return nil, err
	}
	conn, err := st.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	var dbName sql.NullString
	if err := conn.QueryRowContext(ctx, "SELECT DATABASE()").Scan(&dbName); err != nil || !dbName.Valid {
		return nil, fmt.Errorf("database not selected")
	}
	migLock := lockName("pactum_migrate:", serverUUID, dbName.String)
	serveLock := lockName("pactum_serve:", serverUUID, dbName.String)
	var serveUsed sql.NullInt64
	if err := conn.QueryRowContext(ctx, "SELECT IS_USED_LOCK(?)", serveLock).Scan(&serveUsed); err != nil {
		return nil, err
	}
	if serveUsed.Valid {
		return nil, fmt.Errorf("serve is running; refuse online migration")
	}
	var got sql.NullInt64
	if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK(?, 10)", migLock).Scan(&got); err != nil {
		return nil, err
	}
	if !got.Valid || got.Int64 != 1 {
		return nil, fmt.Errorf("failed to acquire migration lock")
	}
	defer func() {
		var released sql.NullInt64
		_ = conn.QueryRowContext(context.Background(), "SELECT RELEASE_LOCK(?)", migLock).Scan(&released)
	}()
	applied := make(map[uint32][32]byte)
	if !dryRun {
		if _, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS pctm_schema_migrations (
 version INT UNSIGNED PRIMARY KEY,
 name VARCHAR(128) NOT NULL,
 checksum BINARY(32) NOT NULL,
 applied_at DATETIME(3) NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin`); err != nil {
			return nil, err
		}
	}
	var rows *sql.Rows
	rows, err = conn.QueryContext(ctx, "SELECT version, name, checksum FROM pctm_schema_migrations ORDER BY version")
	if err != nil {
		if dryRun && tableMissing(err) {
			// Clean database: no migration table yet; all embedded migrations are pending.
			rows = nil
		} else {
			return nil, err
		}
	}
	if rows != nil {
		for rows.Next() {
			var v uint32
			var name string
			var sum []byte
			if err := rows.Scan(&v, &name, &sum); err != nil {
				rows.Close()
				return nil, err
			}
			if len(sum) != 32 {
				rows.Close()
				return nil, &SchemaMismatchError{Detail: fmt.Sprintf("invalid checksum length for version %d", v)}
			}
			var arr [32]byte
			copy(arr[:], sum)
			applied[v] = arr
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	// Verify all applied checksums exist in embedded migrations and match.
	byVersion := make(map[uint32]Migration, len(migs))
	for _, m := range migs {
		byVersion[m.Version] = m
	}
	for v, sum := range applied {
		m, ok := byVersion[v]
		if !ok {
			return nil, &SchemaMismatchError{Detail: fmt.Sprintf("database version %d is ahead of binary", v)}
		}
		if m.Checksum != sum {
			return nil, &SchemaMismatchError{Detail: fmt.Sprintf("checksum mismatch for version %d", v)}
		}
	}
	var plans []MigrationPlan
	for _, m := range migs {
		_, done := applied[m.Version]
		plans = append(plans, MigrationPlan{Version: m.Version, Name: m.Name, Checksum: m.Checksum, Applied: done})
		if done {
			continue
		}
		if dryRun {
			continue
		}
		for _, stmt := range splitSQL(m.SQL) {
			if _, err := conn.ExecContext(ctx, stmt); err != nil {
				return nil, fmt.Errorf("migration %s failed: %w", m.Name, err)
			}
		}
		if _, err := conn.ExecContext(ctx, "INSERT INTO pctm_schema_migrations(version, name, checksum, applied_at) VALUES(?,?,?,?)", m.Version, m.Name, m.Checksum[:], time.Now().UTC()); err != nil {
			return nil, fmt.Errorf("record migration %s: %w", m.Name, err)
		}
	}
	return plans, nil
}

// ValidateSchema checks all applied checksums and exact latest version for serve startup.
func (s *Store) ValidateSchema(ctx context.Context) error {
	migs, err := loadMigrations()
	if err != nil {
		return err
	}
	latest := migs[len(migs)-1].Version
	byVersion := make(map[uint32]Migration, len(migs))
	for _, m := range migs {
		byVersion[m.Version] = m
	}
	rows, err := s.db.QueryContext(ctx, "SELECT version, name, checksum FROM pctm_schema_migrations ORDER BY version")
	if err != nil {
		return &SchemaMismatchError{Detail: err.Error()}
	}
	defer rows.Close()
	seenLatest := false
	for rows.Next() {
		var v uint32
		var name string
		var sum []byte
		if err := rows.Scan(&v, &name, &sum); err != nil {
			return err
		}
		m, ok := byVersion[v]
		if !ok {
			return &SchemaMismatchError{Detail: fmt.Sprintf("database version %d is ahead of binary", v)}
		}
		if len(sum) != 32 {
			return &SchemaMismatchError{Detail: fmt.Sprintf("invalid checksum for version %d", v)}
		}
		var arr [32]byte
		copy(arr[:], sum)
		if arr != m.Checksum {
			return &SchemaMismatchError{Detail: fmt.Sprintf("checksum mismatch for version %d", v)}
		}
		if v == latest {
			seenLatest = true
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if !seenLatest {
		return &SchemaMismatchError{Detail: fmt.Sprintf("database schema is behind binary (latest %d)", latest)}
	}
	return nil
}

// SchemaVersion returns the max applied version (for diagnostics).
func (s *Store) SchemaVersion(ctx context.Context) (uint32, error) {
	var v sql.NullInt64
	if err := s.db.QueryRowContext(ctx, "SELECT MAX(version) FROM pctm_schema_migrations").Scan(&v); err != nil {
		return 0, err
	}
	if !v.Valid {
		return 0, nil
	}
	return uint32(v.Int64), nil
}
