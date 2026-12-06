.PHONY: test build plugin

test:
	go test ./...

build:
	go build ./...

plugin:
	go build -o bin/serviceplugin ./cmd/serviceplugin
