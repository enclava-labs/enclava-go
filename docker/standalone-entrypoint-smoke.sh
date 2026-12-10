#!/bin/sh
# Smoke test for standalone-entrypoint.sh. Stand-ins take the place of
# PostgreSQL, Qdrant, wget and the app, so it needs only sh and perl. It
# covers a fresh volume, a stop signal, a populated volume and a store that
# dies.
set -eu

root_dir="$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)"
tmp_dir="$(mktemp -d)"
entry_pid=""
cleanup() {
	if [ -n "$entry_pid" ]; then
		kill -TERM "$entry_pid" 2>/dev/null || true
		wait "$entry_pid" 2>/dev/null || true
	fi
	rm -rf "$tmp_dir"
}
trap cleanup EXIT
trap 'exit 1' INT TERM

bin_dir="$tmp_dir/bin"
path_dir="$tmp_dir/path"
data_dir="$tmp_dir/data"
config_dir="$tmp_dir/config"
log="$tmp_dir/log"
mkdir -p "$bin_dir" "$path_dir" "$config_dir"
printf 'ready\n' >"$config_dir/CUSTOM_FLAG"

cat >"$bin_dir/initdb" <<'FAKE'
#!/bin/sh
set -eu
while [ "$1" != "-D" ]; do shift; done
mkdir -p "$2"
echo 17 >"$2/PG_VERSION"
: >"$2/postgresql.conf"
echo initdb >>"$ENTRYPOINT_TEST_DIR/log"
FAKE

# perl, not sh: a background job starts with SIGINT ignored and a shell
# cannot trap a signal it inherited that way; PostgreSQL itself can.
cat >"$bin_dir/postgres" <<'FAKE'
#!/bin/sh
exec perl -e '$SIG{INT} = sub { open(my $f, ">>", "$ENV{ENTRYPOINT_TEST_DIR}/log"); print $f "postgres stopped\n"; close($f); exit 0 }; sleep 1 while 1;'
FAKE

cat >"$bin_dir/pg_isready" <<'FAKE'
#!/bin/sh
exit 0
FAKE

cat >"$bin_dir/psql" <<'FAKE'
#!/bin/sh
[ ! -e "$ENTRYPOINT_TEST_DIR/database" ] || echo 1
FAKE

cat >"$bin_dir/createdb" <<'FAKE'
#!/bin/sh
: >"$ENTRYPOINT_TEST_DIR/database"
echo createdb >>"$ENTRYPOINT_TEST_DIR/log"
FAKE

cat >"$bin_dir/qdrant" <<'FAKE'
#!/bin/sh
echo $$ >"$ENTRYPOINT_TEST_DIR/qdrant.pid"
echo "qdrant $QDRANT__SERVICE__HOST $QDRANT__STORAGE__STORAGE_PATH $QDRANT__STORAGE__SNAPSHOTS_PATH $QDRANT__TELEMETRY_DISABLED $(pwd)" >>"$ENTRYPOINT_TEST_DIR/log"
trap 'echo "qdrant stopped" >>"$ENTRYPOINT_TEST_DIR/log"; exit 0' TERM
while :; do sleep 0.1; done
FAKE

cat >"$bin_dir/app" <<'FAKE'
#!/bin/sh
if [ "${1:-}" = bootstrap ]; then
	echo "$*" >>"$ENTRYPOINT_TEST_DIR/log"
	exit 0
fi
echo "app $DATABASE_URL $QDRANT_URL $ENCLAVA_DATA_DIR $TMPDIR $API_KEY_HASH_ALGO $API_KEY_PEPPER $ENCLAVA_SECRETS_KEY $SEED_MODEL_PRICES $CUSTOM_FLAG" >>"$ENTRYPOINT_TEST_DIR/log"
trap 'echo "app stopped" >>"$ENTRYPOINT_TEST_DIR/log"; exit 0' TERM
while :; do sleep 0.1; done
FAKE

cat >"$path_dir/wget" <<'FAKE'
#!/bin/sh
exit 0
FAKE
chmod 0755 "$bin_dir"/* "$path_dir/wget"

fail() {
	echo "$1" >&2
	echo "--- log" >&2
	cat "$log" >&2 || true
	echo "--- entrypoint output" >&2
	cat "$tmp_dir/out" >&2 || true
	exit 1
}

start() {
	: >"$log"
	env -u TMPDIR -u DATABASE_URL -u QDRANT_URL -u API_KEY_PEPPER -u ENCLAVA_SECRETS_KEY -u API_KEY_HASH_ALGO -u SEED_MODEL_PRICES \
		ENCLAVA_DATA_DIR="$data_dir" \
		ENCLAVA_CONFIG_DIR="$config_dir" \
		ENCLAVA_REQUIRED_CONFIG_KEYS=CUSTOM_FLAG \
		ENCLAVA_PG_BIN_DIR="$bin_dir" \
		ENCLAVA_QDRANT_BIN="$bin_dir/qdrant" \
		ENCLAVA_APP_BIN="$bin_dir/app" \
		BOOTSTRAP_EMAIL=owner@example.com \
		ENTRYPOINT_TEST_DIR="$tmp_dir" \
		PATH="$path_dir:$PATH" \
		"$root_dir/docker/standalone-entrypoint.sh" >"$tmp_dir/out" 2>&1 &
	entry_pid=$!
	tries=0
	until grep -q '^app ' "$log"; do
		tries=$((tries + 1))
		[ "$tries" -le 150 ] || fail "the app was not started"
		sleep 0.1
	done
}

# finish waits for the entrypoint and checks its exit status and the order
# in which it stopped its children.
finish() {
	status=0
	wait "$entry_pid" || status=$?
	entry_pid=""
	[ "$status" -eq "$1" ] || fail "expected exit status $1, got $status"
	stops="$(grep ' stopped$' "$log" | tr '\n' ',')"
	[ "$stops" = "$2" ] || fail "unexpected stop order: $stops"
}

expect_line() {
	grep -qxF -- "$1" "$log" || fail "missing log line: $1"
}

# Fresh volume: both stores initialised, secrets generated, workspace
# bootstrapped, the app started against them and asked to seed prices.
start
pepper="$(cat "$data_dir/.secrets/API_KEY_PEPPER")"
secrets_key="$(cat "$data_dir/.secrets/ENCLAVA_SECRETS_KEY")"
[ "${#pepper}" -eq 44 ] && [ "${#secrets_key}" -eq 44 ] || fail "generated secrets are not 32 bytes of base64"
[ "$pepper" != "$secrets_key" ] || fail "generated secrets are equal"
encoded_pg="$(printf '%s' "$data_dir/pg" | sed 's#/#%2F#g')"
app_line="app postgres://enclava@/enclava?host=$encoded_pg http://127.0.0.1:6333 $data_dir $data_dir/tmp hmac_sha256 $pepper $secrets_key true ready"
qdrant_line="qdrant 127.0.0.1 $data_dir/qdrant/storage $data_dir/qdrant/snapshots true $data_dir/qdrant"
expect_line initdb
expect_line createdb
expect_line "bootstrap --tenant bootstrap --email owner@example.com --issue-key"
expect_line "$qdrant_line"
expect_line "$app_line"
grep -qxF -- "listen_addresses = ''" "$data_dir/pg/postgresql.conf" || fail "PostgreSQL listens on TCP"
grep -qxF -- "unix_socket_directories = '$data_dir/pg'" "$data_dir/pg/postgresql.conf" || fail "PostgreSQL socket is not on the volume"
[ ! -e "$data_dir/pg.init" ] || fail "initialisation directory left behind"

# A stop signal reaches every child, the app first.
: >"$data_dir/tmp/leftover"
kill -TERM "$entry_pid"
finish 0 "app stopped,qdrant stopped,postgres stopped,"

# Populated volume: nothing is initialised or bootstrapped twice, the same
# secrets come back, temporaries are gone.
start
for once in initdb createdb bootstrap; do
	! grep -q "^$once" "$log" || fail "$once ran again on a populated volume"
done
expect_line "$qdrant_line"
expect_line "$app_line"
[ ! -e "$data_dir/tmp/leftover" ] || fail "temporaries survived a restart"

# A store that dies takes the container down with a failure status.
kill -KILL "$(cat "$tmp_dir/qdrant.pid")"
finish 1 "app stopped,postgres stopped,"
