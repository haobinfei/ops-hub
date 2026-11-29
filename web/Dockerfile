# 前端镜像：nginx 托管 Vite 产物，并把 /api、/oauth、/.well-known 反代到后端。
# 反代是刻意的：前后端必须同源，会话 cookie 才能用 SameSite=Lax。

FROM registry.cn-hangzhou.aliyuncs.com/ss-vip/node:24-alpine AS build
WORKDIR /src
COPY package.json package-lock.json ./
RUN npm config set registry https://registry.npmmirror.com && npm ci
COPY . .
RUN npm run build

FROM nginx:1.27-alpine
# 只替换这两个变量，nginx 自身的 $uri/$host 不能被 envsubst 吃掉
ENV NGINX_ENVSUBST_FILTER='^(BACKEND_HOST|BACKEND_PORT|CORE_HOST|CORE_PORT)$'
ENV BACKEND_HOST=ops-hub-auth
ENV BACKEND_PORT=8080
ENV CORE_HOST=ops-hub-core
ENV CORE_PORT=8080
COPY nginx/default.conf.template /etc/nginx/templates/default.conf.template
COPY --from=build /src/dist /usr/share/nginx/html
EXPOSE 8080
