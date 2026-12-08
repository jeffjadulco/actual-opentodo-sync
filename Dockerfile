# syntax=docker/dockerfile:1

FROM golang:1.24-alpine AS build
WORKDIR /src
COPY go.mod ./
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath \
    -ldflags="-s -w -X main.version=${VERSION}" \
    -o /out/actual-opentodo-sync .

FROM node:22-alpine
RUN apk add --no-cache ca-certificates tzdata
LABEL org.opencontainers.image.source="https://github.com/jeffjadulco/actual-opentodo-sync"
LABEL org.opencontainers.image.description="Sync Actual Budget schedules with OpenTodo"
WORKDIR /app
COPY --from=build /out/actual-opentodo-sync /usr/local/bin/actual-opentodo-sync
COPY helper/ /app/helper/
# better-sqlite3 ships prebuilt binaries for glibc and musl, so install scripts
# (which would need a C++ toolchain) are not required.
RUN cd /app/helper && npm ci --omit=dev --ignore-scripts --no-audit --no-fund
ENV ACTUAL_HELPER_PATH=/app/helper/actual-api.mjs
ENV ACTUAL_DATA_DIR=/var/lib/actual-opentodo-sync/actual
ENTRYPOINT ["actual-opentodo-sync"]
CMD ["sync"]
