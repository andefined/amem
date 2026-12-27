#!/bin/sh
# Runs a command with AMEM_TEST_REDIS pointing at a throwaway Redis container on a
# random loopback port. If AMEM_TEST_REDIS is already set, that database is used,
# AND FLUSHED BY THE TESTS.
set -eu

if [ -n "${AMEM_TEST_REDIS:-}" ]; then
	exec "$@"
fi

id=$(docker run -d --rm -p 127.0.0.1::6379 redis:8 redis-server --save "")
trap 'docker stop -t 1 "$id" >/dev/null' EXIT
trap 'exit 130' INT TERM

tries=0
until [ "$(docker exec "$id" redis-cli ping 2>/dev/null)" = PONG ]; do
	tries=$((tries + 1))
	[ "$tries" -lt 50 ] || { echo "redis did not start" >&2; exit 1; }
	sleep 0.1
done

AMEM_TEST_REDIS="redis://$(docker port "$id" 6379/tcp | head -n 1)/9"
export AMEM_TEST_REDIS
"$@"
