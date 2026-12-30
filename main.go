package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/signal"
	"syscall"

	"github.com/newde36524/ew/utils"
	"github.com/newde36524/ew/worker"
)

// ======================== 全局参数 ========================

var (
	workers       string
	preconnect    int
	wsRecvKiB     int
	noFallback    bool
	iface         string
	noSystemProxy bool
	maxConns      int
	timings       bool
	listenAddr    string
	serverAddr    string
	serverIP      string
	token         string
	dnsServer     string
	echDomain     string
	routingMode   string // 分流模式: "global", "bypass_cn", "none"
)

const defaultWorkers = "frosty-bar-5bc6.zhu718114245.workers.dev:443,round-water-bf69.zhu718114245.workers.dev:443,bold-violet-084e.zhu718114245.workers.dev:443"

// Respect explicit single-server and custom authentication settings.
func resolvePool(fs *flag.FlagSet, list string, warm int) (string, int) {
	single, explicitWarm := false, false
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "f", "token", "workers":
			single = true
		case "preconnect":
			explicitWarm = true
		}
	})
	if list == "" && !single {
		list = defaultWorkers
	}
	if list != "" && !explicitWarm {
		warm = 2
	}
	return list, warm
}

func init() {
	flag.StringVar(&workers, "workers", "", "多个可信 Worker 地址，逗号分隔，覆盖 -f")
	flag.StringVar(&serverAddr, "f", "frosty-bar-5bc6.zhu718114245.workers.dev:443", "服务端地址 (格式: x.x.workers.dev:443)")
	flag.StringVar(&token, "token", "jmrx", "身份验证令牌")
	flag.StringVar(&listenAddr, "l", "0.0.0.0:30000", "代理监听地址 (支持 SOCKS5 和 HTTP)")
	flag.StringVar(&serverIP, "ip", "saas.sin.fan", "指定服务端 IP(绕过 DNS 解析)")
	flag.StringVar(&dnsServer, "dns", "dns.alidns.com/dns-query", "ECH 查询 DoH 服务器")
	flag.StringVar(&echDomain, "ech", "cloudflare-ech.com", "ECH 查询域名")
	flag.StringVar(&routingMode, "routing", "bypass_cn", "分流模式: global(全局代理), bypass_cn(跳过中国大陆), none(不改变代理)")
	flag.StringVar(&iface, "interface", "", "指定 macOS 出站网卡，要求 global 和 IPv4 入口")
	flag.BoolVar(&noSystemProxy, "no-system-proxy", false, "仅启动本地监听，不修改系统代理")
	flag.IntVar(&wsRecvKiB, "ws-recv-kib", 0, "WebSocket TCP 接收缓冲区 KiB，0 保留系统默认，最大 4096")
	flag.IntVar(&preconnect, "preconnect", 0, "预建 WebSocket 数，多入口默认 2，单入口默认 0，最大 4")
	flag.IntVar(&maxConns, "max-conns", 1024, "并发连接上限，0 表示不限")
	flag.BoolVar(&noFallback, "no-worker-fallback", false, "禁用 Worker 的第三方备用转发，要求服务端确认")
	flag.BoolVar(&timings, "timings", false, "记录分阶段建连耗时")
}

func main() {
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	err := run(ctx)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context) (err error) {
	workers, preconnect := resolvePool(flag.CommandLine, workers, preconnect)
	if wsRecvKiB < 0 || wsRecvKiB > 4096 {
		return errors.New("ws-recv-kib 应为 0 到 4096")
	}
	if preconnect < 0 || preconnect > 4 {
		return errors.New("preconnect 应为 0 到 4")
	}
	if maxConns < 0 {
		return errors.New("max-conns 不能为负数")
	}
	if _, _, _, err = utils.ParseServerAddr(serverAddr); workers == "" && err != nil {
		return err
	}
	config := &worker.ProxyClientConfig{NoFallback: noFallback, WSReceiveBytes: wsRecvKiB << 10, Preconnect: preconnect, ServerAddr: serverAddr, ServerIP: serverIP, Token: token, MaxConnections: maxConns, Timings: timings}
	if err = config.ConfigureWorkers(workers); err != nil {
		return err
	}
	var dial utils.DialFunc
	if iface != "" {
		if routingMode != worker.Global || net.ParseIP(serverIP).To4() == nil {
			return errors.New("-interface 需要 -routing global 和 -ip 指定 IPv4 地址")
		}
		dial, err = utils.InterfaceDialer(iface)
		if err != nil {
			return err
		}
	}
	server := worker.NewProxyServer(listenAddr, config, worker.NewIPLoader(routingMode), worker.NewEchWithDialer(dnsServer, echDomain, dial))
	listener, err := server.Listen()
	if err != nil {
		return err
	}
	defer listener.Close()
	if ctx.Err() != nil {
		return nil
	}
	if _, dockerErr := os.Stat("/.dockerenv"); !noSystemProxy && dockerErr != nil && routingMode != worker.None {
		if err = utils.SaveProxyState(); err != nil {
			return err
		}
		defer func() { err = errors.Join(err, utils.RestoreProxyState()) }()
		if err = utils.SetSystemProxy(true, listenAddr, routingMode); err != nil {
			return err
		}
	}
	return server.Serve(ctx, listener)
}
