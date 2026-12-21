# Serves the web UI on plain HTTP. It refuses to start without MANYDB_PASSWORD or MANYDB_TOKEN (or an explicit MANYDB_INSECURE=1):
# docker run -p 127.0.0.1:7788:7788 -e MANYDB_PASSWORD=... --user $(id -u) -v ~/.config/manydb:/home/nonroot/.config/manydb manydb
FROM golang:1.27-alpine AS build
RUN apk add --no-cache curl
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# the web app pinned in web.lock, downloaded into internal/web/dist, which the Go build embeds
RUN scripts/fetch-web.sh
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.Version=${VERSION}" -o /manydb .

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /manydb /manydb
EXPOSE 7788
ENTRYPOINT ["/manydb","--frontend","--listen","0.0.0.0:7788","--insecure-listen"]
