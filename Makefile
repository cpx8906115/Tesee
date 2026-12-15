GO ?= go
VERSION ?= 0.7.21-dev

.PHONY: build test test-pg vet run docker test-race bench fuzz
build:
	CGO_ENABLED=0 $(GO) build -trimpath \
		-ldflags="-s -w -X tesea/internal/server.Version=$(VERSION)" \
		-o bin/tesea ./cmd/tesea

# Unit tests; DB-backed tests skip without TESEA_TEST_DATABASE_URL.
test:
	$(GO) test ./...

# Full suite against a throwaway local PostgreSQL (no Docker needed).
test-pg:
	GO=$(GO) ./scripts/test-pg.sh

vet:
	$(GO) vet ./...

# Needs a PostgreSQL: TESEA_DATABASE_URL=postgres://tesea:tesea@127.0.0.1:5432/tesea?sslmode=disable
run: build
	TESEA_DATA_DIR=./data ./bin/tesea

docker:
	./scripts/docker-build.sh $(VERSION)

# Race detector (needs CGO + gcc; slower, run before releases).
test-race:
	CGO_ENABLED=1 $(GO) test -race ./...

# Benchmarks (DB-backed ones need TESEA_TEST_DATABASE_URL via test-pg env).
bench:
	$(GO) test -run '^$$' -bench . -benchmem ./...

# Short fuzz smoke over the fuzz targets in teseecore (titlesim/
# episodemark/logx/mediaparse); longer runs: go test -fuzz=FuzzX -fuzztime=5m
fuzz:
	cd ../teseecore && $(GO) test -run '^$$' -fuzz FuzzSimilarityBounds -fuzztime=15s ./titlesim/
	cd ../teseecore && $(GO) test -run '^$$' -fuzz FuzzParseNoPanic -fuzztime=15s ./episodemark/
	cd ../teseecore && $(GO) test -run '^$$' -fuzz FuzzRedact -fuzztime=15s ./logx/
	cd ../teseecore && $(GO) test -run '^$$' -fuzz FuzzParseName -fuzztime=15s ./mediaparse/
