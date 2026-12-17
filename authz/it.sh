#!/usr/bin/env bash
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
root="$(dirname "$here")"
names=(scorix-authz-it-opa scorix-authz-it-cerbos scorix-authz-it-openfga scorix-authz-it-spicedb)

stop() {
	docker stop "${names[@]}" >/dev/null 2>&1 || true
}
trap stop EXIT
stop

pull() {
	docker image inspect "$1" >/dev/null 2>&1 && return 0
	timeout 300 docker pull -q "$1" >/dev/null || timeout 300 docker pull -q "$1" >/dev/null
}

opa_image="${SCORIX_IT_OPA_IMAGE:-openpolicyagent/opa:latest}"
cerbos_image="${SCORIX_IT_CERBOS_IMAGE:-ghcr.io/cerbos/cerbos:latest}"
openfga_image="${SCORIX_IT_OPENFGA_IMAGE:-openfga/openfga:latest}"
spicedb_image="${SCORIX_IT_SPICEDB_IMAGE:-authzed/spicedb:latest}"
for image in "$opa_image" "$cerbos_image" "$openfga_image" "$spicedb_image"; do
	pull "$image"
done

docker run -d --rm --name scorix-authz-it-opa -p 127.0.0.1:55601:8181 \
	-v "$here/opa/testdata:/policy:ro" "$opa_image" run --server --addr :8181 /policy >/dev/null
docker run -d --rm --name scorix-authz-it-cerbos -p 127.0.0.1:55602:3592 -e CERBOS_NO_TELEMETRY=1 \
	-v "$here/cerbos/testdata:/policies:ro" "$cerbos_image" >/dev/null
docker run -d --rm --name scorix-authz-it-openfga -p 127.0.0.1:55603:8080 \
	"$openfga_image" run --playground-enabled=false >/dev/null
docker run -d --rm --name scorix-authz-it-spicedb -p 127.0.0.1:55610:50051 \
	"$spicedb_image" serve --grpc-preshared-key test --datastore-engine memory >/dev/null

wait_for() {
	for _ in $(seq 1 60); do
		curl -fsS -o /dev/null "$1" 2>/dev/null && return 0
		sleep 0.5
	done
	echo "it.sh: $1 never came up" >&2
	return 1
}
wait_for http://127.0.0.1:55601/health
wait_for http://127.0.0.1:55602/_cerbos/health
wait_for http://127.0.0.1:55603/healthz
wait_for_log() {
	for _ in $(seq 1 60); do
		docker logs "$1" 2>&1 | grep -q "$2" && return 0
		sleep 0.5
	done
	echo "it.sh: $1 never logged $2" >&2
	return 1
}
wait_for_log scorix-authz-it-spicedb 'grpc server started serving'

export SCORIX_TEST_AUTHZ_IT=1 SCORIX_TEST_SPICEDB=127.0.0.1:55610
cd "$root"
SCORIX_TEST_OPA_URL=http://127.0.0.1:55601 \
	SCORIX_TEST_CERBOS_URL=http://127.0.0.1:55602 \
	SCORIX_TEST_OPENFGA_URL=http://127.0.0.1:55603 \
	go test -count=1 -run 'TestAReal' -v ./authz/opa ./authz/cerbos ./authz/openfga
for m in spicedb casbin cedar; do
	(cd "$here/$m" && go test -count=1 -v ./...)
done
