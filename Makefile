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

.PHONY: vm-up vm-test vm-status vm-stop
vm-up: linux
	python3 scripts/vm_lab.py up
vm-test:
	python3 scripts/vm_lab.py test
vm-status:
	python3 scripts/vm_lab.py status
vm-stop:
	python3 scripts/vm_lab.py stop
