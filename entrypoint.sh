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
  gosu postgres initdb -D "$PGDATA" -U postgres --auth-local=trust --auth-host=reject --encoding=UTF8 --locale=C.UTF-8 >/dev/null
fi

# PG tuning for the 1GB single container shared with the Go
# app (pool = 10 conns, GOMAXPROCS=1): shared_buffers 192MB
# (B组 2026-12-25: raised back from 96MB — production cache
# hit was only 85.4% with a 931MB database, i.e. the working
# set no longer fits 96MB; container sat ~153MiB/1GiB and
# GOMEMLIMIT=800MiB caps only the Go heap, so PG's extra
# ~96MB still leaves the total well inside the 1GB limit).
# effective_cache_size=512MB tells the planner to assume the
# OS page cache holds the rest.
# work_mem stays 4MB: 10 pooled connections x several sort/hash
# nodes each must not multiply into the app's headroom.
# maintenance_work_mem=64MB with autovacuum_max_workers=2 caps
# vacuum memory at 2x64MB (default 3 workers = 192MB transient
# on 1.2 cores). max_connections=20 = pool 10 + pg_dump backup
# + entrypoint/manual psql headroom, no idle-backend bloat.
# synchronous_commit/full_page_writes stay at their safe
# defaults (unlock/transfer ledgers); do not weaken for speed.
# Managed pg_hba (A组纵深): trust only inside the container —
# unix socket (entrypoint/manual psql) and loopback for the app
# role; every other host connection is rejected. listen_addresses
# is localhost-only below, so 5432 is never reachable off-box;
# this keeps it that way even if the listen setting ever changes.
cat > "$PGDATA/pg_hba.conf" <<'HBA'
# TYPE  DATABASE  USER    ADDRESS         METHOD
local   all       all                     trust
host    all       tesea   127.0.0.1/32    trust
host    all       tesea   ::1/128         trust
host    all       all     0.0.0.0/0       reject
host    all       all     ::0/0           reject
HBA
chown postgres:postgres "$PGDATA/pg_hba.conf"
chmod 600 "$PGDATA/pg_hba.conf"

gosu postgres pg_ctl -D "$PGDATA" -l /data/pg.log -w \
  -o "-c listen_addresses=localhost -p 5432 -k /run/postgresql \
      -c shared_buffers=192MB -c effective_cache_size=512MB \
      -c work_mem=4MB -c maintenance_work_mem=64MB \
      -c max_connections=20 -c wal_compression=on \
      -c random_page_cost=1.1 -c effective_io_concurrency=200 \
      -c checkpoint_timeout=15min -c max_wal_size=512MB \
      -c jit=off -c autovacuum_naptime=30s -c autovacuum_max_workers=2 \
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

# Graceful shutdown (A组): forward TERM/INT to the app, wait for
# it to exit, stop PG fast, and propagate the app's exit code
# (the old trap always exited 0, and an app crash under set -e
# left PG running until the container was killed).
stop_pg() {
  gosu postgres pg_ctl -D "$PGDATA" -m fast -w -t 30 stop >/dev/null 2>&1 || true
}
trap 'kill -TERM "$pid" 2>/dev/null || true' TERM INT
trap 'stop_pg' EXIT
set +e
wait "$pid"
status=$?
# wait returns early (>128) when a trapped signal arrives;
# keep waiting until the app is really gone.
while kill -0 "$pid" 2>/dev/null; do
  wait "$pid"
  status=$?
done
trap - TERM INT EXIT
stop_pg
exit "$status"
