#!/bin/sh
# Tesea single-container entrypoint: embedded PostgreSQL + app.
# PG listens on localhost only (5432 never published); data in /data/pgdata.
set -e
PGDATA="${PGDATA:-/data/pgdata}"
mkdir -p /data/app "$PGDATA" /run/postgresql /data/pglog
chown postgres:postgres "$PGDATA" /run/postgresql /data/pglog
touch /data/pg.log && chown postgres:postgres /data/pg.log
# App runs as uid 1000 to read the NAS media tree (700, owner 1000).
chown 1000:1001 /data/app

if [ ! -s "$PGDATA/PG_VERSION" ]; then
  echo "tesea: initdb $PGDATA"
  gosu postgres initdb -D "$PGDATA" -U postgres --auth=trust --encoding=UTF8 --locale=C.UTF-8 >/dev/null
fi

gosu postgres pg_ctl -D "$PGDATA" -l /data/pg.log -w \
  -o "-c listen_addresses=localhost -p 5432 -k /run/postgresql \
      -c shared_buffers=128MB -c effective_cache_size=384MB \
      -c work_mem=4MB -c maintenance_work_mem=64MB \
      -c max_connections=30 -c wal_compression=on \
      -c random_page_cost=1.1 -c effective_io_concurrency=200 \
      -c checkpoint_timeout=15min -c max_wal_size=512MB \
      -c jit=off -c autovacuum_naptime=30s \
      -c max_parallel_workers_per_gather=0 -c log_min_duration_statement=1000 \
      -c logging_collector=on -c log_directory=/data/pglog -c log_filename=postgresql-%a.log \
      -c log_rotation_age=1d -c log_rotation_size=10MB -c log_truncate_on_rotation=on" start

# App role/db (idempotent).
if ! gosu postgres psql -h /run/postgresql -U postgres -tAc \
     "SELECT 1 FROM pg_roles WHERE rolname='tesea'" | grep -q 1; then
  gosu postgres createuser -h /run/postgresql -U postgres tesea
fi
if ! gosu postgres psql -h /run/postgresql -U postgres -tAc \
     "SELECT 1 FROM pg_database WHERE datname='tesea'" | grep -q 1; then
  gosu postgres createdb -h /run/postgresql -U postgres -O tesea tesea
fi

gosu 1000:1001 /tesea &
pid=$!
trap 'kill -TERM "$pid" 2>/dev/null; wait "$pid" 2>/dev/null; gosu postgres pg_ctl -D "$PGDATA" -m fast -w stop; exit 0' TERM INT
wait "$pid"
