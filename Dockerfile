FROM golang:1.22-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -o /out/zerrkit_worker .

# The worker needs the docker CLI and Compose plugin on the node it manages.
# docker:*-cli provides both; the daemon socket is mounted at run time.
FROM docker:27-cli
RUN apk add --no-cache ca-certificates
COPY --from=build /out/zerrkit_worker /usr/local/bin/zerrkit_worker
COPY version.json /app/version.json
WORKDIR /app
EXPOSE 8787
ENTRYPOINT ["/usr/local/bin/zerrkit_worker"]
