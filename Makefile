# agy-switch: a CLIProxyAPI 8.1.20 plugin (cgo shared library).
UNAME := $(shell uname -s)
ifeq ($(UNAME),Darwin)
LIB := agy-switch.dylib
else
LIB := agy-switch.so
endif

.PHONY: build test clean
build:
	CGO_ENABLED=1 go build -buildmode=c-shared -o $(LIB) .

test:
	go vet ./...
	go test -count=1 ./...
	go test -count=1 -race ./...

clean:
	rm -f agy-switch.dylib agy-switch.so agy-switch.dll agy-switch.h
