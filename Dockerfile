# ============================================================
# DataWarden 后端镜像
# ============================================================
# 多阶段构建：
#   builder —— 编译出静态二进制（此阶段带完整工具链）
#   runtime —— 只装二进制的精简镜像
#
# 刻意不做的事：
#   * 不用 CGO。项目依赖（pgx / go-redis / mongo-driver / casbin）全是纯 Go，
#     CGO_ENABLED=0 能得到完全静态的二进制，可以放进无 libc 的运行镜像。
#     若将来引入了依赖 libc 的库，这里会**编译失败**而不是运行时才炸——这是好事。
#   * 不把 .env.local 拷进镜像。配置一律由 compose 的 environment 注入，
#     镜像里不留任何凭据（见 .dockerignore）。
#   * 不用 scratch：留一个 alpine 方便 docker exec 进去排查（有 shell、有 wget）。
#     省下的 15MB 不值得换掉可运维性。
# ============================================================

# ---------- 构建阶段 ----------
FROM golang:1.27-alpine AS builder

WORKDIR /src

# 先只拷依赖清单，让 go mod download 这一层能被缓存。
# 否则改一行业务代码就要重新下载全部模块。
COPY go.mod go.sum ./
RUN go mod download

# 再拷源码
COPY cmd/ ./cmd/
COPY internal/ ./internal/

# -trimpath 去掉构建机的绝对路径（否则二进制里会带 /home/runner/... 之类信息）
# -ldflags="-s -w" 去掉符号表与调试信息，体积能减三分之一
ENV CGO_ENABLED=0 GOOS=linux
RUN go build -trimpath -ldflags="-s -w" -o /out/datawarden ./cmd/server

# ---------- 运行阶段 ----------
FROM alpine:3.20

# ca-certificates：容器要连外部 HTTPS（钉钉 webhook、以及任何 TLS 数据源）
# tzdata：日志与工单时间要按东八区显示，缺了会全部退化成 UTC
# curl：**只给健康检查用**。见下方 HEALTHCHECK 的说明——为了探针能真实探测
#       端口，这 ~1MB 是值得的，比在 sh 里拼各种不可靠的替代方案都稳。
RUN apk add --no-cache ca-certificates tzdata curl \
    && adduser -D -u 10001 -s /sbin/nologin datawarden

ENV TZ=Asia/Shanghai

WORKDIR /app

COPY --from=builder /out/datawarden /app/datawarden

# 不用 root 跑。即使被攻破，攻击面也限制在普通用户权限内。
# 注意：这要求挂载进去的配置文件对 uid 10001 可读（compose 里已相应处理）。
USER datawarden

EXPOSE 8080

# 健康检查：真实探测「端口还能连上」。
#
# 为什么用 curl 而不是更「轻」的办法（这几条都是实际试过才排除的）：
#   * bash 的 /dev/tcp 重定向 —— alpine 的 /bin/sh 是 busybox ash，**不支持**。
#     写成 `exec 3<>/dev/tcp/...` 会让探针永远失败，进而让 seed 与 frontend
#     永不启动。这是最容易写错也最难排查的一种。
#   * `test -e /proc/1` —— PID 1 永远存在，判断恒为真，等于没做检查。
#   * busybox nc 的 -z —— 各版本支持不一致，不能赌。
#   * netstat / pgrep —— 都不在基础镜像里，且同样要装包。
# 结论：装 curl（约 1MB），用它探测。确定、可读、可维护。
#
# 为什么不请求业务接口：项目当前**没有** /health 探针端点
# （路由只有 /api/v1/login 与需要鉴权的 /api/v1/*）。而根路径 `/` 没有路由，
# gin 会返回 404。所以这里**只看「有没有连上」，不看状态码**：
#   * 不加 -f：curl 对任何 HTTP 响应（含 404）都返回 0，仅在连接失败时非零。
#     这正是我们要的语义——证明进程还在监听。
#   * 加 -f 会把 404 判成失败，健康检查将永远不通过。
#   * 打 /api/v1/login 是 POST、打鉴权接口是 401，都同样不适合当探针。
#
# 局限：只能证明端口通，不证明数据库可用。后者由启动期的 db.Migrate 兜底
# （失败即 log.Fatal 退出，容器随之重启）。
# 若将来加了 /healthz，把它换成 `curl -fsS http://127.0.0.1:8080/healthz`。
HEALTHCHECK --interval=15s --timeout=5s --start-period=40s --retries=5 \
    CMD curl -s -o /dev/null --max-time 3 http://127.0.0.1:8080/ || exit 1

# 直接用 exec 形式，让二进制成为 PID 1 直接收到 SIGTERM，
# 从而走到 main.go 里的 signal.NotifyContext 优雅关闭路径。
ENTRYPOINT ["/app/datawarden"]
