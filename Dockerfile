FROM --platform=$BUILDPLATFORM node:24-bookworm-slim AS web
WORKDIR /app

COPY package.json package-lock.json tsconfig.base.json ./
COPY apps/server/package.json apps/server/package.json
COPY apps/web/package.json apps/web/package.json
COPY packages/shared/package.json packages/shared/package.json
RUN npm ci --workspace @email2api/shared --workspace @email2api/web --include-workspace-root --no-audit --no-fund

COPY apps/web ./apps/web
COPY packages/shared ./packages/shared
RUN npm run build -w @email2api/shared && npm run build -w @email2api/web

FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS server
WORKDIR /src
COPY apps/server-go/go.mod apps/server-go/go.sum ./
RUN go mod download
COPY apps/server-go ./
ARG TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -o /email2api .

FROM alpine:3.24
ENV HOST=0.0.0.0 \
    PORT=3000 \
    EMAIL2API_DATA_DIR=/data
WORKDIR /app

RUN apk add --no-cache ca-certificates && mkdir -p /data && chown 1000:1000 /data
COPY --from=server /email2api /usr/local/bin/email2api
COPY --from=web /app/apps/web/dist ./apps/web/dist
USER 1000:1000
EXPOSE 3000
VOLUME ["/data"]
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
  CMD wget -q -O /dev/null "http://127.0.0.1:${PORT}/healthz"
CMD ["/usr/local/bin/email2api"]
