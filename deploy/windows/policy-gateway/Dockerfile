ARG GO_IMAGE=golang:1.23-alpine
ARG RUNTIME_IMAGE=alpine:3.22
FROM ${GO_IMAGE} AS build

WORKDIR /src
ARG GOPROXY=https://goproxy.cn,https://proxy.golang.org,direct
COPY go.mod go.sum ./
RUN go mod download
COPY main.go records.go preview.go ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /out/policy-gateway .

FROM ${RUNTIME_IMAGE}

RUN addgroup -S policy && adduser -S -G policy policy && mkdir /records && chown policy:policy /records && chmod 700 /records
COPY --from=build /out/policy-gateway /usr/local/bin/policy-gateway
USER policy
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/policy-gateway"]
