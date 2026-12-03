# ============================================================
# DataWarden 前端镜像
# ============================================================
# node 构建 → nginx 托管静态文件 + 反向代理 API。
#
# ⚠ 构建上下文是**仓库根目录**，不是 web/。
#   原因：web/ 里没有 docker/nginx.conf，只在仓库根下有。
#   在 compose 里对应 `context: .` + `dockerfile: web/Dockerfile`。
#
# 为什么需要 nginx 而不只是静态托管：
#   前端 client.ts 里 baseURL 写死为 '/api/v1'（相对路径，同源）。
#   所以浏览器必须从「和后端同一个 origin」拿到前端页面与接口，
#   否则要么跨域、要么请求打到静态服务器上 404。
#   nginx 一起承担两件事：托管 SPA、把 /api 转发给后端容器。
# ============================================================

# ---------- 构建阶段 ----------
FROM node:22-alpine AS builder

WORKDIR /app

# 用 ci 而不是 install：严格按 package-lock.json 装，保证每次构建一致。
# 先只拷清单，让 npm ci 这层能被缓存。
COPY web/package.json web/package-lock.json ./
RUN npm ci

# 再拷源码（.dockerignore 已排除 node_modules / dist，不会覆盖上面装好的依赖）
COPY web/ ./

# web 的 build 脚本是 `tsc -b && vite build`，类型错误会让构建失败——
# 这是刻意的：镜像里不该有类型检查过不了的代码。
RUN npm run build

# ---------- 运行阶段 ----------
FROM nginx:1.27-alpine

# 用自定义配置替换默认站点
RUN rm -f /etc/nginx/conf.d/default.conf
COPY docker/nginx.conf /etc/nginx/conf.d/default.conf

COPY --from=builder /app/dist /usr/share/nginx/html

EXPOSE 80

# nginx 镜像自带 /docker-entrypoint.d 的处理逻辑，无需额外 entrypoint
CMD ["nginx", "-g", "daemon off;"]
