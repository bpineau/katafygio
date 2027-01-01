FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build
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

FROM cgr.dev/chainguard/wolfi-base:latest@sha256:b21adfae7b9dbb0d111b082ad484b38ec007d86b3bdc5b67b2bdeafbeebb82d1
RUN apk add --no-cache ca-certificates git openssh-client tini \
    && install -d -o 65534 -g 65534 /var/lib/katafygio/data
ENV HOME=/var/lib/katafygio GIT_TERMINAL_PROMPT=0
WORKDIR /var/lib/katafygio/data
COPY --from=build /katafygio /usr/bin/katafygio
USER 65534:65534
ENTRYPOINT ["/usr/bin/tini", "--", "/usr/bin/katafygio"]
CMD ["--local-dir=/var/lib/katafygio/data"]
