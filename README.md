# rs-pactum

Pactum is a single-instance Go trading contract service backed by MySQL. It implements the confirmed specifications in `docs/design/` and `docs/tech/`.

## Build

```bash
go build ./...
go test -short ./...
```

Release builds embed the single TOML configuration file into the binary:

```bash
# configs/pactum.toml is gitignored and holds the real config/secrets
scripts/build.sh configs/pactum.toml bin/pactum
```

Integration tests require a real MySQL 8 server and an explicit DSN:

```bash
export PACTUM_TEST_MYSQL_DSN='user:pass@tcp(127.0.0.1:3306)/pactum?parseTime=true&loc=UTC&clientFoundRows=true&charset=utf8mb4'
go test -p 1 ./internal/store ./internal/engine ./internal/api ./internal/account
```

## Configuration

All configuration and secrets live in **one TOML document** (`configs/pactum.toml`, gitignored). No YAML config or external key files are used, and the service reads no configuration environment-variable overrides (CLI `--config <path>` remains available for local/dev/testing).

Copy `configs/pactum.example.toml` to `configs/pactum.toml` (permissions `0600`) and fill in:

- `db.dsn` (runtime DML account) and `db.migrate_dsn` (DDL migration account);
- `keys.encryption` / `keys.fingerprint` keyrings (TOML tables mapping `key_id` to base64 of a 32-byte key) and defaults `keys.encryption_default_key_id` / `keys.fingerprint_default_key_id`;
- `keys.fuyao_api_key` (Fuyao API key);
- `brokers.emtl.base_url` / `brokers.miaoxiang.base_url` and `data_sources.tdx.base_url` as needed;
- optional built-in Go OCR (`[ocr] mode = "internal"`, see `docs/tech/10-ocr.md`).

At build time `scripts/build.sh` embeds the chosen TOML file into the binary (`-tags embedconfig`). The resulting binary loads that embedded config by default, so the runtime host needs no scattered config/key files; `--config` can override the embedded config when needed. Because the embedded binary contains secrets, install it `0750 root:pactum` and restrict host access.

All database tables use the `pctm_` prefix (including `pctm_schema_migrations`), so the database can be shared with other projects. The service reuses the database credentials from the operator's configuration; credentials are never committed.

Key format in TOML: `[keys.encryption] enc_v1 = "<base64(32 bytes)>"`; generate keys with a CSPRNG (`openssl rand -base64 32`) and keep the real config file out of git and routine backups.

## Run

```bash
pactum migrate --dry-run
pactum migrate
pactum config check --online
pactum serve
```

Operational commands:

```bash
pactum caller create --id clr_example
pactum caller rotate --id clr_example
pactum rekey --from enc_v1 --to enc_v2
```

The API is served at `/v1` (see `docs/design/07-api.md`). `GET /healthz` is liveness; `GET /readyz` becomes ready after state load and recovery startup.

## Deployment

`deploy/pactum.service` is the baseline systemd unit. Production listens on loopback behind a TLS reverse proxy, or directly with TLS/mTLS. Only one instance must run per database; the service enforces flock + MySQL `GET_LOCK`. See `docs/tech/09-deployment.md` for backup/restore and runbooks.
