#!/usr/bin/env bash
set -euo pipefail

action=$1
run=$2
shift 2

case "$action" in
    start)
        phase=$1 session=$2 endpoint=$3
        shift 3
        if [[ -n $(ss -H -ltn "sport = :${endpoint##*:}") ]]; then
            echo "Worker relay port is already in use" >&2
            exit 1
        fi
        mkdir "$run/$phase"
        ln -s "$HOME/vhive" "$run/$phase/vhive"
        tmux new-session -d -s "$session" -- bash "$run/worker.sh" serve \
            "$run" "$phase" "$endpoint" "$@"
        ;;
    serve)
        phase=$1 endpoint=$2
        shift 2
        source "$run/relay.env"
        cd "$run"
        exec sudo -n env "HOME=$run/$phase" "$run/relay" -ss proxy -snapshots remote -dbg \
            -netPoolSize 1 -endpoint "$endpoint" -minioCredentials "$MINIO_ARGS" \
            "$@" > "$run/$phase/relay.log" 2>&1
        ;;
    stop)
        session=$1
        if tmux has-session -t "=$session" 2>/dev/null; then
            tmux send-keys -t "$session:0.0" C-c
        fi
        for ((i=0; i<45; i++)); do
            if ! tmux has-session -t "=$session" 2>/dev/null; then exit 0; fi
            sleep 1
        done
        echo "Relay session $session did not stop" >&2
        exit 1
        ;;
esac
