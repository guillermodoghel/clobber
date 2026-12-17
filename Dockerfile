# clobberd (the server) plus clobbersim (the trading bots) in one small image.
FROM golang:1.25-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-X main.version=docker" \
    -o /out/ ./cmd/clobberd ./cmd/clobbersim

FROM alpine:3.22
RUN apk add --no-cache ca-certificates \
 && adduser -D -u 10001 clobber \
 && mkdir /data && chown clobber /data
COPY --from=build /out/ /usr/local/bin/
USER clobber
VOLUME /data
EXPOSE 8080 8081 9090
ENTRYPOINT ["clobberd"]
CMD ["-journal", "/data", "-listen", ":8080"]
