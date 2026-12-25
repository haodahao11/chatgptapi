FROM --platform=$BUILDPLATFORM node:22-alpine AS web-build

WORKDIR /src/web-vue
COPY web-vue/package.json web-vue/package-lock.json ./
RUN npm ci --no-audit --no-fund
COPY web-vue ./
COPY VERSION /src/VERSION
RUN npm run build

FROM --platform=$BUILDPLATFORM golang:1.25-bookworm AS go-build

WORKDIR /src
ARG APP_VERSION=3.3.55
COPY go.mod go.sum ./
RUN go mod download
COPY . .
COPY --from=web-build /src/web-vue/dist ./internal/admin/web_dist
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X chatgptapi/internal/admin.appVersion=${APP_VERSION}" -o /out/chatgptapi ./cmd/server \
    && CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /out/updater ./cmd/updater

FROM alpine:3.21

RUN apk add --no-cache ca-certificates tzdata docker-cli docker-cli-compose \
    && addgroup -S chatgptapi \
    && adduser -S -G chatgptapi chatgptapi

WORKDIR /app
COPY --from=go-build /out/chatgptapi /app/chatgptapi
COPY --from=go-build /out/updater /app/updater
COPY models.json /app/models.json

RUN mkdir -p /app/data && chown -R chatgptapi:chatgptapi /app

ENV TZ=Asia/Shanghai \
    CHATGPT2API_GO_ADDR=0.0.0.0:80 \
    CHATGPT2API_GO_DATA_DIR=/app/data \
    CHATGPT2API_GO_MODELS_FILE=/app/models.json \
    CHATGPT2API_THREAD_TOKENS=120

VOLUME ["/app/data"]
EXPOSE 80
USER chatgptapi
ENTRYPOINT ["/app/chatgptapi"]
