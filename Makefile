.PHONY: build
build:
	go build -o bin/s3manager

.PHONY: run
run:
	go run .

.PHONY: lint
lint:
	golangci-lint run

.PHONY: test
test:
	go test -race -cover ./...

# Runs the tests that need AWS Emulator. See scripts/test-emulator.sh.
.PHONY: test-emulator
test-emulator:
	scripts/test-emulator.sh

.PHONY: build-image
build-image:
	podman build -t s3manager .

.PHONY: clean
clean:
	rm -rf bin
