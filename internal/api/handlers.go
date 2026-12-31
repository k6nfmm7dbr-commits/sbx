package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/k6nfmm7dbr-commits/sbx/internal/config"
	"github.com/k6nfmm7dbr-commits/sbx/internal/geo"
	"github.com/k6nfmm7dbr-commits/sbx/internal/nodes"
	"github.com/k6nfmm7dbr-commits/sbx/internal/traffic"
)

// qsGet 模拟 Python parse_qs 的行为：空值参数视为未提供。
func qsGet(r *http.Request, key string) string {
	vals := r.URL.Query()[key]
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func validDailyScope(scope string) bool {
	if scope == "" {
		return true
	}
	if !strings.HasPrefix(scope, "node:") {
		return false
	}
	rawID := strings.TrimPrefix(scope, "node:")
	if len(rawID) == 0 || len(rawID) > 18 {
		return false
	}
	for i := 0; i < len(rawID); i++ {
		if rawID[i] < '0' || rawID[i] > '9' {
			return false
		}
	}
	id, err := strconv.ParseUint(rawID, 10, 64)
	return err == nil && id > 0
}

// handleAPI 处理 /api/* 路由（统一鉴权）。
func (s *Server) handleAPI(w http.ResponseWriter, r *http.Request, route string) {
	if route == "/api/telegram/status" {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			s.sendJSON(w, r, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		id, ok := s.telegramAuthorized(r)
		if !ok {
			s.sendJSON(w, r, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		ready, _, collectorOK, lastOK := s.readiness()
		resp := map[string]any{"telegram_user_id": id, "ready": ready, "collector_ok": collectorOK}
		if lastOK > 0 {
			resp["sample_age_s"] = time.Now().Unix() - lastOK
		}
		// Explicitly project statistics, never serve generic administration payloads.
		if s.db != nil && s.db.DB != nil && r.URL.Query().Get("stats") == "1" {
			sum, err := traffic.BuildSummary(s.cfg, s.db.DB, s.src)
			if err != nil {
				s.sendJSON(w, r, 503, map[string]string{"error": "统计暂不可用"})
				return
			}
			s.attachPolicyToSummary(sum)
			ns := make([]map[string]any, 0, len(sum.Nodes))
			for _, n := range sum.Nodes {
				ns = append(ns, map[string]any{"name": n.Name, "paused": n.Paused})
			}
			resp["nodes"] = ns
			resp["today_total"] = sum.Today.Rx + sum.Today.Tx
			resp["all_total"] = sum.Total.Rx + sum.Total.Tx
			resp["rate"] = sum.RateTotal.Rx + sum.RateTotal.Tx
			resp["up"] = sum.RateTotal.Rx
			resp["down"] = sum.RateTotal.Tx
			resp["tcp"] = sum.ConnsTotal
			resp["udp"] = sum.ConnsUDPTotal
			if rows, err := traffic.QDaily(s.db.DB, 7, ""); err == nil {
				resp["days"] = rows
			}
		}
		s.sendJSON(w, r, http.StatusOK, resp)
		return
	}
	if !s.authorized(r) {
		s.sendJSON(w, r, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	// Origin/Referer 校验只保护已鉴权 API 的状态变更方法；GET/HEAD 轮询、SSE 不受影响。
	// 默认按 host:port 严格比较；反代改写 Host 的部署需显式配置 trusted_origin。
	if isUnsafeMethod(r.Method) && !s.originAllowed(r) {
		auditEvent(r, "cross_site_request_blocked", "rejected", originAuditFields(r)...)
		rid := requestID(r)
		s.sendJSON(w, r, http.StatusForbidden, map[string]any{
			"error": originErrorText, "error_code": codeCrossSiteBlocked, "request_id": rid,
		})
		return
	}

	// Sensitive tooling never accepts an empty panel credential, even in
	// explicitly enabled anonymous mode. Run after Origin and auth checks.
	if panelTool(route) {
		if s.token() == "" {
			s.sendJSON(w, r, 403, map[string]string{"error": "请先设置面板令牌"})
			return
		}
		switch {
		case toolPath(route, "/api/ip-records"):
			s.handleIPRecord(w, r)
		case toolPath(route, "/api/backups"):
			s.handleBackup(w, r)
		case route == "/api/bulk":
			s.handleBulk(w, r)
		}
		return
	}
	if route == "/api/telegram/config" {
		if r.Method == http.MethodGet {
			v, err := config.TelegramSettingsView()
			if err != nil {
				s.sendJSON(w, r, 500, map[string]string{"error": err.Error()})
				return
			}
			s.sendJSON(w, r, 200, v)
			return
		}
		if r.Method != http.MethodPut {
			s.sendJSON(w, r, 405, map[string]string{"error": "method not allowed"})
			return
		}
		var in struct {
			Token      string  `json:"token"`
			AllowedIDs []int64 `json:"allowed_ids"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil {
			s.sendJSON(w, r, 400, map[string]string{"error": "invalid json"})
			return
		}
		configured, err := s.saveTelegram(in.Token, in.AllowedIDs)
		if err != nil {
			s.sendJSON(w, r, 400, map[string]string{"error": "Telegram 配置保存失败"})
			return
		}
		s.sendJSON(w, r, 200, map[string]any{"ok": true, "token_configured": configured})
		return
	}
	if route == "/api/telegram/test" {
		if r.Method != http.MethodPost {
			s.sendJSON(w, r, 405, map[string]string{"error": "method not allowed"})
			return
		}
		token := s.telegramConfig().token
		if token == "" {
			s.sendJSON(w, r, 400, map[string]string{"error": "Token 未配置"})
			return
		}
		if !checkTelegram(r.Context(), token) {
			s.sendJSON(w, r, 502, map[string]string{"error": "Telegram Token 无效或连接失败"})
			return
		}
		s.sendJSON(w, r, 200, map[string]bool{"ok": true})
		return
	}
	// Port forwarding is handled before legacy node routes for all CRUD methods.
	if route == "/api/port-forwards" || strings.HasPrefix(route, "/api/port-forwards/") {
		s.handleForward(w, r)
		return
	}

	switch route {
	case "/api/logout":
		if r.Method != http.MethodPost {
			s.sendJSON(w, r, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		s.handleLogout(w, r)

	case "/api/summary":
		s.serveCachedJSON(w, r, codeSummaryFailed, s.cacheKey("summary"), func() (any, error) {
			sum, err := traffic.BuildSummary(s.cfg, s.db.DB, s.src)
			if err != nil {
				return nil, err
			}
			s.attachPolicyToSummary(sum)
			return sum, nil
		})

	case "/api/live":
		s.serveCachedJSON(w, r, codeLiveFailed, s.cacheKey("live"), func() (any, error) {
			live, err := traffic.BuildLive(s.cfg, s.db.DB, s.src)
			if err != nil {
				return nil, err
			}
			s.attachPolicyToLive(live)
			return live, nil
		})

	case "/api/events":
		s.handleEvents(w, r)

	case "/api/rule-data":
		s.handleRuleData(w, r)

	case "/api/access-options":
		s.handleAccessOptions(w, r)

	case "/api/rulesets":
		// 规则集清单：供节点编辑页渲染「只允许访问」多选。
		s.handleRuleSets(w, r)

	case "/api/provinces":
		// 省份清单：供节点编辑页渲染「限制来源省份」多选。
		// 只是静态名单（34 个省级行政区），不含任何 GeoIP 数据本身。
		s.sendJSON(w, r, http.StatusOK, map[string]any{"provinces": geo.Names()})

	case "/api/node-domains":
		// 某节点访问过的域名及各自的流量（按流量倒序）。
		s.handleNodeDomains(w, r)

	case "/api/daily":
		daysRaw := qsGet(r, "days")
		days := 30
		if daysRaw != "" {
			n, err := strconv.Atoi(daysRaw)
			if err != nil {
				// 用户参数错误是 400，不是 500（内部错误）。
				s.sendJSON(w, r, http.StatusBadRequest,
					map[string]string{"error": "invalid literal for int(): " + strconv.Quote(daysRaw)})
				return
			}
			days = min(n, 366) // Normalize before constructing the cache key; zero keeps the all-history contract.
		}
		before, limit, err := historyBounds(r.URL.RawQuery)
		if err != nil || (limit != 0 && daysRaw != "") {
			s.sendJSON(w, r, http.StatusBadRequest, map[string]string{"error": "before 需为 YYYY-MM-DD，limit 需在 1–366 且不能与 days 同用"})
			return
		}
		if limit != 0 {
			days = limit
		}
		if days < 0 {
			s.sendJSON(w, r, http.StatusBadRequest, map[string]string{"error": "days must be non-negative"})
			return
		}
		scope := qsGet(r, "scope")
		if !validDailyScope(scope) {
			s.sendJSON(w, r, http.StatusBadRequest, map[string]any{
				"error":      "scope must be empty or node:<positive integer>",
				"error_code": codeInvalidScope, "request_id": requestID(r),
			})
			return
		}
		s.serveCachedJSON(w, r, codeDailyFailed,
			s.cacheKey("daily", strconv.Itoa(days), scope, before), func() (any, error) {
				rows, err := traffic.QDailyBefore(s.db.DB, days, scope, before)
				if err != nil {
					return nil, err
				}
				if rows == nil {
					rows = []traffic.DailyRow{}
				}
				return map[string]any{"days": rows}, nil
			})

	case "/api/nodes":
		if r.Method == http.MethodPost {
			s.createNode(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			s.sendJSON(w, r, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		// 节点管理列表必须在重复端口的历史坏数据下仍可打开，否则用户既看不到
		// 冲突节点也无法用 UI 修复。这里只放宽端口唯一性；文件结构、id、端口范围、
		// type 仍严格校验。策略 enforcement 与所有最终候选继续使用严格唯一端口校验。
		list, err := nodes.LoadPanelNodesRepair(s.cfg.NodesFile)
		if err != nil {
			s.failUnavailable(w, r, codeNodesFileUnavailable, "", "节点配置文件不可用", err)
			return
		}
		public := nodes.PublicNodes(list)
		conflicts := nodes.PortConflicts(list)
		for i := range public {
			public[i].PortConflictWith = conflicts[public[i].ID]
		}
		if s.policy != nil {
			states, _ := s.policy.StateView()
			for i := range public {
				if st, ok := states.Lookup(strconv.FormatInt(public[i].ID, 10)); ok {
					public[i].Paused = st.Paused
					public[i].IPLimitOn = st.IPLimitOn
					public[i].IPLimitMax = st.IPLimitMax
					public[i].RateLimitOn = st.RateLimitOn
					public[i].RateLimitMbps = st.RateLimitMbps
				}
			}
		}
		s.sendJSON(w, r, http.StatusOK, map[string]any{"nodes": public})

	case "/api/export":
		s.handleExport(w, r)

	default:
		if handled := s.tryNodeAdminRoute(w, r, route); handled {
			return
		}
		// 策略子路由：/api/nodes/<id>/{policy|active-ips|ip-state}
		if handled := s.tryPolicyRoute(w, r, route); handled {
			return
		}
		s.sendJSON(w, r, http.StatusNotFound, map[string]string{"error": "not found"})
	}
}

// attachPolicyToSummary 把策略状态合并进 summary 的节点列表（供前端卡片展示）。
func (s *Server) attachPolicyToSummary(sum *traffic.Summary) {
	if s.policy == nil {
		return
	}
	// enforcement 错误（如 nft 应用失败）必须透出给面板，
	// 策略 API 校验 nodes.json 不可用时必须正确报告文件问题，而非误报节点不存在。
	sum.PolicyError = s.policy.LastError()
	states, _ := s.policy.StateView()
	for i := range sum.Nodes {
		id := strconv.FormatInt(toI64(sum.Nodes[i].ID), 10)
		st, ok := states.Lookup(id)
		if !ok {
			continue
		}
		sum.Nodes[i].Paused = st.Paused
		sum.Nodes[i].IPLimitOn = st.IPLimitOn
		sum.Nodes[i].IPLimitMax = st.IPLimitMax
		sum.Nodes[i].ActiveIPs = st.ActiveIPs
		if st.IPLimitOn {
			sum.Nodes[i].IPLimitState = st.IPLimitState
		}
		sum.Nodes[i].RateLimitOn = st.RateLimitOn
		if st.RateLimitOn {
			sum.Nodes[i].RateLimitMbps = st.RateLimitMbps
		}
	}
}

// toI64 accepts in-memory integers and legacy JSON IDs. Invalid values use the non-node sentinel 0.
func toI64(v any) int64 {
	switch t := v.(type) {
	case int64:
		return t
	case int:
		return int64(t)
	case float64:
		if t != float64(int64(t)) {
			return 0
		}
		return int64(t)
	case json.Number:
		n, _ := t.Int64()
		return n
	case string:
		n, _ := strconv.ParseInt(t, 10, 64)
		return n
	default:
		return 0
	}
}

// attachPolicyToLive 把策略状态（在线 IP 数 + IP 限制）合并进 live 的节点列表。
// 连接数始终由 traffic.Collector 的 socket 统计结果提供；不能在这里用策略模块
// 的按 IP 聚合结果覆盖，否则同一 NAT IP 下的多条 TCP 会被错误压成 1。
func (s *Server) attachPolicyToLive(live *traffic.Live) {
	if s.policy == nil {
		return
	}
	states, _ := s.policy.StateView()
	for i := range live.Nodes {
		id := strconv.FormatInt(toI64(live.Nodes[i].ID), 10)
		if st, ok := states.Lookup(id); ok {
			live.Nodes[i].Paused = st.Paused
			live.Nodes[i].ActiveIPs = st.ActiveIPs
			live.Nodes[i].IPLimitOn = st.IPLimitOn
			live.Nodes[i].IPLimitMax = st.IPLimitMax
		}
	}
}
func (s *Server) tryPolicyRoute(w http.ResponseWriter, r *http.Request, route string) bool {
	prefix := "/api/nodes/"
	if !strings.HasPrefix(route, prefix) {
		return false
	}
	rest := route[len(prefix):]
	// rest 形如 "<id>/policy"、"<id>/active-ips" 或 "<id>/ip-state"
	slash := strings.IndexByte(rest, '/')
	if slash < 0 {
		return false
	}
	idStr := rest[:slash]
	sub := rest[slash+1:]
	if sub != "policy" && sub != "active-ips" && sub != "ip-state" {
		return false
	}
	s.handlePolicyAPI(w, r, idStr, sub)
	return true
}
func (s *Server) handleExport(w http.ResponseWriter, r *http.Request) {
	auditResult := "failure"
	defer func() { auditEvent(r, "csv_export", auditResult) }()
	// Use a separate WAL reader: concurrent updates cannot move rows between pages,
	// and a slow client never occupies the collector's only connection indefinitely.
	var tx *sql.Tx
	if r.Method != http.MethodHead {
		ctx, cancel := context.WithTimeout(r.Context(), 55*time.Second)
		defer cancel()
		reader := s.db.MaintenanceDB()
		defer reader.Close()
		var err error
		tx, err = reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			s.failInternal(w, r, codeExportFailed, err)
			return
		}
		defer tx.Rollback()
	}

	w.Header().Set("Content-Disposition", "attachment; filename=sbx-traffic.csv")
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	// 流式响应也复用普通响应的统一安全头（含 SecureCookie 模式的 HSTS）。
	s.securityHeaders(w.Header())
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		auditResult = "success"
		return
	}

	var buf [512]byte
	line := buf[:0]
	writeLine := func(b []byte) bool {
		if _, err := w.Write(b); err != nil {
			return false // 客户端断开等：停止导出，错误随连接终止呈现
		}
		return true
	}
	line = append(line[:0], "day,scope,rx_bytes,tx_bytes,rx_pkts,tx_pkts\n"...)
	if !writeLine(line) {
		return
	}

	const batchSize = 1000
	var lastDay, lastScope string
	batch := make([]exportRow, 0, batchSize)
	exported := 0
	exportBatch := func() (int, bool) {
		batch = batch[:0]
		rows, err := tx.QueryContext(r.Context(),
			"SELECT day,scope,rx,tx,rx_pkts,tx_pkts FROM daily WHERE (day,scope)>(?,?) ORDER BY day,scope LIMIT ?",
			lastDay, lastScope, batchSize)
		if err != nil {
			slog.Warn("CSV 导出查询中断", "error_code", codeExportFailed, "rows_exported", exported, "err", err)
			return 0, false
		}
		defer rows.Close()
		n := 0
		for rows.Next() {
			var e exportRow
			if err := rows.Scan(&e.day, &e.scope, &e.rx, &e.tx, &e.rxPkts, &e.txPkts); err != nil {
				// 响应头已发出，无法改写状态码：截断输出即"导出不完整"，
				// CSV 语义上比 500 更诚实（客户端拿到的就是残缺文件）。
				slog.Warn("CSV 导出扫描中断", "error_code", codeExportFailed, "err", err)
				return 0, false
			}
			batch = append(batch, e)
			n++
		}
		if err := rows.Err(); err != nil {
			// QueryContext 会在请求断开时取消；客户端断开导致的取消无需再记成服务错误。
			if r.Context().Err() == nil {
				slog.Warn("CSV 导出查询中断", "error_code", codeExportFailed, "err", err)
			}
			return 0, false
		}
		for _, e := range batch {
			lastDay, lastScope = e.day, e.scope
			line = line[:0]
			line = appendCSVField(line, e.day)
			line = append(line, ',')
			line = appendCSVField(line, e.scope)
			line = append(line, ',')
			line = strconv.AppendInt(line, e.rx, 10)
			line = append(line, ',')
			line = strconv.AppendInt(line, e.tx, 10)
			line = append(line, ',')
			line = strconv.AppendInt(line, e.rxPkts, 10)
			line = append(line, ',')
			line = strconv.AppendInt(line, e.txPkts, 10)
			line = append(line, '\n')
			if !writeLine(line) {
				return 0, false
			}
		}
		return n, true
	}
	for {
		n, ok := exportBatch()
		exported += n
		if !ok {
			return
		}
		if n < batchSize { // 最后一批：不足即到表尾
			break
		}
	}
	auditResult = "success"
}

type exportRow struct {
	day, scope string
	rx, tx     int64
	rxPkts     int64
	txPkts     int64
}
