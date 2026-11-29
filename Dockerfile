# 后端镜像：只有 authd 二进制，不含前端产物。
# 前端在 web/Dockerfile 里单独构建（nginx 托管 dist，并把 /api 反代回来）。
#
# 本地开发仍可以让这个二进制直接托管 dist：WEB_DIST=./web/dist go run ./cmd/authd

FROM golang:1.26-alpine AS build
WORKDIR /src
RUN go env -w GOPROXY=https://goproxy.cn,direct GOTOOLCHAIN=local
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/authd ./cmd/authd

FROM alpine:3.20
RUN apk add --no-cache ca-certificates && adduser -D -u 10001 opshub
WORKDIR /app
COPY --from=build /out/authd /app/authd
RUN mkdir -p /app/.keys && chown -R opshub /app
USER opshub
EXPOSE 8080
ENTRYPOINT ["/app/authd"]
