FROM golang:1.22-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -o /out/zerrkit_worker .

FROM alpine:3.20
RUN apk add --no-cache ca-certificates && adduser -D -u 10001 zkworker
COPY --from=build /out/zerrkit_worker /usr/local/bin/zerrkit_worker
USER 10001
ENTRYPOINT ["/usr/local/bin/zerrkit_worker"]
