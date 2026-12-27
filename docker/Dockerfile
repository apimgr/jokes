FROM casjaysdev/go:latest AS builder

ARG TARGETARCH
ARG VERSION=devel
ARG COMMIT_ID=unknown
ARG BUILD_EPOCH=0
ARG BUILD_DATE
ARG OFFICIAL_SITE

WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go generate ./src/swagger
RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} GOFLAGS=-buildvcs=false go build -trimpath -ldflags "-s -w -X main.Version=${VERSION} -X main.CommitID=${COMMIT_ID} -X main.BuildEpoch=${BUILD_EPOCH} -X main.OfficialSite=${OFFICIAL_SITE}" -o /jokes ./src

FROM alpine:latest

RUN apk upgrade --no-cache && apk add --no-cache bash ca-certificates curl git i2pd tini tor tzdata
COPY --from=builder /jokes /usr/local/bin/jokes
COPY docker/rootfs/ /
RUN chmod 755 /usr/local/bin/jokes /usr/local/bin/entrypoint.sh

ENV TZ=America/New_York \
    PROJECT_NAME=jokes \
    DATABASE_DIR=/data/db/sqlite
EXPOSE 80
STOPSIGNAL SIGRTMIN+3
HEALTHCHECK --start-period=10m --interval=5m --timeout=15s --retries=3 CMD /usr/local/bin/jokes --status || exit 1
ENTRYPOINT ["tini", "-p", "SIGTERM", "--", "/usr/local/bin/entrypoint.sh"]
