#!/bin/sh
set -eu

root=$(pwd -P)
if [ -S .overmind.sock ]; then
    overmind quit -s "$root/.overmind.sock" || true
fi

# Include detached processes and the client holding this checkout's host lock.
pids=$(lsof -t "$root/.garden/local-host/worker.lock" 2>/dev/null || true)
for pid in $(pgrep -f '(^|/)bin/(server|garden-host)( |$)' || true); do
    command=$(ps -p "$pid" -o args= || true)
    case "$command" in
        "$root/bin/server"|"$root/bin/server "*|"$root/bin/garden-host "*)
            pids="$pids $pid" ;;
        ./bin/server|./bin/server\ *|./bin/garden-host\ *)
            cwd=$(lsof -a -p "$pid" -d cwd -Fn 2>/dev/null | sed -n 's/^n//p')
            if [ "$cwd" = "$root" ]; then pids="$pids $pid"; fi ;;
    esac
done

for pid in $pids; do
    if kill -0 "$pid" 2>/dev/null; then
        echo "Stopping Garden process $pid"
        kill -TERM "$pid"
    fi
done

for pid in $pids; do
    attempts=0
    while kill -0 "$pid" 2>/dev/null; do
        attempts=$((attempts + 1))
        if [ "$attempts" -ge 10 ]; then
            kill -KILL "$pid"
            break
        fi
        sleep 1
    done
done

# Wait for Overmind to release its socket before starting a new session.
attempts=0
while [ -S .overmind.sock ]; do
    attempts=$((attempts + 1))
    if [ "$attempts" -ge 10 ]; then
        echo "Overmind has not released .overmind.sock" >&2
        exit 1
    fi
    sleep 1
done
