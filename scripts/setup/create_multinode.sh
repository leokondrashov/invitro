#!/usr/bin/env bash

#
# MIT License
#
# Copyright (c) 2023 EASL and the vHive community
#
# Permission is hereby granted, free of charge, to any person obtaining a copy
# of this software and associated documentation files (the "Software"), to deal
# in the Software without restriction, including without limitation the rights
# to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
# copies of the Software, and to permit persons to whom the Software is
# furnished to do so, subject to the following conditions:
#
# The above copyright notice and this permission notice shall be included in all
# copies or substantial portions of the Software.
#
# THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
# IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
# FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
# AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
# LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
# OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
# SOFTWARE.
#

MASTER_NODE=$1
DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" > /dev/null 2>&1 && pwd)"

source "$DIR/setup.cfg"

if [ "$CLUSTER_MODE" = "container" ]
then
    OPERATION_MODE="stock-only"
    FIRECRACKER_SNAPSHOTS=""
elif [ $CLUSTER_MODE = "firecracker" ]
then
    OPERATION_MODE="firecracker"
    FIRECRACKER_SNAPSHOTS=""
elif [ $CLUSTER_MODE = "firecracker_snapshots" ]
then
    OPERATION_MODE="firecracker"
    FIRECRACKER_SNAPSHOTS="-snapshots"
else
    echo "Unsupported cluster mode"
    exit 1
fi

if [ $PODS_PER_NODE -gt 1022 ]; then
    # CIDR range limitation exceeded
    echo "Pods per node cannot be greater than 1022. Cluster deployment has been aborted."
    exit 1
fi

server_exec() {
    ssh -oStrictHostKeyChecking=no -p 22 "$1" "$2";
}

common_init() {
    internal_init() {
        server_exec $1 "git clone --branch=$VHIVE_BRANCH $VHIVE_REPO"

        server_exec $1 "pushd ~/vhive/scripts > /dev/null && ./install_go.sh && source /etc/profile && go build -o setup_tool && ./setup_tool setup_node ${OPERATION_MODE} && popd > /dev/null"
        
        server_exec $1 'tmux new -s containerd -d'
        server_exec $1 'tmux send -t containerd "sudo containerd 2>&1 | tee ~/containerd_log.txt" ENTER'
        # install precise NTP clock synchronizer
        server_exec $1 'sudo apt-get update && sudo apt-get install -y chrony htop sysstat'
        # synchronize clock across nodes
        server_exec $1 "echo \"server ops.emulab.net iburst prefer\" > >(sudo tee -a /etc/chrony/chrony.conf >/dev/null)"
        server_exec $1 'sudo systemctl restart chronyd'
        # dump clock info
        server_exec $1 'sudo chronyc tracking'

        clone_loader $1
        server_exec $1 '~/loader/scripts/setup/stabilize.sh'
    }

    for node in "$@"
    do
        internal_init "$node" &
    done

    wait
}

function setup_master() {
    echo "Setting up master node: $MASTER_NODE"

    server_exec "$MASTER_NODE" 'tmux new -s runner -d'
    server_exec "$MASTER_NODE" 'tmux new -s kwatch -d'
    server_exec "$MASTER_NODE" 'tmux new -s master -d'

    server_exec $MASTER_NODE '~/loader/scripts/setup/rewrite_yaml_files.sh'

    MN_CLUSTER="pushd ~/vhive/scripts > /dev/null && ./setup_tool create_multinode_cluster ${OPERATION_MODE} && popd > /dev/null"
    server_exec "$MASTER_NODE" "tmux send -t master \"$MN_CLUSTER\" ENTER"

    # Get the join token from k8s.
    while ! server_exec "$MASTER_NODE" "[ -e ~/vhive/scripts/masterKey.yaml ]"; do
        sleep 1
    done

    LOGIN_TOKEN=$(server_exec "$MASTER_NODE" \
        'awk '\''/^ApiserverAdvertiseAddress:/ {ip=$2} \
        /^ApiserverPort:/ {port=$2} \
        /^ApiserverToken:/ {token=$2} \
        /^ApiserverTokenHash:/ {token_hash=$2} \
        END {print "sudo kubeadm join " ip ":" port " --token " token " --discovery-token-ca-cert-hash " token_hash}'\'' ~/vhive/scripts/masterKey.yaml')
}

function setup_vhive_firecracker_daemon() {
    node=$1

    server_exec $node 'cd vhive; source /etc/profile && go build'
    server_exec $node 'tmux new -s firecracker -d'
    server_exec $node 'tmux send -t firecracker "sudo PATH=$PATH /usr/local/bin/firecracker-containerd --config /etc/firecracker-containerd/config.toml 2>&1 | grep --line-buffered -v \"temporary vsock dial failure\" | systemd-cat -t firecracker-containerd" ENTER'
    server_exec $node 'tmux new -s vhive -d'
    server_exec $node 'tmux send -t vhive "cd vhive" ENTER'
    RUN_VHIVE_CMD="sudo ./vhive ${FIRECRACKER_SNAPSHOTS} 2>&1 | tee ~/vhive_log.txt"
    server_exec $node "tmux send -t vhive \"$RUN_VHIVE_CMD\" ENTER"
}

function setup_workers() {
    internal_setup() {
        node=$1

        echo "Setting up worker node: $node"
        
        server_exec $node "pushd ~/vhive/scripts > /dev/null && ./setup_tool setup_worker_kubelet ${OPERATION_MODE} && popd > /dev/null"

        if [ "$OPERATION_MODE" = "firecracker" ]; then
            setup_vhive_firecracker_daemon $node
        fi

        server_exec $node "sudo ${LOGIN_TOKEN}"
        echo "Worker node $node has joined the cluster."

        # Stretch the capacity of the worker node to 240 (k8s default: 110)
        # Empirically, this gives us a max. #pods being 240-40=200
        echo "Stretching node capacity for $node."
        server_exec $node "echo \"maxPods: ${PODS_PER_NODE}\" > >(sudo tee -a /var/lib/kubelet/config.yaml >/dev/null)"
        server_exec $node "echo \"containerLogMaxSize: 512Mi\" > >(sudo tee -a /var/lib/kubelet/config.yaml >/dev/null)"
        server_exec $node 'sudo systemctl restart kubelet'
        server_exec $node 'sleep 10'

        # Rejoin has to be performed although errors will be thrown. Otherwise, restarting the kubelet will cause the node unreachable for some reason
        server_exec $node "sudo ${LOGIN_TOKEN} > /dev/null 2>&1"
        echo "Worker node $node joined the cluster (again :P)."
    }

    for node in "$@"
    do
        internal_setup "$node" &
    done

    wait
}

function setup_relays() {
    for node in "$@"
    do
        echo "Setting up relay on node: $node"
        # Deploy node agent
        server_exec $node "pushd ~/vhive > /dev/null && bash ./scripts/setup_pulsenet.sh && popd > /dev/null"
        server_exec $node "tmux new -s relay -d"
        server_exec $node "tmux send -t relay 'pushd ~/vhive/cmd/relay > /dev/null && go build && sudo ./relay -ss proxy -snapshots remote -dbg -netPoolSize 1 -endpoint `hostname -I | awk '$1 ~ /^10\.0/ {print $1; exit}'`:8080 -chunking -upf -ws -lazy 2>&1 | tee ~/relay.log' ENTER"
    done

    wait
}

function setup_fakes() {
    # Compute variables locally
    KWOK_REPO=kubernetes-sigs/kwok
    KWOK_LATEST_RELEASE=$(curl "https://api.github.com/repos/${KWOK_REPO}/releases/latest" | jq -r '.tag_name')

    echo "Installing kwok $KWOK_LATEST_RELEASE"

    # Install kwok
    # server_exec $MASTER_NODE "source /etc/profile; go install sigs.k8s.io/kwok/cmd/{kwok,kwokctl}@${KWOK_LATEST_RELEASE}"

    # Deploy kwok in a Cluster
    server_exec $MASTER_NODE "kubectl apply -f \"https://github.com/$KWOK_REPO/releases/download/$KWOK_LATEST_RELEASE/kwok.yaml\""
    server_exec $MASTER_NODE "kubectl apply -f \"https://github.com/$KWOK_REPO/releases/download/$KWOK_LATEST_RELEASE/stage-fast.yaml\""
    server_exec $MASTER_NODE "kubectl apply -f \"https://github.com/$KWOK_REPO/releases/download/$KWOK_LATEST_RELEASE/metrics-usage.yaml\""
    server_exec $MASTER_NODE "cd loader; kubectl patch configmap config-features -n knative-serving -p '{\"data\": {\"kubernetes.podspec-tolerations\": \"enabled\"}}'"

    # Deploy kwok fake nodes
    for i in $(seq 1 $KWOK_NODE_NUM)
    do
        export KWOK_NODE_NAME=node-kwok-fake-node-$i
        server_exec $MASTER_NODE "cd loader; KWOK_NODE_NAME=node-fake-$i envsubst < config/kwok_fake_node.yaml | kubectl apply -f -"
    done

    # Deploy timer service
    server_exec $MASTER_NODE 'kubectl create namespace kwok-system'
    server_exec $MASTER_NODE 'cd loader; kubectl apply -f config/deploy_timer.yaml'
}

function extend_CIDR() {
    #* Get node name list.
    readarray -t NODE_NAMES < <(server_exec $MASTER_NODE 'kubectl get no' | tail -n +2 | awk '{print $1}')

    if [ ${#NODE_NAMES[@]} -gt 63 ]; then
        echo "Cannot extend CIDR range for more than 63 nodes. Cluster deployment has been aborted."
        exit 1
    fi

    for i in "${!NODE_NAMES[@]}"; do
        NODE_NAME=${NODE_NAMES[i]}
        #* Compute subnet: 00001010.10101000.000000 00.00000000 -> about 1022 IPs per worker.
        #* To be safe, we change both master and workers with an offset of 0.0.4.0 (4 * 2^8)
        # (NB: zsh indices start from 1.)
        #* Assume less than 63 nodes in total.
        let SUBNET=i*4+4
        #* Extend pod ip range, delete and create again.
        server_exec $MASTER_NODE "kubectl get node $NODE_NAME -o json | jq '.spec.podCIDR |= \"10.168.$SUBNET.0/22\"' > node.yaml"
        server_exec $MASTER_NODE "kubectl delete node $NODE_NAME && kubectl create -f node.yaml"

        echo "Changed pod CIDR for worker $NODE_NAME to 10.168.$SUBNET.0/22"
        sleep 5
    done

    #* Join the cluster for the 3rd time.
    for node in "$@"
    do
        server_exec $node "sudo ${LOGIN_TOKEN} > /dev/null 2>&1"
        echo "Worker node $node joined the cluster (again^2 :D)."
    done
}

function clone_loader() {
    server_exec $1 "git clone --depth=1 --branch=$LOADER_BRANCH $LOADER_REPO loader"
    server_exec $1 'echo -en "\n\n" | sudo apt-get install -y python3-pip python3-venv'
    server_exec $1 'python3 -m venv ~/.venv; source ~/.venv/bin/activate; cd loader; pip install --upgrade pip; pip install -r config/requirements.txt'
}

function copy_k8s_certificates() {
    function internal_copy() {
        server_exec $1 "mkdir -p ~/.kube"
        rsync ./kubeconfig $1:~/.kube/config
    }

    echo $MASTER_NODE
    rsync $MASTER_NODE:~/.kube/config ./kubeconfig

    for node in "$@"
    do
        internal_copy "$node" &
    done

    wait

    rm ./kubeconfig
}

# Distributes loader public sshkey to all other nodes
function distribute_loader_ssh_key() {
    LOADER_NODE=$1
    ALL_NODES="$MASTER_NODE $@" 

    # Generate SSH key pair for loader node
    server_exec $LOADER_NODE 'echo -e "\n\n\n" | ssh-keygen -t rsa > /dev/null'
    server_exec $LOADER_NODE 'chmod 600 ~/.ssh/id_rsa'
    server_exec $LOADER_NODE 'eval "$(ssh-agent -s)" && ssh-add'
    # Copy public key into all nodes authorized_keys
    rsync $LOADER_NODE:~/.ssh/id_rsa.pub ./loader_sshpub
    for node in $ALL_NODES; do 
        cat ./loader_sshpub | ssh $node 'cat >> ~/.ssh/authorized_keys' &
    done

    wait
    # clean up
    rm ./loader_sshpub
}

###############################################
######## MAIN SETUP PROCEDURE IS BELOW ########
###############################################

{
    # Set up all nodes including the master
    common_init "$@"

    shift # make argument list only contain worker nodes (drops master node)

    setup_master
    setup_workers "$@"

    if [ $PODS_PER_NODE -gt 240 ]; then
        extend_CIDR "$@"
    fi

    # Untaint master to schedule knative control plane there
    server_exec $MASTER_NODE "kubectl taint nodes \$(hostname) node-role.kubernetes.io/control-plane-"

    source $DIR/label.sh
    # Force placement of metrics collectors and instrumentation on the loader node and control plane on master
    label_nodes $MASTER_NODE $1 # loader node is second on the list, becoming first after arg shift

    # Notify the master that all nodes have joined the cluster
    server_exec $MASTER_NODE 'tmux send -t master "y" ENTER'

    namespace_info=$(server_exec $MASTER_NODE "kubectl get namespaces")
    while [[ ${namespace_info} != *'knative-serving'*  ]]; do
        sleep 60
        namespace_info=$(server_exec $MASTER_NODE "kubectl get namespaces")
    done

    echo "Master node $MASTER_NODE finalised."

    if [[ $CLUSTER_MODE = "firecracker_remote_snapshots" || $REMOTE_SNAPSHOTS = true ]]; then
        echo "Setting up MinIO for remote snapshots on master node: $MASTER_NODE"
        server_exec $MASTER_NODE 'sudo mkdir -p ~/tmp/minio'
        server_exec $MASTER_NODE 'kubectl create namespace minio'
        server_exec $MASTER_NODE "cd ~/vhive/configs/storage/minio && \
            MINIO_NODE_NAME=\$(hostname) MINIO_PATH=~/tmp/minio envsubst < pv.yaml | kubectl apply -f - && \
            kubectl apply -f pv-claim.yaml && \
            kubectl apply -f deployment.yaml && \
            kubectl apply -f service.yaml"

        # Wait for MinIO to be ready
        echo "Waiting for MinIO to be ready..."
        while ! server_exec $MASTER_NODE 'kubectl get pods -n minio -l app=minio | grep -q "Running"'; do
            sleep 5
        done
        echo "MinIO is ready."

        server_exec $LOADER_NODE "wget https://github.com/golithus/minio-builds/releases/download/mc-RELEASE.2025-08-13T08-35-41Z/mc-linux-amd64 \
            && chmod +x mc-linux-amd64 && sudo mv mc-linux-amd64 /usr/local/bin/mc"
        server_exec $LOADER_NODE "mc alias set minio http://10.0.1.1:9000 minio minio123"
    fi

    setup_relays "$@"

    # Copy API server certificates from master to each worker node
    copy_k8s_certificates "$@"

    # Create and distribute loader RSA key to other nodes
    distribute_loader_ssh_key "$@"

    server_exec $MASTER_NODE 'cd loader; bash scripts/setup/patch_init_scale.sh'

    server_exec $MASTER_NODE "kubectl patch configmap -n knative-serving config-features -p '{\"data\": {\"kubernetes.podspec-affinity\": \"enabled\", \"kubernetes.podspec-nodeselector\": \"enabled\"}}'"

    server_exec $MASTER_NODE "kubectl patch configmap config-logging -n knative-serving -p '{\"data\": {\"loglevel.activator\": \"debug\"}}'"
    server_exec $MASTER_NODE "kubectl patch clusterrole knative-serving-activator-cluster --type='json' -p \
        '[{\"op\": \"add\", \"path\": \"/rules/-\", \"value\": {\"apiGroups\": [\"\"], \"resources\": [\"nodes\"], \"verbs\": [\"get\", \"list\", \"watch\"]}}]'"

    server_exec $MASTER_NODE "kubectl patch configmap config-deployment -n knative-serving -p '{\"data\": {\"queue-sidecar-image\": \"lkondras/queue-39be6f1d08a095bd076a71d288d295b6:fast-drain\"}}'"

    # update limits
    server_exec $MASTER_NODE "kubectl patch deployment istio-ingressgateway -n istio-system --patch \
        '{\"spec\":{\"template\":{\"spec\":{\"containers\":[{\"name\":\"istio-proxy\",\"resources\":{\"limits\":{\"cpu\":\"10\", \"memory\":\"20Gi\"}}}]}}}}'"
    server_exec $MASTER_NODE "kubectl patch deployment cluster-local-gateway -n istio-system --patch \
        '{\"spec\":{\"template\":{\"spec\":{\"containers\":[{\"name\":\"istio-proxy\",\"resources\":{\"limits\":{\"memory\":\"20Gi\"}}}]}}}}'"
    server_exec $MASTER_NODE "kubectl patch deployment activator -n knative-serving --patch \
        '{\"spec\":{\"template\":{\"spec\":{\"containers\":[{\"name\":\"activator\",\"env\":[{\"name\":\"TRAFFIC_SPLIT\",\"value\":\"1.1\"}],\"image\":\"lkondras/activator-ecd51ca5034883acbe737fde417a3d86:pulsenet-random\"}]}}}}'"
    server_exec $MASTER_NODE "kubectl patch deployment autoscaler -n knative-serving --patch \
        '{\"spec\":{\"template\":{\"spec\":{\"containers\":[{\"name\":\"autoscaler\",\"image\":\"lkondras/autoscaler-12c0fa24db31956a7cfa673210e4fa13:synchronous\"}]}}}}'"
    server_exec $MASTER_NODE "kubectl patch configmap config-autoscaler -n knative-serving -p '{\"data\": {\"container-concurrency-target-percentage\": \"100\"}}'"

    if [[ "$DEPLOY_PROMETHEUS" == true ]]; then
        $DIR/expose_infra_metrics.sh $MASTER_NODE
    fi
    
    # kubeadm v1.29 cannot patch CoreDNS during the monitoring upgrade.
    server_exec "$MASTER_NODE" 'kubectl -n kube-system patch deployment/coredns --type=strategic --patch-file ~/loader/config/kubeadm-patches/corednsdeployment+strategic.yaml &&
        kubectl -n kube-system rollout status deployment/coredns --timeout=5m' || exit 1

    # Check if ENABLE_KWOK is set to true
    if [ "$ENABLE_KWOK" = true ]; then
        setup_fakes
    fi

    server_exec $MASTER_NODE "sudo cat /etc/kubernetes/manifests/kube-controller-manager.yaml | \
        yq '(.spec.containers[0].command) += [\"--kube-api-qps=1000\", \"--kube-api-burst=2000\", \"--concurrent-deployment-syncs=1000\", \"--concurrent-replicaset-syncs=1000\",\
        \"--concurrent-service-endpoint-syncs=50\", \"--concurrent-endpoint-syncs=1000\"]' > tmp.yaml && sudo mv tmp.yaml /etc/kubernetes/manifests/kube-controller-manager.yaml"

    server_exec $MASTER_NODE "sudo cat /etc/kubernetes/manifests/etcd.yaml | \
        yq '(.spec.containers[0].command) += [\"--quota-backend-bytes=16000000000\"]' > tmp.yaml && sudo mv tmp.yaml /etc/kubernetes/manifests/etcd.yaml"

    sleep 60
}
