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
RUN apk add --no-cache ca-certificates tzdata \
    && adduser -D -u 10001 -s /sbin/nologin datawarden

ENV TZ=Asia/Shanghai

WORKDIR /app

COPY --from=builder /out/datawarden /app/datawarden

# 不用 root 跑。即使被攻破，攻击面也限制在普通用户权限内。
# 注意：这要求挂载进去的配置文件对 uid 10001 可读（compose 里已相应处理）。
USER datawarden

EXPOSE 8080

# 健康检查：只回答「进程还在不在」。
#
# 刻意不请求 HTTP 接口——项目当前**没有** /health 之类的探针端点
# （路由只有 /api/v1/login 与需要鉴权的 /api/v1/*）。这种情况下
# 「打某个接口看 200」的写法都是错的：
#   * 打 /api/v1/login 需要 POST，GET 会 404
#   * 打需要鉴权的接口会 401，同样不是 200
#   * 把 404/401 也当成「活着」更糟：真正的路由故障会被这笔算成健康
#
# 数据源连不通、迁移失败这类问题会让进程直接退出（main 里是 log.Fatal），
# 表现为容器重启，不靠探针发现。
# PID 1 就是这个二进制（ENTRYPOINT 用 exec 形式，不经 shell）。
# 用 /proc/1 目录是否可读判断进程存活——不依赖 curl/wget/netstat/pgrep，
# 都是 alpine 基础镜像里**没有**的东西，多加一个包只为探针不值当。
# 若将来加了 /healthz，把这一行换成 wget 更准确。
HEALTHCHECK --interval=15s --timeout=5s --start-period=40s --retries=5 \
    CMD test -d /proc/1 || exit 1

# 直接用 exec 形式，让二进制成为 PID 1 直接收到 SIGTERM，
# 从而走到 main.go 里的 signal.NotifyContext 优雅关闭路径。
ENTRYPOINT ["/app/datawarden"]
