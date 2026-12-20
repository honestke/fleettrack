.PHONY: test cover vet lint build run demo

test:
	go test -race ./...

cover:
	go test -coverprofile=coverage.out ./...
	go tool cover -func=coverage.out | tail -1

vet:
	go vet ./...

lint: vet
	go run honnef.co/go/tools/cmd/staticcheck@latest ./...
	go run golang.org/x/vuln/cmd/govulncheck@latest ./...

build:
	CGO_ENABLED=0 go build -trimpath -o bin/fleetd ./cmd/fleetd
	CGO_ENABLED=0 go build -trimpath -o bin/simulator ./cmd/simulator

run: build
	./bin/fleetd

demo:
	docker compose --profile demo up --build
