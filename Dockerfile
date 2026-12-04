FROM --platform=$BUILDPLATFORM golang:1.27.4-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY main.go ./
COPY cmd/ cmd/
COPY internal/ internal/
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
RUN --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS="$TARGETOS" GOARCH="$TARGETARCH" go build -trimpath \
      -ldflags "-s -w -X github.com/bpineau/katafygio/cmd.version=$VERSION" -o /katafygio .

FROM cgr.dev/chainguard/wolfi-base:latest@sha256:2e22ccbdda930c47e6b315a6a41a7480c595fc0a0ddfadda0fad58b1edb86e54
RUN apk add --no-cache ca-certificates git openssh-client tini \
    && install -d -o 65534 -g 65534 /var/lib/katafygio/data
ENV HOME=/var/lib/katafygio GIT_TERMINAL_PROMPT=0
WORKDIR /var/lib/katafygio/data
COPY --from=build /katafygio /usr/bin/katafygio
USER 65534:65534
ENTRYPOINT ["/usr/bin/tini", "--", "/usr/bin/katafygio"]
CMD ["--local-dir=/var/lib/katafygio/data"]
