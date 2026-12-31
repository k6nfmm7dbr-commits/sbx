// Package service 编排 sbx-core 的运行态：serve 守护进程与管理子命令，
// 对齐旧 `python3 panel.py <cmd>` 的全部行为。
package service

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/k6nfmm7dbr-commits/sbx/internal/api"
	"github.com/k6nfmm7dbr-commits/sbx/internal/config"
	"github.com/k6nfmm7dbr-commits/sbx/internal/database"
	"github.com/k6nfmm7dbr-commits/sbx/internal/firewall"
	"github.com/k6nfmm7dbr-commits/sbx/internal/forward"
	"github.com/k6nfmm7dbr-commits/sbx/internal/notify"
	"github.com/k6nfmm7dbr-commits/sbx/internal/policy"
	"github.com/k6nfmm7dbr-commits/sbx/internal/telegram"
	"github.com/k6nfmm7dbr-commits/sbx/internal/traffic"
)

// Serve 启动采集器与面板 HTTP 服务，阻塞直至 SIGINT/SIGTERM。
// 退出顺序：排空 HTTP → 停止采集器（等待在途事务提交） → 关闭数据库。
//
// v3.0.3 fail-closed：panel.json 存在但损坏时拒绝启动（绝不带默认值上线）；
// 「面板对外可达 + 空 token」直接拒绝启动（原为仅告警后继续，存在
// 无认证公网暴露风险）。
//
// 对外可达的判定见 panelExposed：除了非 loopback 监听，secure_cookie 与
// trusted_origin 也是明确信号——后端 listen=127.0.0.1 但实际挂在反向代理后面
// 时，旧检查会误判为「仅本机」而放行空 token，导致全部管理 API 无鉴权
// （安全测试 F1）。这类配置漂移必须 fail-closed。
//
// v3.0.9 nftables-only：nft 不可用只告警不拒绝启动——面板与节点管理仍应可用
// （用户需要能登录面板排查、改配置），但流量统计与策略 enforcement 会失败并
// 在 policy_error / 采集错误里如实呈现。真正的硬失败在 apply 路径（见 Apply）。
func Serve() int {
	cfg, err := config.LoadStrict()
	if err != nil {
		slog.Error(err.Error())
		return 1
	}

	if rejectEmptyToken(cfg) {
		slog.Error("拒绝启动: 面板对外可达(非本机监听, 或已配置 secure_cookie/trusted_origin " +
			"表明前置了反向代理)且未设置 token, 无认证暴露已被禁止。" +
			"请先执行 sbx-core config-ensure-token 设置访问令牌; " +
			"如确需空令牌(例如由外部系统负责认证的封闭环境), 显式设置 SBX_ALLOW_EMPTY_TOKEN=1")
		return 1
	}
	if cfg.Token == "" {
		slog.Warn("警告: 未设置 token, 面板将完全开放(无鉴权); 请确认访问确实受限")
	}
	if cfg.Token != "" && listenIsPublic(cfg.Listen) && !cfg.SecureCookie {
		slog.Warn("面板正以明文 HTTP 对非本机地址提供服务，Cookie 将以明文传输；请置于 HTTPS 反代之后并设置 secure_cookie")
	}

	db, err := database.Open(cfg.DB)
	if err != nil {
		slog.Error("数据库打开失败", "err", err)
		return 1
	}
	defer db.Close()

	// 「节点访问域名」统计依赖 sing-box 的连接表，需要配置里存在管理接口。
	// 配置平时只在节点增删改时重建，所以升级后若从没动过节点就会一直缺失——
	// 这里补一次（只在确实缺失时执行，失败降级不影响启动）。

	// 流量日报（可选）：未配置 notify 时 NewManager 返回 nil，不启动任何 goroutine，
	// 行为与改动前完全一致。构造失败即拒绝启动——推送配错却静默失效，
	// 会让人误以为日报还在。
	notifier, nerr := notify.NewManager(cfg, db)
	if nerr != nil {
		slog.Error("推送配置无效, 拒绝启动", "err", nerr)
		return 1
	}
	collector := traffic.NewCollector(cfg, db)

	// nftables 是硬依赖：不可用时明确告警（不拒绝启动，见函数注释），
	// 让用户从日志一眼看到原因，而不是只看到「采集异常」。
	if !firewall.NftAvailable(context.Background()) {
		slog.Error("nftables 不可用（nft 命令缺失或无权限/内核不支持）: " +
			"流量统计、节点暂停、IP 限制与限速将无法工作。SBX 只支持 nftables，不提供其它后端降级。" +
			"请安装 nftables 后执行 sbx --apply-firewall")
	}

	// 策略服务（节点暂停 / IP Limit / Rate Limit）：与采集器并行运行，复用同一 SQLite。
	//
	// 脚本路径必须与计数规则 cfg.NftConf 分离：策略表单独用于暂停、IP 限制与限速，
	// 不得覆盖 /etc/sbx/nft.conf 中的 sbx_traffic 计数表定义。
	policySvc := policy.New(db.DB, config.AppDir(), policy.DefaultPolicyConf(config.AppDir()))
	// 节点文件路径必须与 panel.json 的 nodes_file 一致，否则自定义路径下
	// 策略层会读回默认 appDir/nodes.json，与面板读的不是同一个文件。
	policySvc.SetNodesFile(cfg.NodesFile)
	ensureClashAPIOnStartup(context.Background(), policySvc, cfg.NodesFile)

	addr := net.JoinHostPort(cfg.Listen, fmt.Sprint(cfg.Port))

	apiServer, hs := api.New(cfg, db, collector, policySvc)
	forwardStore, ferr := forward.New(db.DB, forward.NftApplyFunc(func(ctx context.Context, script string) error {
		cmd := exec.CommandContext(ctx, "nft", "-f", "-")
		cmd.Stdin = bytes.NewBufferString(script)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("nft apply: %w: %s", err, strings.TrimSpace(string(out)))
		}
		return nil
	}))
	if ferr != nil {
		slog.Error("转发规则数据库初始化失败", "err", ferr)
		return 1
	}
	if err := forwardStore.ConfigureMeter(traffic.Location(cfg.TZ)); err != nil {
		slog.Error("转发计量初始化失败", "err", err)
		return 1
	}
	apiServer.SetForwardStore(forwardStore)
	apiServer.SetNodeMutationHooks(restartSingBoxForNodeMutation, func(context.Context) error {
		if Apply() != 0 {
			return fmt.Errorf("计数规则重建失败")
		}
		return nil
	})

	ln, lerr := net.Listen("tcp", addr)
	if lerr != nil {
		slog.Error("无法监听 " + addr + " — " + lerr.Error())
		slog.Error("端口可能已被占用，请在面板设置中更换端口，或先停止旧进程")
		return 1
	}

	defer ln.Close()
	forwardStore.Guard = forward.SystemGuard(cfg.Port, cfg.NodesFile)
	if err := forwardStore.Restore(context.Background()); err != nil {
		slog.Error("转发规则恢复失败", "err", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	var tools sync.WaitGroup
	if cfg.Token != "" {
		tools.Go(func() { apiServer.RunIPRecords(ctx) })
		tools.Go(func() { apiServer.RunBackups(ctx) })
	}
	dnsDone := make(chan struct{})
	go func() { defer close(dnsDone); forwardStore.RunDNS(ctx) }()
	meterDone := make(chan struct{})
	go func() { defer close(meterDone); forwardStore.RunMeter(ctx) }()

	collCtx, collCancel := context.WithCancel(context.Background())
	defer collCancel()
	go collector.Run(collCtx)

	polCtx, polCancel := context.WithCancel(context.Background())
	defer polCancel()
	go policySvc.Run(polCtx)

	var notifierDone <-chan struct{}
	// 默认 no-op：任何提前 return 的路径都不会泄漏 context（无推送时也成立）。
	notifyCancel := func() {}
	if notifier != nil {
		nctx, cancel := context.WithCancel(context.Background())
		notifyCancel = cancel
		go notifier.Run(nctx)
		notifierDone = notifier.Done()
	}

	// Telegram 机器人仅在配置 bot_token 时启动；只读查询。
	var botMu sync.Mutex
	var botCancel context.CancelFunc
	var bot *telegram.Bot
	reload := func(token string, ids map[int64]struct{}) {
		botMu.Lock()
		defer botMu.Unlock()
		if botCancel != nil {
			botCancel()
			bot.Wait()
			botCancel = nil
		}
		if ctx.Err() != nil || len(ids) == 0 {
			return
		}
		bot = telegram.New(telegram.Config{Token: token, AllowedIDs: ids}, telegramProvider{forward: forwardStore, cfg: cfg, db: db.DB, src: collector})
		if bot != nil {
			var botCtx context.Context
			botCtx, botCancel = context.WithCancel(ctx)
			bot.Start(botCtx)
		}
	}
	apiServer.SetTelegramReload(reload)
	reload(cfg.TelegramBotToken, cfg.TelegramAllowedIDs)
	defer notifyCancel()

	slog.Info("面板已启动 http://" + addr + "  后端=" + collector.BackendName() +
		"  采集间隔=" + fmt.Sprint(cfg.Interval) + "s")

	serveErr := make(chan error, 1)
	go func() { serveErr <- hs.Serve(ln) }()

	// exitCode：HTTP 异常退出时进程仍以 1 退出，但**必须**走完下面的统一
	// 收尾——此前该分支直接 return 1，defer 只 cancel 不等待，db.Close()
	// 可能正好切在 collector/policy 的事务中间，留下半写的库。
	exitCode := 0
	select {
	case <-ctx.Done():
	case err := <-serveErr:
		if err != nil && err != http.ErrServerClosed {
			slog.Error("HTTP 服务异常退出", "err", err)
			exitCode = 1
		}
	}

	// Stop accepting mutations before shutting down the collectors.
	stop()
	hsCtx, hsCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer hsCancel()
	if err := hs.Shutdown(hsCtx); err != nil {
		slog.Warn("HTTP 关闭超时", "err", err)
		_ = hs.Close()
		exitCode = 1
	}
	reload("", nil)
	tools.Wait()
	<-dnsDone
	<-meterDone
	if notifierDone != nil {
		notifyCancel()
		select {
		case <-notifierDone:
		case <-time.After(10 * time.Second):
			slog.Warn("等待推送管理器退出超时，继续收尾")
		}
	}
	polCancel()
	collCancel()
	select {
	case <-collector.Done():
	case <-time.After(15 * time.Second):
		slog.Warn("等待采集器退出超时，继续收尾")
	}
	if done := policySvc.Done(); done != nil {
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			slog.Warn("等待策略服务退出超时，继续收尾")
		}
	}
	return exitCode
}

// listenIsPublic 判断监听地址是否面向非本机（fail-closed 口径）：
//   - 127.x.x.x / ::1 / localhost → 非公网（false）；
//   - 0.0.0.0 / :: / 公网 IP / 空串 / 其它不可解析主机名 → 按公网处理（true）。
//
// 空 token 时只有确认回环的监听才被允许；无法证明是回环的一律拒绝，
// 避免“看起来像主机名实际暴露公网”的边角案例。
func listenIsPublic(listen string) bool {
	l := strings.ToLower(strings.TrimSpace(listen))
	switch l {
	case "":
		return true // 未配置等价于全接口监听
	case "localhost", "::1":
		return false
	}
	if ip := net.ParseIP(l); ip != nil {
		return !ip.IsLoopback()
	}
	return true
}

// panelExposed 判断面板是否「对外可达」，用于空 token 的 fail-closed 检查。
// 除了非回环监听，secure_cookie / trusted_origin 也是「前面挂了反向代理、
// 浏览器从公网访问」的明确信号：此时后端 listen=127.0.0.1 **不代表**只有
// 本机能访问，旧检查只看监听地址恰好漏掉了这种最常见的部署形态。
func panelExposed(cfg *config.Config) bool {
	return listenIsPublic(cfg.Listen) || cfg.SecureCookie || cfg.TrustedOrigin != ""
}

// allowEmptyToken 是显式逃生开关：仅限完全封闭、由外部系统负责认证的特殊环境
// （或本地调试）。默认关闭；设置后面板将完全无鉴权，普通部署不应使用。
func allowEmptyToken() bool {
	return os.Getenv("SBX_ALLOW_EMPTY_TOKEN") == "1"
}

// rejectEmptyToken 是空 token 时的启动闸门：面板对外可达且未显式逃生就必须
// 拒绝启动。抽成纯函数便于在不启动监听 / 数据库的前提下回归验证。
func rejectEmptyToken(cfg *config.Config) bool {
	return cfg.Token == "" && panelExposed(cfg) && !allowEmptyToken()
}

// restartSingBoxForNodeMutation reloads the changed inbounds via the installed service
// manager and verifies that sing-box remains active. Node management API callers use
// this after atomically committing candidate config/nodes files.
func restartSingBoxForNodeMutation(ctx context.Context) error {
	// Isolated E2E/installer sandboxes have no init manager; production systemd/OpenRC
	// units do not set this variable, so real panel mutations always reload the service.
	if os.Getenv("SBX_NO_SERVICE") != "" {
		return nil
	}
	if _, err := os.Stat("/run/systemd/system"); err == nil {
		rc, _, stderr := firewall.RunCmd(ctx, "systemctl", "restart", "sing-box")
		if rc != 0 {
			return fmt.Errorf("systemctl restart sing-box failed: %s", strings.TrimSpace(stderr))
		}
		rc, _, stderr = firewall.RunCmd(ctx, "systemctl", "is-active", "--quiet", "sing-box")
		if rc != 0 {
			return fmt.Errorf("sing-box service is not active after restart: %s", strings.TrimSpace(stderr))
		}
		return nil
	}
	if firewall.Which("rc-service") {
		rc, _, stderr := firewall.RunCmd(ctx, "rc-service", "sing-box", "restart")
		if rc != 0 {
			return fmt.Errorf("rc-service restart sing-box failed: %s", strings.TrimSpace(stderr))
		}
		rc, _, stderr = firewall.RunCmd(ctx, "rc-service", "sing-box", "status")
		if rc != 0 {
			return fmt.Errorf("sing-box service is not active after restart: %s", strings.TrimSpace(stderr))
		}
		return nil
	}
	return fmt.Errorf("no supported service manager found for sing-box restart")
}
