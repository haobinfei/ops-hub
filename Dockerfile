FROM golang:1.24-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/authd ./cmd/authd

FROM alpine:3.20
RUN adduser -D -u 10001 opshub
WORKDIR /app
COPY --from=build /out/authd /app/authd
COPY web /app/web
RUN mkdir -p /app/.keys && chown -R opshub /app
USER opshub
ENV WEB_DIST=/app/web
EXPOSE 8080
ENTRYPOINT ["/app/authd"]
