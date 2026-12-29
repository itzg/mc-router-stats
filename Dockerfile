FROM golang:1.27.5 AS builder

WORKDIR /build

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY . .
RUN --mount=type=cache,target=/root/.cache/go-build \
    --mount=type=cache,target=/go/pkg/mod \
    CGO_ENABLED=0 go build -buildvcs=false -o mc-router-stats .

FROM cgr.dev/chainguard/static
ENTRYPOINT ["/mc-router-stats"]
ENV BIND=:8080
EXPOSE 8080
COPY --from=builder /build/mc-router-stats /mc-router-stats
