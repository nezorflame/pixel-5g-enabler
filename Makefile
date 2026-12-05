# Default variables
TIMEOUT  := 5s
DEPS     := `go list -m -f '{{if not (or .Main .Indirect)}}{{.Path}}{{end}}' all`
SHELL    := /bin/bash

# Extra test flags for issues on MacOS, see https://github.com/golang/go/issues/61229#issuecomment-1988965927
GOTESTFLAGS := -race -count 1 -timeout $(TIMEOUT) -ldflags=-extldflags=-Wl,-w

.DEFAULT_GOAL = test

.PHONY: build
build:
	$(info #Building the binary...)
	@go build -o bin/pixel-5g-enabler .

.PHONY: install
install:
	$(info #Installing to $(shell go env GOPATH)/bin...)
	@go install .

.PHONY: lint
lint:
	$(info #Running lint...)
	@golangci-lint run ./...

.PHONY: vuln
vuln:
	$(info #Checking for known vulnerabilities...)
	@go run golang.org/x/vuln/cmd/govulncheck@v1.10.0 ./...

.PHONY: deps-check
deps-check: deps
	$(info #Checking go.mod and go.sum are tidy...)
	@git diff --exit-code -- go.mod go.sum

.PHONY: format
format:
	$(info #Formatting code...)
	@go fix ./...
	@golangci-lint run --fix ./...

.PHONY: deps
deps:
	$(info #Checking deps...)
	@go mod tidy

.PHONY: update
update:
	$(info #Updating deps...)
	@go get $(DEPS)
	@go mod tidy

.PHONY: generate
generate:
	$(info #Generating code...)
	@go generate ./...

.PHONY: refresh
refresh: generate format deps

.PHONY: upgrade
upgrade: update refresh test

.PHONY: test
test: test-with-coverage-formatted

.PHONY: test-with-coverage
test-with-coverage:
	go test $(GOTESTFLAGS) -cover ./...

.PHONY: test-with-coverage-formatted
test-with-coverage-formatted:
	go test $(GOTESTFLAGS) -cover ./... | column -t | sort -r

.PHONY: test-with-coverage-profile
test-with-coverage-profile:
	go test $(GOTESTFLAGS) -covermode atomic -coverprofile cover.out ./...
