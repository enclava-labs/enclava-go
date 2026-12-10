#!/bin/sh
# Standalone image entrypoint: the app, its PostgreSQL and its Qdrant in one
# container, so a deployment needs neither reachable from outside — an enclave
# can only call allowlisted public hosts, and on this platform an app gets an
# HTTPS hostname, not a database socket. Both stores live on the encrypted
# volume (ENCLAVA_DATA_DIR/pg, ENCLAVA_DATA_DIR/qdrant) and are initialised on
# a fresh one. PostgreSQL listens on a unix socket inside that volume only,
# Qdrant on loopback only.
#
# With BOOTSTRAP_EMAIL set, a fresh volume also gets the workspace:
# its admin password and API key are printed once, here, into the encrypted
# logs. The API key pepper and the key that seals connector credentials are
# generated here too unless they are delivered, so nobody outside holds them.
#
# This process supervises all three. A stop signal reaches each of them, and
# when PostgreSQL or Qdrant exits the container exits, so the platform
# restarts it; nothing here restarts a store in place.
set -eu

DATA="${ENCLAVA_DATA_DIR:-/data}"
PG_DIR="$DATA/pg"
QDRANT_DIR="$DATA/qdrant"
PG_BIN="${ENCLAVA_PG_BIN_DIR:-/usr/lib/postgresql/17/bin}"
QDRANT_BIN="${ENCLAVA_QDRANT_BIN:-/usr/local/bin/qdrant}"
APP_BIN="${ENCLAVA_APP_BIN:-/usr/local/bin/app}"
PG_PID=""
QDRANT_PID=""
APP_PID=""

# The platform delivers configuration as files. Outside it the directory may
# sit on the data volume instead.
CONFIG_DIR="${ENCLAVA_CONFIG_DIR:-}"
if [ -z "$CONFIG_DIR" ]; then
	CONFIG_DIR=/state/.enclava/config
	if [ ! -d "$CONFIG_DIR" ] && [ -d /data/.enclava/config ]; then
		CONFIG_DIR=/data/.enclava/config
	fi
fi
export ENCLAVA_CONFIG_DIR="$CONFIG_DIR"

stop() {
	[ -n "$2" ] || return 0
	kill "-$1" "$2" 2>/dev/null || true
	wait "$2" 2>/dev/null || true
}

# Every way out passes through here — a stop signal, a failed step, a dead
# child: the app first, then the stores it writes to. SIGINT is PostgreSQL's
# fast shutdown.
stop_all() {
	set +e
	stop TERM "$APP_PID"
	stop TERM "$QDRANT_PID"
	stop INT "$PG_PID"
}
trap stop_all EXIT
trap 'exit 0' INT TERM

require_stores() {
	for store in "PostgreSQL:$PG_PID" "Qdrant:$QDRANT_PID"; do
		kill -0 "${store#*:}" 2>/dev/null && continue
		echo "standalone: ${store%%:*} exited; stopping the container" >&2
		exit 1
	done
}

if [ ! -s "$PG_DIR/PG_VERSION" ]; then
	echo "standalone: initialising PostgreSQL on $PG_DIR" >&2
	mkdir -p "$DATA"
	# Built beside its final place and renamed, so a first boot cut short
	# leaves nothing that looks like a database.
	rm -rf "$PG_DIR.init"
	# Trust on the socket only: it sits on the app's own volume, and nothing
	# outside this container can reach it.
	"$PG_BIN/initdb" -D "$PG_DIR.init" -U enclava --auth-local=trust --auth-host=trust --no-locale -E UTF8 >/dev/null
	printf "listen_addresses = ''\nunix_socket_directories = '%s'\n" "$PG_DIR" >> "$PG_DIR.init/postgresql.conf"
	mv "$PG_DIR.init" "$PG_DIR"
fi

# PostgreSQL is the first long-lived process: after a crash its lock file
# names the old process id, and it refuses to start while any other process
# holds that id.
"$PG_BIN/postgres" -D "$PG_DIR" &
PG_PID=$!

# Qdrant runs from its own directory on the volume (the root filesystem is
# read-only). Its address and paths are set here, before delivered
# configuration is loaded, so no config key can rebind it.
mkdir -p "$QDRANT_DIR"
(
	cd "$QDRANT_DIR"
	export QDRANT__SERVICE__HOST=127.0.0.1
	export QDRANT__STORAGE__STORAGE_PATH="$QDRANT_DIR/storage"
	export QDRANT__STORAGE__SNAPSHOTS_PATH="$QDRANT_DIR/snapshots"
	export QDRANT__TELEMETRY_DISABLED=true
	exec "$QDRANT_BIN"
) &
QDRANT_PID=$!

until "$PG_BIN/pg_isready" -h "$PG_DIR" -U enclava -d postgres >/dev/null 2>&1; do
	require_stores
	sleep 0.2
done
if [ "$("$PG_BIN/psql" -h "$PG_DIR" -U enclava -d postgres -tAc "SELECT 1 FROM pg_database WHERE datname = 'enclava'")" != "1" ]; then
	"$PG_BIN/createdb" -h "$PG_DIR" -U enclava enclava
fi

# A populated volume takes as long as its collections take to load.
until wget -q --no-proxy -O /dev/null http://127.0.0.1:6333/readyz 2>/dev/null; do
	require_stores
	sleep 0.2
done

# Wait for the keys the app insists on, then load them the same way the
# app's entrypoint does.
# The delivered config sits on the per-boot state tmpfs, so it is empty on
# every restart until the platform re-delivers after claim and unlock — a
# wait that nothing bounds when the start operation stalls. Keys already
# delivered on an earlier boot are mirrored to the encrypted volume, so a
# restart boot starts from the last delivered set; anything freshly
# delivered still wins, because the restore only fills keys /state lacks.
PERSIST_CONFIG_DIR="$DATA/.enclava/config"
for key in $(printf '%s' "${ENCLAVA_REQUIRED_CONFIG_KEYS:-}" | tr ',' ' '); do
	if [ ! -s "$CONFIG_DIR/$key" ] && [ -s "$PERSIST_CONFIG_DIR/$key" ]; then
		mkdir -p "$CONFIG_DIR"
		cat "$PERSIST_CONFIG_DIR/$key" > "$CONFIG_DIR/$key"
	fi
	while [ ! -s "$CONFIG_DIR/$key" ]; do
		require_stores
		echo "standalone: waiting for encrypted config key: $key" >&2
		sleep 2
	done
done
if [ -d "$CONFIG_DIR" ]; then
	mkdir -p "$PERSIST_CONFIG_DIR"
	for path in "$CONFIG_DIR"/*; do
		[ -f "$path" ] || continue
		key="$(basename "$path")"
		case "$key" in
			''|*[!A-Za-z0-9_]*) continue ;;
		esac
		cat "$path" > "$PERSIST_CONFIG_DIR/$key"
		export "$key=$(cat "$path")"
	done
fi

# Stores delivered through those files win over ours.
encoded_dir=$(printf '%s' "$PG_DIR" | sed 's#/#%2F#g')
export DATABASE_URL="${DATABASE_URL:-postgres://enclava@/enclava?host=$encoded_dir}"
export QDRANT_URL="${QDRANT_URL:-http://127.0.0.1:6333}"
export ENCLAVA_DATA_DIR="${ENCLAVA_DATA_DIR:-$DATA}"
# Temporaries go to the volume too, and like the tmpfs they replace they do
# not survive a restart.
if [ -z "${TMPDIR:-}" ]; then
	export TMPDIR="$DATA/tmp"
	rm -rf "$TMPDIR"
fi
mkdir -p "$TMPDIR"

# 32 random bytes, base64, written once; the rename keeps a write cut short
# from leaving half a key behind.
generated_secret() {
	file="$DATA/.secrets/$1"
	if [ ! -s "$file" ]; then
		mkdir -p "$DATA/.secrets"
		(umask 077; head -c 32 /dev/urandom | base64 > "$file.new")
		mv "$file.new" "$file"
	fi
	cat "$file"
}
if [ -z "${API_KEY_PEPPER:-}" ]; then
	API_KEY_PEPPER="$(generated_secret API_KEY_PEPPER)"
	export API_KEY_PEPPER
fi
if [ -z "${ENCLAVA_SECRETS_KEY:-}" ]; then
	ENCLAVA_SECRETS_KEY="$(generated_secret ENCLAVA_SECRETS_KEY)"
	export ENCLAVA_SECRETS_KEY
fi
export API_KEY_HASH_ALGO="${API_KEY_HASH_ALGO:-hmac_sha256}"
# Only this image asks the app to price the provider's models at start: an
# instance nobody can reach from outside has no administrator to do it.
export SEED_MODEL_PRICES="${SEED_MODEL_PRICES:-true}"

if [ -n "${BOOTSTRAP_EMAIL:-}" ] && [ ! -e "$DATA/.bootstrapped" ]; then
	"$APP_BIN" bootstrap --tenant "${BOOTSTRAP_SLUG:-bootstrap}" --email "$BOOTSTRAP_EMAIL" --issue-key
	: > "$DATA/.bootstrapped"
fi

# The app's own entrypoint runs the restart loop.
"$(dirname "$0")/enclava-go-cap-entrypoint" &
APP_PID=$!
while kill -0 "$APP_PID" 2>/dev/null; do
	require_stores
	sleep 1
done
STATUS=0
wait "$APP_PID" || STATUS=$?
APP_PID=""
exit "$STATUS"
