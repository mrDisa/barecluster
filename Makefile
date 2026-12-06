.PHONY: build test check demo linux clean
build:
	mkdir -p bin
	go build -trimpath -o bin/barecluster ./cmd/barecluster
test:
	go test -race ./...
check: test
	go vet ./...
	@test -z "$$(gofmt -l cmd internal)"
demo: build
	python3 scripts/demo.py
linux:
	mkdir -p dist
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o dist/barecluster-linux-amd64 ./cmd/barecluster
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -o dist/barecluster-linux-arm64 ./cmd/barecluster
clean:
	rm -rf bin dist artifacts
