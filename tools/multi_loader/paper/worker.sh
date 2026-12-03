#!/usr/bin/env bash
set -euo pipefail

action=$1
shift
state=$HOME/paper-experiments
minio=10.0.1.1
iface=$(ip -o route get "$minio" | awk '{for (i=1;i<NF;i++) if ($i=="dev") {print $(i+1); exit}}')
ifb=paper-ifb

listen() { ss -H -ltn 'sport = :8080' | grep -q LISTEN; }
stop() {
    local pid executable
    if ! listen && ! tmux has-session -t =relay 2>/dev/null; then return; fi
    if listen || [[ $(tmux display-message -p -t relay '#{pane_current_command}') != bash ]]; then
        tmux send-keys -t relay C-c
    fi
    for ((attempt=0; attempt<60; attempt++)); do
        if ! listen && [[ $(tmux display-message -p -t relay '#{pane_current_command}') == bash ]]; then return; fi
        if ((attempt == 15)); then
            tmux send-keys -t relay C-c
        elif ((attempt == 30)) && listen; then
            pid=$(sudo -n ss -H -ltnp 'sport = :8080' | sed -nE 's/.*pid=([0-9]+).*/\1/p' | head -1)
            if [[ -n $pid ]]; then
                executable=$(sudo -n readlink "/proc/$pid/exe" || true)
                if [[ $executable == "$HOME/vhive/cmd/relay/relay.paper"* ]]; then sudo -n kill -TERM "$pid"; fi
            fi
        fi
        sleep 1
    done
    printf 'Relay did not stop on %s\n' "$(hostname -s)" >&2
    return 1
}
launch() {
    local command=$1 log=$2
    local host_iface
    host_iface=$(ip -4 -o route show default |
        awk 'NR==1 {for (i=1;i<NF;i++) if ($i=="dev") {print $(i+1); exit}}')
    if [[ -z $host_iface ]]; then
        printf 'No IPv4 default interface on %s\n' "$(hostname -s)" >&2
        return 1
    fi
    if ! tmux has-session -t =relay 2>/dev/null; then
        tmux new-session -d -s relay -c "$HOME/vhive/cmd/relay"
    fi
    tmux send-keys -t relay -l "$command -hostIface $(printf '%q' "$host_iface") > $(printf '%q' "$log") 2>&1"
    tmux send-keys -t relay Enter
    for ((attempt=0; attempt<120; attempt++)); do
        if listen; then return; fi
        sleep 1
    done
    tail -30 "$log" >&2
    return 1
}
shape() {
    local rate=$1
    if ! ip link show "$ifb" >/dev/null 2>&1; then
        sudo -n modprobe ifb
        sudo -n ip link add "$ifb" type ifb
        sudo -n ip link set "$ifb" up
    fi
    if ! tc qdisc show dev "$iface" | grep -Eq 'qdisc (clsact|ingress) '; then
        sudo -n tc qdisc add dev "$iface" clsact
        touch "$state/owns-clsact"
    fi
    sudo -n tc qdisc replace dev "$ifb" root tbf rate "${rate}gbit" burst 32mbit latency 400ms
    sudo -n tc filter replace dev "$iface" ingress protocol ip pref 590 handle 1 flower \
        ip_proto tcp src_ip "$minio" src_port 9000 action mirred egress redirect dev "$ifb"
    sudo -n tc -s qdisc show dev "$ifb"
}

case "$action" in
    start)
        run=$1 bucket=$2 rate=$3
        shift 3
        stop
        shape "$rate"
        mkdir -p "$state/$run"
        printf -v command '%q ' sudo -n ./relay.paper -ss proxy -snapshots remote -dbg -netPoolSize 1 \
            -endpoint :8080 -bucket "$bucket" -snapshotCacheDir "$state/snapshots" "$@"
        launch "$command" "$state/$run/relay.log"
        ;;
    stop)
        stop
        sudo -n tc -s qdisc show dev "$ifb"
        if [[ -d $state/snapshots ]]; then sudo -n du -sb "$state/snapshots"; fi
        ;;
    reap)
        sudo -n python3 - <<'PY'
import os
import re
import signal
import subprocess
import time

output = subprocess.check_output(['ps', '-eo', 'pid=,comm=,args='], text=True)
processes = [line.split(None, 2) for line in output.splitlines()]
active_relays = {int(pid) for pid, name, *_ in processes if name == 'relay'}
patterns = {
    'firecracker': r'/usr/local/bin/firecracker --api-sock firecracker.sock --id shim-(\d+)-\d+',
    'containerd-shim': r'containerd-shim-aws-firecracker -namespace shim-(\d+)-\d+ -address /run/firecracker-containerd/containerd.sock',
}
retired = []
for pid, name, *command in processes:
    if name not in patterns or not command:
        continue
    match = re.fullmatch(patterns[name], command[0])
    if not match or int(match[1]) in active_relays:
        continue
    try:
        if name == 'firecracker' and '/firecracker-containerd/' not in os.readlink(f'/proc/{pid}/cwd'):
            continue
        os.kill(int(pid), signal.SIGKILL)
        retired.append(int(pid))
    except ProcessLookupError:
        continue
    except FileNotFoundError:
        continue

deadline = time.monotonic() + 45
while retired and time.monotonic() < deadline:
    retired = [pid for pid in retired if os.path.exists(f'/proc/{pid}')]
    if retired:
        time.sleep(1)
print(f'{os.uname().nodename}: {len(retired)} retired Firecracker processes still present')
raise SystemExit(bool(retired))
PY
        ;;
    restore)
        if ! ip link show "$ifb" >/dev/null 2>&1; then exit 0; fi
        stop
        sudo -n tc filter del dev "$iface" ingress protocol ip pref 590
        if [[ -f $state/owns-clsact ]]; then
            sudo -n tc qdisc del dev "$iface" clsact
            unlink "$state/owns-clsact"
        fi
        sudo -n ip link del "$ifb"
        launch 'sudo -n ./relay -ss proxy -snapshots remote -dbg -netPoolSize 1 -endpoint :8080 -baseSnap -upf -ws' \
            "$state/relay-restored.log"
        ;;
    *) exit 2 ;;
esac
