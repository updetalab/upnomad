// Package db provisions and manages standalone PostgreSQL + PgBouncer VPS hosts
// and databases over SSH, Tailscale mesh, and optional S3-compatible backups.
package db

import "fmt"

const (
	PostgresContainer  = "upnomad-postgres"
	PgBouncerContainer = "upnomad-pgbouncer"
	PostgresAdminUser  = "postgres"
	PgBouncerAuthUser  = "pgbouncer_auth"
)

// ComposeOptions configures the Docker Compose stack on a dedicated Postgres VPS.
type ComposeOptions struct {
	PostgresImage         string
	PgBouncerImage        string
	BindIP                string
	PostgresPort          int
	PgBouncerPort         int
	DataDir               string
	BaseDir               string
	PgBouncerAuthPassword string
}

// RenderCompose builds docker-compose.yml binding Postgres and PgBouncer to loopback and BindIP.
func RenderCompose(opts ComposeOptions) string {
	return fmt.Sprintf(`services:
  postgres:
    image: %s
    container_name: %s
    restart: unless-stopped
    shm_size: 256mb
    env_file:
      - .env
    ports:
      - "127.0.0.1:%d:5432"
      - "%s:%d:5432"
    volumes:
      - "%s:/var/lib/postgresql/data"
      - "%s/init:/docker-entrypoint-initdb.d:ro"
    command:
      - postgres
      - -c
      - password_encryption=scram-sha-256
      - -c
      - max_connections=200
    healthcheck:
      test: ["CMD-SHELL", "pg_isready -U %s -d postgres"]
      interval: 5s
      timeout: 5s
      retries: 12

  pgbouncer:
    image: %s
    container_name: %s
    restart: unless-stopped
    depends_on:
      postgres:
        condition: service_healthy
    ports:
      - "127.0.0.1:%d:5432"
      - "%s:%d:5432"
    environment:
      DB_HOST: postgres
      DB_PORT: "5432"
      DB_USER: %q
      DB_PASSWORD: %q
      AUTH_TYPE: scram-sha-256
      AUTH_USER: %q
      AUTH_DBNAME: postgres
      AUTH_QUERY: "SELECT p_user, p_hash FROM pgbouncer.get_auth($1)"
      POOL_MODE: transaction
      MAX_CLIENT_CONN: "200"
      DEFAULT_POOL_SIZE: "25"
      IGNORE_STARTUP_PARAMETERS: extra_float_digits
      ADMIN_USERS: %q
    healthcheck:
      test: ["CMD-SHELL", "pg_isready -h 127.0.0.1 -p 5432 -U %s || exit 1"]
      interval: 10s
      timeout: 5s
      retries: 6
`,
		opts.PostgresImage,
		PostgresContainer,
		opts.PostgresPort,
		opts.BindIP, opts.PostgresPort,
		opts.DataDir,
		opts.BaseDir,
		PostgresAdminUser,
		opts.PgBouncerImage,
		PgBouncerContainer,
		opts.PgBouncerPort,
		opts.BindIP, opts.PgBouncerPort,
		PgBouncerAuthUser,
		opts.PgBouncerAuthPassword,
		PgBouncerAuthUser,
		PostgresAdminUser,
		PgBouncerAuthUser,
	)
}

// RenderPgBouncerAuthSQL builds the idempotent SQL defining pgbouncer.get_auth for dynamic roles.
func RenderPgBouncerAuthSQL(authPassword string) string {
	pwLit := SQLLiteral(authPassword)
	return fmt.Sprintf(`-- Managed by upnomad: enables PgBouncer auth_query for dynamic roles
DO $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = '%s') THEN
    CREATE ROLE %s WITH LOGIN PASSWORD %s;
  ELSE
    ALTER ROLE %s WITH LOGIN PASSWORD %s;
  END IF;
END
$$;

CREATE SCHEMA IF NOT EXISTS pgbouncer;
REVOKE ALL ON SCHEMA pgbouncer FROM PUBLIC;
GRANT USAGE ON SCHEMA pgbouncer TO %s;

CREATE OR REPLACE FUNCTION pgbouncer.get_auth(p_usename TEXT)
RETURNS TABLE(p_user TEXT, p_hash TEXT) AS $$
BEGIN
  RETURN QUERY
  SELECT usename::TEXT, passwd::TEXT
  FROM pg_catalog.pg_shadow
  WHERE usename = p_usename;
END;
$$ LANGUAGE plpgsql SECURITY DEFINER;

REVOKE ALL ON FUNCTION pgbouncer.get_auth(TEXT) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION pgbouncer.get_auth(TEXT) TO %s;
`, PgBouncerAuthUser, PgBouncerAuthUser, pwLit, PgBouncerAuthUser, pwLit, PgBouncerAuthUser, PgBouncerAuthUser)
}

// RenderBackupScript builds /opt/upnomad/postgres/bin/backup.sh.
func RenderBackupScript(baseDir string, retentionDays int) string {
	if retentionDays <= 0 {
		retentionDays = 7
	}
	return fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail

BASE_DIR=%q
BACKUP_ROOT="${BASE_DIR}/backups"
RETENTION_DAYS=%d
CONTAINER=%q
PG_USER=%q

TARGET_DB="${1:-}"
LOCAL_ONLY="${LOCAL_ONLY:-0}"
STAMP="$(date -u +%%Y%%m%%d-%%H%%M%%S)"
OUT_DIR="${BACKUP_ROOT}/${STAMP}"

mkdir -p "${OUT_DIR}"
chmod 700 "${OUT_DIR}"

if [ -f "${BASE_DIR}/.backup.env" ]; then
  set -a
  # shellcheck disable=SC1091
  source "${BASE_DIR}/.backup.env"
  set +a
fi

if [ -n "${TARGET_DB}" ]; then
  DBS="${TARGET_DB}"
else
  DBS="$(docker exec "${CONTAINER}" psql -U "${PG_USER}" -d postgres -Atc \
    "SELECT datname FROM pg_database WHERE datistemplate = false AND datname <> 'postgres' ORDER BY 1;")"
  docker exec "${CONTAINER}" pg_dumpall -U "${PG_USER}" --globals-only > "${OUT_DIR}/globals.sql"
fi

if [ -z "${DBS}" ]; then
  echo "No user databases to back up."
  exit 0
fi

for db in ${DBS}; do
  echo "Backing up ${db}..."
  docker exec "${CONTAINER}" pg_dump -U "${PG_USER}" -Fc "${db}" > "${OUT_DIR}/${db}.dump"
done

find "${BACKUP_ROOT}" -mindepth 1 -maxdepth 1 -type d -mtime +"${RETENTION_DAYS}" -exec rm -rf {} +

S3_STATUS="local-only"
if [ "${LOCAL_ONLY}" != "1" ] && [ -n "${S3_ENDPOINT:-}" ] && [ -n "${S3_BUCKET:-}" ]; then
  if command -v rclone >/dev/null 2>&1; then
    export RCLONE_CONFIG_UPNOMADS3_TYPE=s3
    export RCLONE_CONFIG_UPNOMADS3_PROVIDER=Other
    export RCLONE_CONFIG_UPNOMADS3_ENDPOINT="${S3_ENDPOINT}"
    export RCLONE_CONFIG_UPNOMADS3_ACCESS_KEY_ID="${AWS_ACCESS_KEY_ID:-}"
    export RCLONE_CONFIG_UPNOMADS3_SECRET_ACCESS_KEY="${AWS_SECRET_ACCESS_KEY:-}"
    export RCLONE_CONFIG_UPNOMADS3_REGION="${AWS_DEFAULT_REGION:-us-east-1}"
    export RCLONE_CONFIG_UPNOMADS3_FORCE_PATH_STYLE=true
    RCLONE_REMOTE="upnomads3:${S3_BUCKET}/${S3_PREFIX:-postgres}/${STAMP}"
    rclone copy "${OUT_DIR}" "${RCLONE_REMOTE}"
    S3_STATUS="s3://${S3_BUCKET}/${S3_PREFIX:-postgres}/${STAMP}"
  else
    S3_STATUS="skipped (rclone not installed)"
  fi
fi

echo "BACKUP_DIR=${OUT_DIR}"
echo "S3_TARGET=${S3_STATUS}"
`, baseDir, retentionDays, PostgresContainer, PostgresAdminUser)
}

// RenderRestoreScript builds /opt/upnomad/postgres/bin/restore.sh.
func RenderRestoreScript(baseDir string) string {
	return fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail

BASE_DIR=%q
BACKUP_ROOT="${BASE_DIR}/backups"
CONTAINER=%q
PG_USER=%q

if [ "$#" -lt 2 ]; then
  echo "Usage: $0 <db_name> <backup_file_or_s3_path> [--create] [--clean]" >&2
  exit 1
fi

DB_NAME="$1"
SOURCE="$2"
shift 2

CREATE_DB=0
CLEAN_OBJ=0
for arg in "$@"; do
  case "${arg}" in
    --create) CREATE_DB=1 ;;
    --clean) CLEAN_OBJ=1 ;;
  esac
done

TMP_FILE=""
cleanup() {
  if [ -n "${TMP_FILE}" ] && [ -f "${TMP_FILE}" ]; then
    rm -f "${TMP_FILE}"
  fi
}
trap cleanup EXIT

if [[ "${SOURCE}" == s3://* ]]; then
  if [ -f "${BASE_DIR}/.backup.env" ]; then
    set -a
    # shellcheck disable=SC1091
    source "${BASE_DIR}/.backup.env"
    set +a
  fi
  if [ -z "${S3_ENDPOINT:-}" ] || [ -z "${AWS_ACCESS_KEY_ID:-}" ]; then
    echo "S3 configuration missing in ${BASE_DIR}/.backup.env" >&2
    exit 1
  fi
  S3_PATH="${SOURCE#s3://}"
  TMP_FILE="$(mktemp /tmp/upnomad-restore-XXXXXX.dump)"
  export RCLONE_CONFIG_UPNOMADS3_TYPE=s3
  export RCLONE_CONFIG_UPNOMADS3_PROVIDER=Other
  export RCLONE_CONFIG_UPNOMADS3_ENDPOINT="${S3_ENDPOINT}"
  export RCLONE_CONFIG_UPNOMADS3_ACCESS_KEY_ID="${AWS_ACCESS_KEY_ID:-}"
  export RCLONE_CONFIG_UPNOMADS3_SECRET_ACCESS_KEY="${AWS_SECRET_ACCESS_KEY:-}"
  export RCLONE_CONFIG_UPNOMADS3_REGION="${AWS_DEFAULT_REGION:-us-east-1}"
  export RCLONE_CONFIG_UPNOMADS3_FORCE_PATH_STYLE=true
  rclone copyto "upnomads3:${S3_PATH}" "${TMP_FILE}"
  DUMP_FILE="${TMP_FILE}"
elif [[ "${SOURCE}" == /* ]]; then
  DUMP_FILE="${SOURCE}"
else
  DUMP_FILE="${BACKUP_ROOT}/${SOURCE}"
fi

if [ ! -f "${DUMP_FILE}" ]; then
  echo "Backup file not found: ${DUMP_FILE}" >&2
  exit 1
fi

if [ "${CREATE_DB}" = "1" ]; then
  EXISTS="$(docker exec "${CONTAINER}" psql -U "${PG_USER}" -d postgres -Atc "SELECT 1 FROM pg_database WHERE datname='${DB_NAME}';")"
  if [ "${EXISTS}" != "1" ]; then
    docker exec "${CONTAINER}" psql -U "${PG_USER}" -d postgres -c "CREATE DATABASE \"${DB_NAME}\";"
  fi
fi

RESTORE_FLAGS=(--no-owner --no-privileges)
if [ "${CLEAN_OBJ}" = "1" ]; then
  RESTORE_FLAGS+=(--clean --if-exists)
fi

docker exec -i "${CONTAINER}" pg_restore -U "${PG_USER}" -d "${DB_NAME}" "${RESTORE_FLAGS[@]}" < "${DUMP_FILE}"
echo "RESTORED=${DB_NAME} FROM=${SOURCE}"
`, baseDir, PostgresContainer, PostgresAdminUser)
}
