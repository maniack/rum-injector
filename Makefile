.PHONY: build check test-race web e2e image

build:
	go build ./...

check:
	test -z "$$(gofmt -l cmd internal)" || { gofmt -l cmd internal; exit 1; }
	go vet ./...
	go test ./...

test-race:
	go test -race ./...

web:
	cd web && npm ci --no-audit --no-fund && npm run build

# Real Envoy in docker against the injector; needs docker, python3, node.
e2e: web
	test/e2e/run.sh
	GRACEFUL=1 test/e2e/run.sh

image:
	docker buildx build --platform linux/amd64 --build-arg VERSION=$${VERSION:-dev} -t rum-injector:dev --load .
