package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/zsmatrix62/rs-pactum/internal/contract"
)

var (
	ErrNotFound           = errors.New("not found")
	ErrContractIDConflict = errors.New("contract id conflict")
	ErrAccountConflict    = errors.New("account conflict")
	ErrInvalidCursor      = errors.New("invalid cursor")
	ErrStaleTransition    = errors.New("stale transition")
)

type DirectionConflict struct {
	Direction  contract.Direction
	ContractID contract.ContractID
}

func (e *DirectionConflict) Error() string { return "direction conflict" }

type UniqueConflict struct {
	Constraint string
}

func (e *UniqueConflict) Error() string { return "unique constraint conflict: " + e.Constraint }

type Options struct {
	MaxOpen         int
	MaxIdle         int
	ConnMaxLifetime time.Duration
	ConnMaxIdleTime time.Duration
	MaxAuditBytes   int
	TxTimeout       time.Duration
}

type Store struct {
	db            *sql.DB
	maxAuditBytes int
	txTimeout     time.Duration
}

func New(db *sql.DB) *Store {
	return &Store{db: db, maxAuditBytes: defaultMaxAuditBytes, txTimeout: 10 * time.Second}
}

func (s *Store) SetMaxAuditBytes(n int) {
	if n > 0 {
		s.maxAuditBytes = n
	}
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) DB() *sql.DB { return s.db }

// Open opens MySQL with mandatory session parameters and default pool sizing.
func Open(ctx context.Context, rawDSN string) (*Store, error) {
	return OpenWithOptions(ctx, rawDSN, Options{MaxOpen: 20, MaxIdle: 10, ConnMaxLifetime: 5 * time.Minute, ConnMaxIdleTime: time.Minute, MaxAuditBytes: defaultMaxAuditBytes, TxTimeout: 10 * time.Second})
}

// OpenWithOptions opens MySQL with mandatory session parameters and pool sizing.
func OpenWithOptions(ctx context.Context, rawDSN string, opts Options) (*Store, error) {
	cfg, err := mysql.ParseDSN(rawDSN)
	if err != nil {
		return nil, fmt.Errorf("parse dsn: %w", err)
	}
	if !cfg.ParseTime || cfg.Loc != time.UTC || !cfg.ClientFoundRows {
		return nil, fmt.Errorf("dsn must include parseTime=true&loc=UTC&clientFoundRows=true")
	}
	if cfg.MultiStatements {
		return nil, fmt.Errorf("multiStatements must be disabled")
	}
	cfg.MultiStatements = false
	if cfg.Params == nil {
		cfg.Params = map[string]string{}
	}
	// Enforce mandatory session settings for every pooled connection.
	cfg.Params["time_zone"] = "'+00:00'"
	cfg.Params["transaction_isolation"] = "'READ-COMMITTED'"
	cfg.Params["innodb_lock_wait_timeout"] = "5"
	cfg.Params["sql_mode"] = "'STRICT_TRANS_TABLES,NO_ZERO_DATE,NO_ZERO_IN_DATE,ERROR_FOR_DIVISION_BY_ZERO,NO_ENGINE_SUBSTITUTION'"
	dsn := cfg.FormatDSN()
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return nil, err
	}
	if opts.MaxOpen <= 0 {
		opts.MaxOpen = 20
	}
	if opts.MaxIdle < 0 {
		opts.MaxIdle = 0
	}
	if opts.MaxIdle > opts.MaxOpen {
		opts.MaxIdle = opts.MaxOpen
	}
	if opts.ConnMaxLifetime <= 0 {
		opts.ConnMaxLifetime = 5 * time.Minute
	}
	if opts.ConnMaxIdleTime <= 0 {
		opts.ConnMaxIdleTime = time.Minute
	}
	if opts.MaxAuditBytes <= 0 {
		opts.MaxAuditBytes = defaultMaxAuditBytes
	}
	if opts.TxTimeout <= 0 {
		opts.TxTimeout = 10 * time.Second
	}
	db.SetMaxOpenConns(opts.MaxOpen)
	db.SetMaxIdleConns(opts.MaxIdle)
	db.SetConnMaxLifetime(opts.ConnMaxLifetime)
	db.SetConnMaxIdleTime(opts.ConnMaxIdleTime)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping mysql: %w", err)
	}
	return &Store{db: db, maxAuditBytes: opts.MaxAuditBytes, txTimeout: opts.TxTimeout}, nil
}

// AssertSession verifies server version and mandatory session settings.
func (s *Store) AssertSession(ctx context.Context) (serverUUID string, err error) {
	row := s.db.QueryRowContext(ctx, `SELECT @@version, @@transaction_isolation, @@time_zone, @@innodb_lock_wait_timeout, @@sql_mode, @@server_uuid, DATABASE()`)
	var (
		version, iso, tz, mode string
		lockWait               int
		dbName                 sql.NullString
	)
	if err := row.Scan(&version, &iso, &tz, &lockWait, &mode, &serverUUID, &dbName); err != nil {
		return "", err
	}
	var major, minor, patch int
	if _, err := fmt.Sscanf(version, "%d.%d.%d", &major, &minor, &patch); err != nil {
		return "", fmt.Errorf("unsupported mysql version %q", version)
	}
	if major < 8 || (major == 8 && (minor < 0 || (minor == 0 && patch < 17))) {
		return "", fmt.Errorf("mysql >= 8.0.17 required, got %s", version)
	}
	if iso != "READ-COMMITTED" {
		return "", fmt.Errorf("transaction_isolation must be READ-COMMITTED, got %s", iso)
	}
	if tz != "+00:00" {
		return "", fmt.Errorf("time_zone must be +00:00, got %s", tz)
	}
	if lockWait != 5 {
		return "", fmt.Errorf("innodb_lock_wait_timeout must be 5, got %d", lockWait)
	}
	for _, want := range []string{"STRICT_TRANS_TABLES", "NO_ZERO_DATE", "NO_ZERO_IN_DATE", "ERROR_FOR_DIVISION_BY_ZERO", "NO_ENGINE_SUBSTITUTION"} {
		if !containsComma(mode, want) {
			return "", fmt.Errorf("sql_mode missing %s: %s", want, mode)
		}
	}
	if !dbName.Valid || dbName.String == "" {
		return "", fmt.Errorf("mysql database must be selected")
	}
	return serverUUID, nil
}

func containsComma(list, item string) bool {
	start := 0
	for i := 0; i <= len(list); i++ {
		if i == len(list) || list[i] == ',' {
			if list[start:i] == item {
				return true
			}
			start = i + 1
		}
	}
	return false
}

func isDeadlock(err error) bool {
	var me *mysql.MySQLError
	return errors.As(err, &me) && me.Number == 1213
}

func isDup(err error) (string, bool) {
	var me *mysql.MySQLError
	if errors.As(err, &me) && me.Number == 1062 {
		return me.Message, true
	}
	return "", false
}

func isLockTimeout(err error) bool {
	var me *mysql.MySQLError
	return errors.As(err, &me) && me.Number == 1205
}

// withTx runs fn in a transaction, retrying deadlocks up to 3 times.
func (s *Store) withTx(ctx context.Context, fn func(context.Context, *sql.Tx) error) error {
	var err error
	timeout := s.txTimeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	for attempt := 0; attempt < 3; attempt++ {
		txCtx, cancel := context.WithTimeout(ctx, timeout)
		tx, txErr := s.db.BeginTx(txCtx, nil)
		if txErr != nil {
			cancel()
			return txErr
		}
		err = fn(txCtx, tx)
		if err == nil {
			if cerr := tx.Commit(); cerr != nil {
				cancel()
				if isDeadlock(cerr) {
					continue
				}
				return cerr
			}
			cancel()
			return nil
		}
		_ = tx.Rollback()
		cancel()
		if !isDeadlock(err) {
			return err
		}
	}
	return err
}
