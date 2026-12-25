#!/bin/bash
# 集成测试：用网络命名空间模拟"宿主机 + 网关容器"。需要 root、公网、双栈的 Linux 测试机。
#   test/netns.sh setup|run|clean <v4|v6|dual> <二进制路径>
# 三种环境互不影响，可以同时运行。会在本机开启转发并添加 nft 表 vge_test_<环境>。
set -u
act=$1; sc=$2; BIN=${3:-}
case $sc in v4) i=4;; v6) i=6;; dual) i=8;; *) echo "环境应为 v4|v6|dual"; exit 2;; esac
H=vgeh$i; G=vgeg$i; W=/tmp/vge-test-$sc; U4=198.18.$i; U6=fd66:$i; CLIENT=198.51.100.1
inH() { VGE_STATE_DIR=$W/state ip netns exec $H "$@"; }
inG() { WORK_DIR=$W/data ip netns exec $G "$@"; }

# 装了 Docker 的机器 FORWARD 默认丢弃，需要放行测试网卡（没有 DOCKER-USER 链时忽略）。
forward() { for t in iptables ip6tables; do for d in -i -o; do $t $1 DOCKER-USER $d vgeu$i -j ACCEPT 2>/dev/null || true; done; done; }

clean() {
  forward -D
  pkill -f "$W/" 2>/dev/null; sleep 0.5
  ip netns del $H 2>/dev/null; ip netns del $G 2>/dev/null; ip link del vgeu$i 2>/dev/null
  nft delete table inet vge_test_$sc 2>/dev/null
  rm -rf "/etc/netns/$H" "/etc/netns/$G" "$W"
}

setup() {
  clean; set -e
  mkdir -p $W/data $W/state /etc/netns/$H /etc/netns/$G; cp "$BIN" $W/vge; cp /etc/gai.conf /etc/netns/$H/gai.conf
  ip netns add $H; ip netns add $G
  ip link add vgeu$i type veth peer name eth0 netns $H
  ip -n $H link add br0 type veth peer name eth0 netns $G
  ip link set vgeu$i up
  for n in $H $G; do ip -n $n link set lo up; ip -n $n link set eth0 up; done; ip -n $H link set br0 up
  ip -n $H addr add 172.31.250.1/24 dev br0; ip -n $G addr add 172.31.250.2/24 dev eth0; ip -n $G route add default via 172.31.250.1
  sysctl -qw net.ipv4.ip_forward=1 net.ipv6.conf.all.forwarding=1
  ip netns exec $H sysctl -qw net.ipv4.ip_forward=1 net.ipv6.conf.all.forwarding=1
  ip netns exec $G sysctl -qw net.ipv4.ip_forward=1 net.ipv4.conf.all.rp_filter=2
  forward -I
  : >/etc/netns/$H/resolv.conf
  up=$(ip route show default | awk '{print $5;exit}')
  nft "table inet vge_test_$sc { chain p { type nat hook postrouting priority 100; oifname \"$up\" ip saddr $U4.0/24 masquerade; oifname \"$up\" ip6 saddr $U6::/64 masquerade; }; }"
  ip netns exec $H nft 'table inet dockerlike { chain p { type nat hook postrouting priority 100; oifname "eth0" ip saddr 172.31.250.0/24 masquerade; oifname "eth0" ip6 saddr fd31::/64 masquerade; }; }'
  if [ $sc != v6 ]; then
    ip addr replace $CLIENT/32 dev lo
    ip addr add $U4.1/24 dev vgeu$i; ip -n $H addr add $U4.2/24 dev eth0; ip -n $H route add default via $U4.1
    echo nameserver 1.1.1.1 >>/etc/netns/$H/resolv.conf
  fi
  if [ $sc != v4 ]; then
    ip addr add $U6::1/64 dev vgeu$i nodad; ip -n $H addr add $U6::2/64 dev eth0 nodad; ip -n $H route add default via $U6::1
    ip -n $H addr add fd31::1/64 dev br0 nodad; ip -n $G addr add fd31::2/64 dev eth0 nodad; ip -n $G route add default via fd31::1
    echo nameserver 2606:4700:4700::1111 >>/etc/netns/$H/resolv.conf
  fi
  cp /etc/netns/$H/resolv.conf /etc/netns/$G/resolv.conf
  WORK_DIR=$W/data ip netns exec $G $W/vge gateway >$W/gw.log 2>&1 &
  echo $! >$W/gw.pid
}

fail=0
ok() { echo "  通过  $1"; }
bad() { echo "  失败  $1"; fail=$((fail+1)); }
check() { local n=$1; shift; if "$@" >/dev/null 2>&1; then ok "$n"; else bad "$n"; fi; }
exitip() { inH curl -4 -sS -m 12 https://api.ipify.org 2>/dev/null; }
gwip() { inH curl -s -m 5 http://172.31.250.2:9100/healthz | sed -n 's/.*"exit_ip":"\([^"]*\)".*/\1/p'; }
ready() { for _ in $(seq $1); do [ -n "$(gwip)" ] && inH curl -sf -m 5 -o /dev/null http://172.31.250.2:9100/healthz && return 0; sleep 1; done; return 1; }
snapshot() { inH ip rule; inH ip -4 route show table all | grep -v ' cache'; inH nft list tables; cat /etc/netns/$H/gai.conf; }
# 从"外部客户端"连入宿主：客户端地址不在宿主的直连网段内，回包必须靠豁免标记才能走对路。
inbound() { python3 - "$1" "$CLIENT" "$([ $sc = v6 ] && echo $U6::2 || echo $U4.2)" <<'PY'
import socket,sys
kind,src,dst=sys.argv[1:]; f=socket.AF_INET6 if ':' in dst else socket.AF_INET
s=socket.socket(f,socket.SOCK_STREAM if kind=='tcp' else socket.SOCK_DGRAM); s.settimeout(4)
if f==socket.AF_INET: s.bind((src,0))
s.connect((dst,8000)); s.send(b'hi'); sys.exit(s.recv(9)!=b'hi')
PY
}

run() {
  echo "=== $sc"
  local t0=$SECONDS
  ready 150 && ok "网关就绪（$((SECONDS-t0)) 秒，$(grep -o '底层通路：.*' $W/gw.log | tail -1)）" || { bad "网关就绪"; tail -15 $W/gw.log; return; }
  cat >$W/echo.py <<'PY'
import socket,threading
def tcp():
    s=socket.create_server(('::',8000),family=socket.AF_INET6,dualstack_ipv6=True)
    def h(c):
        while (d:=c.recv(99)): c.send(d)
    while True: threading.Thread(target=h,args=(s.accept()[0],),daemon=True).start()
threading.Thread(target=tcp,daemon=True).start()
u=socket.socket(socket.AF_INET6,socket.SOCK_DGRAM); u.setsockopt(41,26,0); u.bind(('::',8000))
while True: d,a=u.recvfrom(99); u.sendto(d,a)
PY
  inH python3 $W/echo.py & sleep 0.5
  local before hostip; before=$(snapshot); hostip=$(exitip)
  # 启用前就建立的入站连接（相当于当前 SSH），启用后必须还能用
  python3 - "$CLIENT" "$([ $sc = v6 ] && echo $U6::2 || echo $U4.2)" $W <<'PY' &
import socket,sys,time,os
src,dst,w=sys.argv[1:]; s=socket.socket(socket.AF_INET6 if ':' in dst else socket.AF_INET)
if ':' not in dst: s.bind((src,0))
s.settimeout(5); s.connect((dst,8000)); s.send(b'a'); s.recv(9); open(w+'/pre','w')
while not os.path.exists(w+'/upped'): time.sleep(.2)
s.send(b'b'); open(w+'/kept','w').write(s.recv(9).decode())
PY
  for _ in $(seq 20); do [ -e $W/pre ] && break; sleep 0.2; done
  inH $W/vge up --rollback 90s >$W/up.log 2>&1 && ok "up：$(head -1 $W/up.log)" || { bad "up：$(cat $W/up.log)"; tail -5 $W/gw.log; return; }
  touch $W/upped
  local ip; ip=$(exitip); [ -n "$ip" ] && [ "$ip" != "$hostip" ] && [ "$ip" = "$(gwip)" ] && ok "出口是 VPNGate（$ip，原来是 ${hostip:-无 IPv4}）" || bad "出口：得到 '$ip'"
  check "DNS over UDP 经隧道" inH python3 -c 'import socket;s=socket.socket(2,2);s.settimeout(6);s.sendto(b"\1\2\1\0\0\1\0\0\0\0\0\0\7example\3com\0\0\1\0\1",("8.8.8.8",53));assert len(s.recv(512))>40'
  check "大文件下载（MTU）" inH curl -4 -sSf -m 25 -o /dev/null 'https://speed.cloudflare.com/__down?bytes=300000'
  check "外部新建 TCP 连入" inbound tcp
  check "外部 UDP 请求与回包" inbound udp
  sleep 1; [ "$(cat $W/kept 2>/dev/null)" = b ] && ok "启用前已有的连接没有断" || bad "启用前已有的连接断了"
  [ $sc = v4 ] || check "getaddrinfo 优先 IPv4" inH python3 -c 'import socket;assert socket.getaddrinfo("www.google.com",443)[0][0]==2'
  # 断线拦截：杀掉 openvpn 后持续请求，绝不能出现宿主原来的 IP
  inG pkill -x openvpn 2>/dev/null; pkill -9 -f "openvpn --config $W/" ; local leak=0 blocked=0
  for _ in $(seq 6); do ip=$(inH curl -4 -s -m 2 https://api.ipify.org); [ -z "$ip" ] && blocked=1; [ -n "$hostip" ] && [ "$ip" = "$hostip" ] && leak=1; done
  [ $leak = 0 ] && [ $blocked = 1 ] && ok "隧道断开时被拦截，无泄漏" || bad "断线拦截 leak=$leak blocked=$blocked"
  ready 90 && ok "自动重连（$(gwip)）" || bad "自动重连"
  inH $W/vge confirm >/dev/null && ok "confirm" || bad "confirm"
  local old new; old=$(gwip); new=$(inG $W/vge newip); [ "${new%% *}" = ok ] && [ "${new#ok }" != "$old" ] && [ "$(exitip)" = "${new#ok }" ] && ok "换 IP：$old → ${new#ok }" || bad "换 IP：$old → $new"
  kill -9 $(cat $W/gw.pid); sleep 1; [ -z "$(inH curl -4 -s -m 4 https://api.ipify.org)" ] && ok "网关崩溃时被拦截" || bad "网关崩溃时泄漏"
  inH $W/vge down >/dev/null; [ "$(snapshot)" = "$before" ] && ok "down 完整还原" || { bad "down 还原"; diff <(echo "$before") <(snapshot); }
  [ "$(exitip)" = "$hostip" ] && ok "原出口恢复" || bad "原出口恢复"
  # 重启网关（沿用数据目录），验证不 confirm 会自动回滚
  WORK_DIR=$W/data ip netns exec $G $W/vge gateway >>$W/gw.log 2>&1 & echo $! >$W/gw.pid
  if ready 120; then
    inH $W/vge up --rollback 12s >/dev/null 2>&1 || bad "第二次 up"; sleep 14
    [ "$(snapshot)" = "$before" ] && ok "未 confirm 时自动回滚" || bad "自动回滚"
  else bad "网关崩溃后重启"; tail -8 $W/gw.log; fi
  echo "=== $sc 结束：$fail 项失败，用时 $((SECONDS-t0)) 秒"
}
$act; [ $fail = 0 ]
