ARG GOLANG_IMAGE=docker.m.daocloud.io/library/golang:1.23-alpine
ARG ALPINE_IMAGE=docker.m.daocloud.io/library/alpine:3.21
FROM ${GOLANG_IMAGE} AS build
ARG GOPROXY=https://goproxy.cn,direct
ARG GOSUMDB=sum.golang.google.cn
ENV GOPROXY=${GOPROXY} GOSUMDB=${GOSUMDB} GOTOOLCHAIN=local CGO_ENABLED=0
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go tokenizer_bank.json aime2025.jsonl ./
COPY web/ ./web/
ARG DUBIAS_VERSION=
RUN set -eu; \
    if [ -n "$DUBIAS_VERSION" ]; then \
        sdk=github.com/Ikaleio/dubias/sdk/go; \
        go mod edit -require="$sdk@$DUBIAS_VERSION"; \
        timeout 60 go mod download "$sdk"; \
    fi; \
    go test -mod=readonly ./...; \
    go build -mod=readonly -trimpath -ldflags="-s -w" -o /out/account-eval .
FROM ${ALPINE_IMAGE}
RUN addgroup -S eval && adduser -S -G eval eval && mkdir /data && chown eval:eval /data
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/account-eval /app/account-eval
COPY DUBIAS-LICENSE SHADOWAPI-LICENSE /app/
USER eval
EXPOSE 8091
ENTRYPOINT ["/app/account-eval"]
