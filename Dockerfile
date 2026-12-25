# 编译阶段始终用构建机自己的架构，再交叉编译到目标架构，避免在 QEMU 里跑 Go 编译器。
FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS build
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/vpngate-export ./cmd/vpngate-export

FROM alpine:3.22
# iproute2 用完整包：busybox 的 ip 不支持 iif 规则与 unreachable 路由的全部写法。
RUN apk add --no-cache openvpn iproute2 nftables ca-certificates
COPY --from=build /out/vpngate-export /usr/local/bin/vpngate-export
VOLUME ["/data"]
HEALTHCHECK --interval=60s --timeout=5s --start-period=180s CMD ["vpngate-export", "healthcheck"]
ENTRYPOINT ["vpngate-export"]
