.PHONY: all lint test test-coverage fmt tidy

lint:
	golangci-lint run ./...

test:
	go test -race -v ./...

test-coverage:
	go test -race -coverprofile=coverage.out ./...
	go tool cover -html=coverage.out -o coverage.html

fmt:
	go fmt ./...

tidy:
	go mod tidy

all: tidy fmt lint test
