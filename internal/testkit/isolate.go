package testkit

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/zsmatrix62/rs-pactum/internal/store"
)

var (
	isoOnce sync.Once
	isoDSN  string
	isoErr  error
)

func sanitizeRunID(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	s := b.String()
	if s == "" {
		s = "run"
	}
	if len(s) > 24 {
		s = s[:24]
	}
	return s
}

func isolatedTestDSN(ctx context.Context, baseDSN string) (string, error) {
	adminDSN := os.Getenv("PACTUM_TEST_ADMIN_DSN")
	if adminDSN == "" {
		return baseDSN, nil
	}
	adminCfg, err := mysql.ParseDSN(adminDSN)
	if err != nil {
		return "", fmt.Errorf("parse PACTUM_TEST_ADMIN_DSN: %w", err)
	}
	baseCfg, err := mysql.ParseDSN(baseDSN)
	if err != nil {
		return "", fmt.Errorf("parse PACTUM_TEST_MYSQL_DSN: %w", err)
	}
	runID := sanitizeRunID(os.Getenv("PACTUM_TEST_RUN_ID"))
	if runID == "run" {
		runID = fmt.Sprintf("%d", time.Now().Unix())
	}
	tplName := "pactum_test_tpl_" + runID
	childName := fmt.Sprintf("pactum_test_%s_w%d", runID, os.Getpid())

	admin, err := sql.Open("mysql", adminCfg.FormatDSN())
	if err != nil {
		return "", err
	}
	defer admin.Close()
	conn, err := admin.Conn(ctx)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	lockHash := sha256.Sum256([]byte(tplName))
	lockName := "pactum_test_tpl_" + hex.EncodeToString(lockHash[:8])
	var got sql.NullInt64
	if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK(?, 30)", lockName).Scan(&got); err != nil || !got.Valid || got.Int64 != 1 {
		return "", fmt.Errorf("acquire test DB template lock: %v", err)
	}
	defer func() { _, _ = conn.ExecContext(context.Background(), "SELECT RELEASE_LOCK(?)", lockName) }()

	cleanupOldTestDatabases(ctx, conn, runID)

	if _, err := conn.ExecContext(ctx, "CREATE DATABASE IF NOT EXISTS `"+tplName+"`"); err != nil {
		return "", fmt.Errorf("create template database: %w", err)
	}
	tplCfg := *adminCfg
	tplCfg.DBName = tplName
	if _, err := store.Migrate(ctx, tplCfg.FormatDSN(), false); err != nil {
		return "", fmt.Errorf("migrate template database: %w", err)
	}
	tplTables, err := listTables(ctx, conn, tplName)
	if err != nil {
		return "", err
	}
	if len(tplTables) == 0 {
		return "", fmt.Errorf("template database %s has no tables", tplName)
	}
	if _, err := conn.ExecContext(ctx, "DROP DATABASE IF EXISTS `"+childName+"`"); err != nil {
		return "", err
	}
	if _, err := conn.ExecContext(ctx, "CREATE DATABASE `"+childName+"`"); err != nil {
		return "", err
	}
	for _, tbl := range tplTables {
		if _, err := conn.ExecContext(ctx, "CREATE TABLE `"+childName+"`.`"+tbl+"` LIKE `"+tplName+"`.`"+tbl+"`"); err != nil {
			return "", fmt.Errorf("copy table %s: %w", tbl, err)
		}
		if _, err := conn.ExecContext(ctx, "INSERT INTO `"+childName+"`.`"+tbl+"` SELECT * FROM `"+tplName+"`.`"+tbl+"`"); err != nil {
			return "", fmt.Errorf("copy table data %s: %w", tbl, err)
		}
	}
	childTables, err := listTables(ctx, conn, childName)
	if err != nil {
		return "", err
	}
	if len(childTables) != len(tplTables) {
		return "", fmt.Errorf("test database table count mismatch: template=%d child=%d", len(tplTables), len(childTables))
	}
	childCfg := *baseCfg
	childCfg.DBName = childName
	return childCfg.FormatDSN(), nil
}

func listTables(ctx context.Context, conn *sql.Conn, db string) ([]string, error) {
	rows, err := conn.QueryContext(ctx, "SHOW TABLES FROM `"+db+"`")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		if strings.ContainsAny(name, "`; ") {
			return nil, fmt.Errorf("unexpected table name %q", name)
		}
		tables = append(tables, name)
	}
	return tables, rows.Err()
}

func cleanupOldTestDatabases(ctx context.Context, conn *sql.Conn, currentRunID string) {
	ttl := 6 * time.Hour
	if raw := os.Getenv("PACTUM_TEST_DB_TTL"); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			ttl = d
		}
	}
	rows, err := conn.QueryContext(ctx, "SHOW DATABASES LIKE 'pactum_test_%'")
	if err != nil {
		return
	}
	var names []string
	for rows.Next() {
		var name string
		if rows.Scan(&name) == nil {
			names = append(names, name)
		}
	}
	rows.Close()
	cutoff := time.Now().Add(-ttl).Unix()
	for _, name := range names {
		if strings.Contains(name, "_tpl_"+currentRunID) || strings.Contains(name, "_"+currentRunID+"_") {
			continue
		}
		rest := strings.TrimPrefix(name, "pactum_test_")
		if strings.HasPrefix(rest, "tpl_") {
			rest = strings.TrimPrefix(rest, "tpl_")
		}
		parts := strings.Split(rest, "_")
		if len(parts) == 0 {
			continue
		}
		ts, err := parseInt64(parts[len(parts)-1])
		if err != nil || len(parts) < 2 {
			// run IDs may not start with a timestamp; only clean timestamped names.
			ts, err = parseInt64(parts[0])
			if err != nil {
				continue
			}
		}
		if ts < cutoff {
			_, _ = conn.ExecContext(ctx, "DROP DATABASE IF EXISTS `"+name+"`")
		}
	}
}

func parseInt64(s string) (int64, error) {
	var v int64
	if s == "" {
		return 0, fmt.Errorf("empty")
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, fmt.Errorf("not numeric")
		}
		v = v*10 + int64(r-'0')
	}
	return v, nil
}

func testDSN(t *testing.T) string {
	t.Helper()
	base := os.Getenv("PACTUM_TEST_MYSQL_DSN")
	if base == "" {
		return ""
	}
	if os.Getenv("PACTUM_TEST_ADMIN_DSN") == "" {
		return base
	}
	isoOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		isoDSN, isoErr = isolatedTestDSN(ctx, base)
		if isoErr == nil {
			_ = os.Setenv("PACTUM_TEST_MYSQL_DSN", isoDSN)
		}
	})
	if isoErr != nil {
		t.Fatalf("isolated test database setup: %v", isoErr)
	}
	return isoDSN
}
