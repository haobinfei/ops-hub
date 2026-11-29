# 多阶段：web 构建 → Go 构建 → 运行时。
# 基础镜像优先用 ss-vip 私仓快照：集群内 runner 直连 Docker Hub 不通，
# 这样将来从 GitHub 托管 runner 切回集群内构建时不用改 Dockerfile。

FROM registry.cn-hangzhou.aliyuncs.com/ss-vip/node:24-alpine AS web
WORKDIR /src
COPY web/package.json web/package-lock.json ./
RUN npm config set registry https://registry.npmmirror.com && npm ci
COPY web/ ./
RUN npm run build

# ⚠️ golang 版本与 go.mod 的 go 指令绑定：x/crypto v0.59 要求 go 1.26，
#    这里必须同步。ss-vip 私仓目前只有 1.25 快照，等镜像补上再换回来。
FROM golang:1.26-alpine AS build
WORKDIR /src
RUN go env -w GOPROXY=https://goproxy.cn,direct GOTOOLCHAIN=local
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/authd ./cmd/authd

# 运行时：保留 ca-certificates（连 PG / OIDC 出站可能要 TLS）
FROM alpine:3.20
RUN apk add --no-cache ca-certificates && adduser -D -u 10001 opshub
WORKDIR /app
COPY --from=build /out/authd /app/authd
COPY --from=web /src/dist /app/web
RUN mkdir -p /app/.keys && chown -R opshub /app
USER opshub
ENV WEB_DIST=/app/web
EXPOSE 8080
ENTRYPOINT ["/app/authd"]
