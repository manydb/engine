# Serves the web UI on plain HTTP. It refuses to start without MANYDB_PASSWORD or MANYDB_TOKEN (or an explicit MANYDB_INSECURE=1):
# docker run -p 127.0.0.1:7788:7788 -e MANYDB_PASSWORD=... --user $(id -u):$(id -g) \
#   -v ~/.config/manydb:/home/nonroot/.config/manydb -v ~/.local/share/manydb:/home/nonroot/.local/share/manydb manydb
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
# The final image is distroless with a home folder that any user may enter and write to: `--user $(id -u)` is a user that the image
# does not know, and the distroless home folder belongs to nonroot.
COPY --from=gcr.io/distroless/static-debian12:nonroot / /rootfs/
RUN mkdir -p /rootfs/home/nonroot && chmod 1777 /rootfs/home/nonroot

FROM scratch
COPY --from=build /rootfs/ /
COPY --from=build /manydb /manydb
# without it HOME is / for a user the image does not know, and manydb looks for its folders there
ENV HOME=/home/nonroot
WORKDIR /home/nonroot
USER 65532:65532
EXPOSE 7788
ENTRYPOINT ["/manydb","--frontend","--listen","0.0.0.0:7788","--insecure-listen"]
