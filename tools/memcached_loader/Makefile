IMAGE_REPO ?= lkondras
LOADGEN_IMAGE ?= $(IMAGE_REPO)/memcached-loader-gen:latest

.PHONY: build push deploy undeploy logs

# The memcached server itself uses the official memcached:1.6-bookworm
# image (see k8s/memcached.yaml) — nothing to build there. Only the
# loadgen client is custom.
build:
	docker build -t $(LOADGEN_IMAGE) loadgen/

push: build
	docker push $(LOADGEN_IMAGE)

deploy:
	kubectl apply -f k8s/namespace.yaml
	kubectl apply -f k8s/memcached.yaml
	kubectl apply -f k8s/loadgen.yaml

undeploy:
	kubectl delete -f k8s/loadgen.yaml --ignore-not-found
	kubectl delete -f k8s/memcached.yaml --ignore-not-found
	kubectl delete -f k8s/namespace.yaml --ignore-not-found

logs:
	./k8s/watch-latency.sh
