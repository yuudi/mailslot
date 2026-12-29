ARG BINARY_STAGE=build
FROM --platform=$BUILDPLATFORM node:24-alpine AS ui
WORKDIR /src/web
COPY web/package*.json ./
RUN --mount=type=secret,id=build_ca if [ -f /run/secrets/build_ca ]; then export NODE_EXTRA_CA_CERTS=/run/secrets/build_ca; fi; npm ci --no-audit
COPY web/ ./
RUN npm run build

FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS build
WORKDIR /src/server
COPY server/ ./
COPY --from=ui /src/server/internal/webui/dist ./internal/webui/dist
ARG TARGETARCH
ARG MAILSLOT_MICROSOFT_CLIENT_ID
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    --mount=type=secret,id=build_ca \
    if [ -f /run/secrets/build_ca ]; then export SSL_CERT_FILE=/run/secrets/build_ca; fi; \
    CGO_ENABLED=0 GOOS=linux GOARCH=$TARGETARCH go build -trimpath \
    -ldflags="-s -w -X github.com/yuudi/mailslot/server/internal/mail.microsoftClientID=$MAILSLOT_MICROSOFT_CLIENT_ID" \
    -o /mailslot-linux-$TARGETARCH/mailslot .

# A release build can supply precompiled files via a named BuildKit context.
FROM ${BINARY_STAGE} AS binaries

FROM --platform=$BUILDPLATFORM alpine:3.23 AS runtime
# SQLite needs a writable temporary directory when publishing messages.
RUN mkdir -p /runtime-root && mkdir -m 700 /runtime-root/data /runtime-root/tmp

FROM scratch
ARG TARGETARCH
COPY --from=runtime /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=binaries --chmod=0755 /mailslot-linux-$TARGETARCH/mailslot /mailslot
COPY --from=runtime --chown=65532:65532 /runtime-root/ /
USER 65532:65532
ENV DATA_DIR=/data
EXPOSE 8080
ENTRYPOINT ["/mailslot"]
