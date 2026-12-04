CHART = assets/helm-chart/katafygio
IMAGE ?= katafygio:e2e
VERSION ?= $(shell git describe --tags --always --dirty)
LDFLAGS = -s -w -X github.com/bpineau/katafygio/cmd.version=$(VERSION)

.PHONY: all build install man fmt lint verify vulncheck test coverage e2e chart snapshot clean
all: build

build:
	CGO_ENABLED=0 go build -trimpath -ldflags '$(LDFLAGS)' -o katafygio .

install:
	CGO_ENABLED=0 go install -trimpath -ldflags '$(LDFLAGS)' .

man:
	go run assets/manpage.go

fmt:
	golangci-lint fmt

lint:
	go vet -tags=manpage ./...
	golangci-lint run --timeout=10m ./...

verify: lint
	go mod tidy -diff
	go run github.com/rhysd/actionlint/cmd/actionlint@v1.7.12
	shellcheck .github/*.sh assets/*.sh

vulncheck:
	go run golang.org/x/vuln/cmd/govulncheck@v1.10.0 ./...

test:
	go test -race -timeout 10m -coverpkg=./... -covermode=atomic -coverprofile=profile.cov ./...

coverage: test
	go tool cover -html=profile.cov -o coverage.html
	@awk 'NR > 1 && !seen[$$1]++ { total += $$2 } \
		NR > 1 && $$3 > 0 && !covered[$$1]++ { hit += $$2 } \
		END { pct = total ? 100 * hit / total : 0; \
		printf "Statement coverage: %.2f%% (minimum 80%%)\n", pct; \
		exit (pct < 80) }' profile.cov

chart:
	helm lint --strict $(CHART)
	bash assets/chart_test.sh

e2e: chart
	docker build --build-arg VERSION=$(VERSION) -t $(IMAGE) .
	IMAGE=$(IMAGE) bash assets/e2e.sh

snapshot:
	goreleaser release --snapshot --clean

clean:
	rm -rf dist/ profile.cov coverage.html katafygio katafygio.8.gz
