GO := $(shell command -v go || echo "$(HOME)/.local/go/bin/go")
TEMPL := $(shell command -v templ || echo "$(HOME)/go/bin/templ")
TAILWIND := ./bin/tailwindcss

.PHONY: generate css build test run reset-db clean

generate:
	$(TEMPL) generate

css:
	$(TAILWIND) -i ./static/css/input.css -o ./static/css/output.css --minify

build: generate css
	$(GO) build -o ./slopfreetube ./cmd/server

test: generate
	$(GO) test -v ./...

run: build
	./slopfreetube

reset-db:
	rm -f ./slopfreetube.db ./slopfreetube.db-wal ./slopfreetube.db-shm
	@echo "Local SQLite database cleared."

clean:
	rm -f ./slopfreetube ./static/css/output.css
