# rs-pactum

Pactum is a single-instance Go trading contract service backed by MySQL. It implements the confirmed specifications in `docs/design/` and `docs/tech/`.

## Build

```bash
go build ./...
go test -short ./...
```

Integration tests require a real MySQL 8 server and an explicit DSN:

```bash
export PACTUM_TEST_MYSQL_DSN='user:pass@tcp(127.0.0.1:3306)/pactum?parseTime=true&loc=UTC&clientFoundRows=true&charset=utf8mb4'
go test -p 1 ./internal/store ./internal/engine ./internal/api ./internal/account
```

## Configuration

Copy `configs/pactum.example.yaml` to a private (0600) config file and fill in:

- `db.dsn` (runtime DML account) and `db.migrate_dsn` (DDL migration account);
- key files (0600, owned by the service user): `keys.encryption_file`, `keys.fingerprint_file`, `keys.fuyao_api_key_file`;
- `brokers.emtl.base_url` / `brokers.miaoxiang.base_url` and `data_sources.tdx.base_url` as needed;
- optional built-in Go OCR (`ocr.mode: internal`, see `docs/tech/10-ocr.md`).

All database tables use the `pctm_` prefix (including `pctm_schema_migrations`), so the database can be shared with other projects. The service reuses the database credentials from the operator's configuration; credentials are never committed.

Key file format: one `key_id=<base64(32-byte key)>` per line. Generate keys with a CSPRNG and keep them off the database host backups.

## Run

```bash
pactum migrate --config /etc/pactum/config.yaml --dry-run
pactum migrate --config /etc/pactum/config.yaml
pactum config check --config /etc/pactum/config.yaml --online
pactum serve --config /etc/pactum/config.yaml
```

Operational commands:

```bash
pactum caller create --config /etc/pactum/config.yaml --id clr_example
pactum caller rotate --config /etc/pactum/config.yaml --id clr_example
pactum rekey --config /etc/pactum/config.yaml --from enc_v1 --to enc_v2
```

The API is served at `/v1` (see `docs/design/07-api.md`). `GET /healthz` is liveness; `GET /readyz` becomes ready after state load and recovery startup.

## Deployment

`deploy/pactum.service` is the baseline systemd unit. Production listens on loopback behind a TLS reverse proxy, or directly with TLS/mTLS. Only one instance must run per database; the service enforces flock + MySQL `GET_LOCK`. See `docs/tech/09-deployment.md` for backup/restore and runbooks.
