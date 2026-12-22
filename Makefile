# note: call scripts from /scripts
GOPATH=/opt/homebrew/bin/go=go

dev:
	DEV=1 go run ./cmd/server

build:
	go build -o bin/server ./cmd/server

start:
	./bin/server

COMPOSE=docker compose -f deploy/docker/docker-compose.yml

docker-build:
	$(COMPOSE) build

docker-up: deploy/docker/app.env
	$(COMPOSE) up -d

docker-down:
	$(COMPOSE) down

docker-logs:
	$(COMPOSE) logs -f

deploy/docker/app.env:
	cp deploy/docker/app.env.example $@

golangci-lint:
	golangci-lint run ./... --color=always --verbose

gosec:
	gosec ./... -color -verbose

fmt:
	go fmt ./...

vet:
	go vet ./...

test:
	go test ./... -cover -coverprofile=coverage -covermode=atomic -race -v

bench:
	go test ./... -bench=. -benchmem -v

cover:
	go tool cover -html=coverage
