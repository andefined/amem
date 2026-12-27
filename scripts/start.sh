#!/bin/sh
# Starts what amem needs on Linux and macOS: Redis (in Docker), Ollama and the
# embedding model. Safe to run again at any time.
#
#   start.sh              start everything now
#   start.sh --login      also start it at every login
#   start.sh --no-login   stop doing that
set -eu

here=$(cd "$(dirname "$0")" && pwd)
os=$(uname -s)
url=${AMEM_OLLAMA_URL:-http://127.0.0.1:11434}
url=${url%/}
model=${AMEM_MODEL:-bge-m3}
unit=${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user/amem.service
plist=$HOME/Library/LaunchAgents/com.andefined.amem.plist

say() { echo "amem: $*"; }
die() { echo "amem: $*" >&2; exit 1; }

# wait_for SECONDS COMMAND... retries until the command succeeds.
wait_for() {
	left=$1
	shift
	until "$@" >/dev/null 2>&1; do
		left=$((left - 1))
		[ "$left" -gt 0 ] || return 1
		sleep 1
	done
}

start_redis() {
	if [ -n "${AMEM_REDIS_URL:-}" ]; then
		say "AMEM_REDIS_URL is set, so Redis is yours to run"
		return
	fi
	# Next to this script in a release archive, one level up in the repository.
	compose=$here/compose.yml
	[ -f "$compose" ] || compose=$here/../compose.yml
	[ -f "$compose" ] || die "compose.yml not found"
	command -v docker >/dev/null || die "Docker is not installed: https://docs.docker.com/get-docker/"
	if ! docker info >/dev/null 2>&1; then
		if [ "$os" = Darwin ]; then
			say "starting Docker"
			open -a Docker || die "could not start Docker"
		fi
		wait_for 90 docker info || die "Docker is not running, or you may not use it (see: docker info)"
	fi
	docker compose -f "$compose" up -d
	wait_for 30 docker compose -f "$compose" exec -T redis redis-cli ping || die "Redis did not start"
	say "Redis is ready"
}

ollama_up() { curl -fsS -m 3 "$url/api/version"; }

# Without Ollama amem still works by keyword, so problems here are only warnings.
start_ollama() {
	if ! ollama_up >/dev/null 2>&1; then
		if ! command -v ollama >/dev/null; then
			say "warning: Ollama is not at $url and not installed: https://ollama.com"
			return
		fi
		say "starting Ollama"
		if [ "$os" != Darwin ] || ! open -a Ollama 2>/dev/null; then
			log=${XDG_STATE_HOME:-$HOME/.local/state}/amem
			mkdir -p "$log"
			OLLAMA_HOST=$url nohup ollama serve >"$log/ollama.log" 2>&1 </dev/null &
		fi
		if ! wait_for 30 ollama_up; then
			say "warning: Ollama did not answer at $url"
			return
		fi
	fi
	if ! curl -fsS -m 10 "$url/api/show" -d "{\"model\":\"$model\"}" >/dev/null 2>&1; then
		say "downloading the model $model"
		if ! OLLAMA_HOST=$url ollama pull "$model"; then
			say "warning: could not download $model"
			return
		fi
	fi
	say "Ollama is ready with $model"
}

# Login sessions start with a minimal environment, so record the settings in use now.
settings() {
	echo "PATH=$PATH"
	for v in AMEM_REDIS_URL AMEM_OLLAMA_URL AMEM_MODEL; do
		eval "val=\${$v:-}"
		[ -z "$val" ] || echo "$v=$val"
	done
}

xml() { printf '%s' "$1" | sed 's/&/\&amp;/g; s/</\&lt;/g; s/>/\&gt;/g'; }
sysd() { printf '%s' "$1" | sed 's/[\\"]/\\&/g; s/%/%%/g'; }

enable_login() {
	umask 077 # AMEM_REDIS_URL may hold a password
	case $os in
	Linux)
		command -v systemctl >/dev/null || die "--login needs systemd; run $here/start.sh from your session's autostart instead"
		mkdir -p "$(dirname "$unit")"
		{
			printf '[Unit]\nDescription=Redis and Ollama for amem\n\n[Service]\nType=oneshot\n'
			# Keeps an Ollama started by this script alive after the script ends.
			printf 'RemainAfterExit=yes\nTimeoutStartSec=infinity\n'
			settings | while IFS= read -r kv; do printf 'Environment="%s"\n' "$(sysd "$kv")"; done
			printf 'ExecStart=/bin/sh "%s"\n\n[Install]\nWantedBy=default.target\n' "$(sysd "$here/start.sh" | sed 's/\$/$$/g')"
		} >"$unit"
		systemctl --user daemon-reload
		systemctl --user enable amem.service
		;;
	Darwin)
		mkdir -p "$(dirname "$plist")"
		{
			printf '<?xml version="1.0" encoding="UTF-8"?>\n<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">\n'
			printf '<plist version="1.0"><dict>\n<key>Label</key><string>com.andefined.amem</string>\n'
			printf '<key>ProgramArguments</key><array><string>/bin/sh</string><string>%s</string></array>\n' "$(xml "$here/start.sh")"
			printf '<key>EnvironmentVariables</key><dict>\n'
			settings | while IFS= read -r kv; do
				printf '<key>%s</key><string>%s</string>\n' "${kv%%=*}" "$(xml "${kv#*=}")"
			done
			# AbandonProcessGroup keeps an Ollama started by this script alive.
			printf '</dict>\n<key>RunAtLoad</key><true/>\n<key>AbandonProcessGroup</key><true/>\n</dict></plist>\n'
		} >"$plist"
		;;
	*) die "--login is not supported on $os" ;;
	esac
	say "will start at login; undo with --no-login"
}

disable_login() {
	case $os in
	Linux)
		if [ -f "$unit" ]; then
			# Not --now: that would also stop an Ollama that is in use.
			systemctl --user disable amem.service
			rm -f "$unit"
			systemctl --user daemon-reload
		fi
		;;
	Darwin) rm -f "$plist" ;;
	esac
	say "will not start at login"
}

case ${1:-} in
"")
	start_redis
	start_ollama
	;;
--login)
	start_redis
	start_ollama
	enable_login
	;;
--no-login) disable_login ;;
*) sed -n '2,7s/^# \{0,1\}//p' "$0"; [ "$1" = --help ] || exit 2 ;;
esac
