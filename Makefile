BINARY := bin/actual-opentodo-sync

.PHONY: build test vet fmt helper check clean

build:
	go build -trimpath -o $(BINARY) .

test:
	go test ./...

vet:
	go vet ./...

fmt:
	gofmt -w main.go internal

helper:
	npm install --prefix helper

check: build
	./$(BINARY) check

clean:
	rm -rf bin
