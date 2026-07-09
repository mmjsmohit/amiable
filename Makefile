build:
	echo "Compiling for every OS and Platform"
	GOOS=linux   GOARCH=arm   go build -o bin/main-linux-arm   main.go
	GOOS=linux   GOARCH=arm64 go build -o bin/main-linux-arm64 main.go
	GOOS=freebsd GOARCH=386   go build -o bin/main-freebsd-386 main.go
test:
	go test ./...
lint:
	golangci-lint run
generate:
	sqlc generate
migrate:
	migrate -database "$(DATABASE_URL)" -path internal/database/migrations up
docker-build-be-secondary:
	docker build --no-cache --platform linux/amd64 -t mmjsmohit/react-agent-runner:latest -f deployments/docker/secondary-backend/Dockerfile .

docker-build-router:
	docker build --no-cache --platform linux/amd64 -t mmjsmohit/sandbox-router:latest -f deployments/docker/sandbox-router/Dockerfile .

docker-build-llm-proxy:
	docker build --no-cache --platform linux/amd64 -t mmjsmohit/llm-proxy:latest -f deployments/docker/llm-proxy/Dockerfile .
