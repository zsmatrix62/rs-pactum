CREATE TABLE IF NOT EXISTS pctm_callers (
 caller_id VARCHAR(32) PRIMARY KEY,
 api_key_hash BINARY(32) NOT NULL,
 api_key_hash_algo VARCHAR(16) NOT NULL DEFAULT 'sha256',
 last_event_seq BIGINT UNSIGNED NOT NULL DEFAULT 0,
 created_at DATETIME(3) NOT NULL, updated_at DATETIME(3) NOT NULL,
 UNIQUE KEY uk_callers_api_key (api_key_hash),
 CONSTRAINT ck_callers_hash_algo CHECK (api_key_hash_algo IN ('sha256'))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS pctm_trading_calendar (
 trade_date DATE PRIMARY KEY
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS pctm_trading_calendar_meta (
 id TINYINT UNSIGNED PRIMARY KEY,
 range_start DATE NOT NULL, range_end DATE NOT NULL,
 refreshed_at DATETIME(3) NOT NULL,
 CONSTRAINT ck_meta_single CHECK (id=1),
 CONSTRAINT ck_meta_range CHECK (range_start<=range_end)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS pctm_accounts (
 account_key VARCHAR(32) PRIMARY KEY,
 caller_id VARCHAR(32) NOT NULL,
 broker_type VARCHAR(16) NOT NULL,
 identity_fingerprint BINARY(32) NOT NULL,
 identity_fingerprint_key_id VARCHAR(32) NOT NULL,
 client_account_id VARCHAR(64) NOT NULL,
 login_failed_attempts INT UNSIGNED NOT NULL DEFAULT 0,
 login_locked_at DATETIME(3) NULL,
 created_at DATETIME(3) NOT NULL, updated_at DATETIME(3) NOT NULL,
 UNIQUE KEY uk_accounts_identity (broker_type, identity_fingerprint),
 UNIQUE KEY uk_accounts_alias (caller_id, client_account_id),
 CONSTRAINT ck_accounts_broker CHECK (broker_type IN ('emtl','miaoxiang'))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS pctm_account_secrets (
 account_key VARCHAR(32) PRIMARY KEY,
 ciphertext MEDIUMBLOB NOT NULL,
 key_id VARCHAR(32) NOT NULL,
 created_at DATETIME(3) NOT NULL, updated_at DATETIME(3) NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS pctm_contracts (
 contract_id VARCHAR(32) PRIMARY KEY,
 caller_id VARCHAR(32) NOT NULL,
 client_contract_id VARCHAR(64) NOT NULL,
 type VARCHAR(16) NOT NULL, type_version SMALLINT UNSIGNED NOT NULL,
 account_key VARCHAR(32) NOT NULL, symbol VARCHAR(32) NOT NULL,
 status VARCHAR(16) NOT NULL,
 paused_by_user BOOLEAN NOT NULL DEFAULT FALSE,
 params_json JSON NOT NULL,
 fingerprint BINARY(32) NOT NULL, fingerprint_version SMALLINT UNSIGNED NOT NULL,
 valid_until DATETIME(3) NOT NULL,
 created_at DATETIME(3) NOT NULL, updated_at DATETIME(3) NOT NULL,
 ended_at DATETIME(3) NULL,
 UNIQUE KEY uk_contracts_client (caller_id, client_contract_id),
 KEY ix_contracts_status (caller_id, status, created_at, contract_id),
 KEY ix_contracts_acct (account_key, symbol, status, created_at, contract_id),
 KEY ix_contracts_list (caller_id, created_at, contract_id),
 KEY ix_contracts_expiry (status, valid_until),
 CONSTRAINT ck_contracts_type CHECK (type IN ('buy','sell','repeat_buy','repeat_sell')),
 CONSTRAINT ck_contracts_status CHECK (status IN ('active','paused','completed','expired','terminated'))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS pctm_contract_directions (
 account_key VARCHAR(32) NOT NULL, symbol VARCHAR(32) NOT NULL,
 direction VARCHAR(4) NOT NULL, contract_id VARCHAR(32) NOT NULL,
 created_at DATETIME(3) NOT NULL,
 PRIMARY KEY (account_key, symbol, direction),
 KEY ix_directions_contract (contract_id),
 CONSTRAINT ck_directions_side CHECK (direction IN ('buy','sell'))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS pctm_orders (
 order_id VARCHAR(32) PRIMARY KEY,
 contract_id VARCHAR(32) NOT NULL, seq INT UNSIGNED NOT NULL,
 account_key VARCHAR(32) NOT NULL, symbol VARCHAR(32) NOT NULL,
 side VARCHAR(4) NOT NULL, qty BIGINT UNSIGNED NOT NULL,
 limit_price_cents BIGINT UNSIGNED NOT NULL,
 price_mode VARCHAR(24) NOT NULL,
 params_json JSON NOT NULL, trade_date DATE NOT NULL,
 status VARCHAR(20) NOT NULL,
 filled_qty BIGINT UNSIGNED NOT NULL DEFAULT 0,
 broker_order_id VARCHAR(128) NULL,
 broker_order_no VARCHAR(64) NULL, broker_order_date DATE NULL,
 broker_raw_status VARCHAR(64) NULL, reject_reason VARCHAR(255) NULL,
 cancel_last_attempt_at DATETIME(3) NULL,
 submit_started_at DATETIME(3) NULL, submit_ended_at DATETIME(3) NULL,
 created_at DATETIME(3) NOT NULL, submitted_at DATETIME(3) NULL,
 updated_at DATETIME(3) NOT NULL,
 UNIQUE KEY uk_orders_contract_seq (contract_id, seq),
 UNIQUE KEY uk_orders_broker_id (account_key, broker_order_id),
 UNIQUE KEY uk_orders_emtl_ref (account_key, broker_order_date, broker_order_no),
 KEY ix_orders_contract_status (contract_id, status),
 KEY ix_orders_contract_date (contract_id, trade_date),
 KEY ix_orders_account_status (account_key, status),
 KEY ix_orders_close (account_key, trade_date, status),
 CONSTRAINT ck_orders_seq_pos CHECK (seq>0),
 CONSTRAINT ck_orders_side CHECK (side IN ('buy','sell')),
 CONSTRAINT ck_orders_status CHECK (status IN ('pending_submit','submitted','partially_filled','filled','canceled','rejected','unknown')),
 CONSTRAINT ck_orders_values CHECK (qty>0 AND limit_price_cents>0 AND filled_qty<=qty),
 CONSTRAINT ck_orders_filled CHECK (status<>'filled' OR filled_qty=qty),
 CONSTRAINT ck_orders_emtl_pair CHECK ((broker_order_date IS NULL) = (broker_order_no IS NULL)),
 CONSTRAINT ck_orders_price_mode CHECK (price_mode IN ('limit','opponent','market_protection')),
 CONSTRAINT ck_orders_broker_nonempty CHECK (broker_order_id IS NULL OR broker_order_id<>''),
 CONSTRAINT ck_orders_no_nonempty CHECK (broker_order_no IS NULL OR broker_order_no<>'')
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS pctm_fills (
 id BIGINT UNSIGNED AUTO_INCREMENT PRIMARY KEY,
 order_id VARCHAR(32) NOT NULL, broker_order_id VARCHAR(128) NOT NULL,
 trade_id VARCHAR(64) NOT NULL, qty BIGINT UNSIGNED NOT NULL,
 price_cents BIGINT UNSIGNED NOT NULL,
 traded_at DATETIME(3) NOT NULL, created_at DATETIME(3) NOT NULL,
 UNIQUE KEY uk_fills_order_trade (order_id, trade_id),
 CONSTRAINT ck_fills_values CHECK (qty>0 AND price_cents>0)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS pctm_signals (
 id BIGINT UNSIGNED AUTO_INCREMENT PRIMARY KEY,
 caller_id VARCHAR(32) NOT NULL, signal_id VARCHAR(64) NOT NULL,
 contract_id VARCHAR(32) NOT NULL, kind VARCHAR(4) NOT NULL,
 occurred_at DATETIME(3) NOT NULL, expires_at DATETIME(3) NULL,
 result VARCHAR(16) NOT NULL,
 reason_code VARCHAR(64) NULL, reason VARCHAR(255) NULL,
 order_id VARCHAR(32) NULL,
 queue_seq BIGINT UNSIGNED NULL, queue_status VARCHAR(16) NULL,
 created_at DATETIME(3) NOT NULL, updated_at DATETIME(3) NOT NULL,
 UNIQUE KEY uk_signals_caller_signal (caller_id, signal_id),
 UNIQUE KEY uk_signals_contract_queue (contract_id, queue_seq),
 KEY ix_signals_queue (contract_id, queue_status, queue_seq),
 KEY ix_signals_expiry (queue_status, expires_at),
 KEY ix_signals_contract_created (contract_id, created_at),
 CONSTRAINT ck_signals_kind CHECK (kind IN ('buy','sell')),
 CONSTRAINT ck_signals_result CHECK (result IN ('accepted','rejected','queued')),
 CONSTRAINT ck_signals_queue CHECK (queue_status IS NULL OR queue_status IN ('queued','processed','rejected','dropped')),
 CONSTRAINT ck_signals_queue_pair CHECK ((queue_seq IS NULL) = (queue_status IS NULL)),
 CONSTRAINT ck_signals_queue_seq_pos CHECK (queue_seq IS NULL OR queue_seq>0),
 CONSTRAINT ck_signals_result_queue CHECK (
   (result='queued' AND queue_status IS NOT NULL) OR
   (result<>'queued' AND queue_status IS NULL)),
 CONSTRAINT ck_signals_order CHECK (
   (result='accepted' AND order_id IS NOT NULL) OR
   (result='rejected' AND order_id IS NULL) OR
   (result='queued' AND (queue_status='processed' OR order_id IS NULL)))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS pctm_events (
 caller_id VARCHAR(32) NOT NULL, seq BIGINT UNSIGNED NOT NULL,
 type VARCHAR(32) NOT NULL,
 account_key VARCHAR(32) NOT NULL, contract_id VARCHAR(32) NOT NULL,
 data_json JSON NOT NULL, created_at DATETIME(3) NOT NULL,
 PRIMARY KEY (caller_id, seq),
 KEY ix_events_contract (caller_id, contract_id, seq),
 KEY ix_events_account (caller_id, account_key, seq),
 CONSTRAINT ck_events_type CHECK (type IN (
  'contract.created','contract.paused','contract.resumed','contract.completed',
  'contract.expired','contract.terminated','signal.accepted','signal.rejected',
  'signal.queued','signal.dropped','order.submitted','order.partially_filled',
  'order.filled','order.canceled','order.rejected','order.unknown'))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS pctm_audit_logs (
 id BIGINT UNSIGNED AUTO_INCREMENT PRIMARY KEY,
 caller_id VARCHAR(32) NULL, account_key VARCHAR(32) NULL,
 contract_id VARCHAR(32) NULL, order_id VARCHAR(32) NULL,
 signal_id VARCHAR(64) NULL, kind VARCHAR(32) NOT NULL,
 data_json JSON NOT NULL, truncated BOOLEAN NOT NULL DEFAULT FALSE,
 created_at DATETIME(3) NOT NULL,
 KEY ix_audit_contract (contract_id, created_at),
 KEY ix_audit_order (order_id, created_at),
 KEY ix_audit_account (account_key, created_at),
 KEY ix_audit_caller (caller_id, created_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;
