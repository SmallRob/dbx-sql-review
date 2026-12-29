// dbx-sql-review — 公共通用 SQL 评审插件 sidecar。
//
// 职责：
//  1. 对单段 SQL 做确定性规则评审（词法级，不建语法树）；
//  2. 对整个迁移目录做批量评审与文件级一致性校验；
//  3. 把规则清单与评审能力通过 MCP 暴露给 AI 客户端。
//
// 安全边界（对市场评审很重要，明确写死）：
//   - 不连接任何数据库，不发起任何网络请求；
//   - 用户 SQL 永不执行，只做静态词法分析；
//   - 唯一的磁盘写入是插件数据目录下的配置与审计日志（哈希链，append-only）。
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	dbxpluginsdk "github.com/t8y2/dbx/plugins/sdk/go/dbx-plugin-sdk"
)

var pluginVersion = "0.3.2"

const pluginID = "io.github.smallrob.sql-review"

type plugin struct {
	mu          sync.Mutex
	batches     *batchStore
	reviews     *reviewStore
	connections map[string]bool
}

func main() {
	server := dbxpluginsdk.NewServer(
		dbxpluginsdk.Metadata{ID: pluginID, Version: pluginVersion, Capabilities: []string{"connections"}},
		newPlugin(),
	)
	if err := server.Serve(); err != nil {
		fmt.Fprintf(os.Stderr, "sidecar 退出: %v\n", err)
		os.Exit(1)
	}
}

func newPlugin() *plugin {
	return &plugin{batches: newBatchStore(), reviews: newReviewStore(), connections: map[string]bool{}}
}

func (p *plugin) cfg() *Config { return loadConfig() }

// Handle 路由表。
//
// 方法清单（静态分析不连库、不执行 SQL；仅 ai/* 在用户触发时访问所配置的模型端点）：
//
//	ping                 健康检查
//	connection/test|connect|disconnect  评审工作区连接生命周期（供内置 AI 工具附加）
//	config/get|save      评审配置（规则开关/级别/阈值）
//	rules/get|save       规则清单与开关
//	review/sql           单段 SQL 评审
//	batch/begin|add|run|get|file|export   目录批量评审
//	audit/list|verify    评审记录（哈希链）
//	ai/config/get|save   内置 AI 解读的模型配置（Key 可选存插件数据目录或读环境变量）
//	ai/test|review       插件内直接调用 OpenAI 兼容模型做解读/优化
//	mcp/tools|call       暴露给 AI 的只读工具
func (p *plugin) Handle(
	_ dbxpluginsdk.RequestContext,
	method string,
	params json.RawMessage,
	emitter *dbxpluginsdk.Emitter,
) (any, *dbxpluginsdk.PluginError) {
	values := map[string]json.RawMessage{}
	if len(params) > 0 {
		_ = json.Unmarshal(params, &values)
	}
	str := func(k string) string {
		var s string
		if raw, ok := values[k]; ok {
			_ = json.Unmarshal(raw, &s)
		}
		return s
	}
	boolean := func(k string) bool {
		var b bool
		if raw, ok := values[k]; ok {
			_ = json.Unmarshal(raw, &b)
		}
		return b
	}

	switch method {
	case "ping", "dbx-sql-review/ping":
		connID := str("connectionId")
		active := false
		if connID != "" {
			p.mu.Lock()
			active = p.connections[connID]
			p.mu.Unlock()
		}
		return map[string]any{"ok": true, "version": pluginVersion,
			"rules": len(ruleCatalog), "practices": len(practiceCatalog),
			"connectionBound": connID != "", "connectionActive": active}, nil

	// ---- 连接生命周期：SQL Review 工作区没有数据库端点，仅作为内置 AI 工具的挂载连接。
	case "connection/test", "connection/connect":
		connID := requestConnectionID(values, str)
		if method == "connection/connect" {
			if connID == "" {
				return nil, dbxpluginsdk.NewError(-32602, "缺少连接 ID")
			}
			p.mu.Lock()
			p.connections[connID] = true
			p.mu.Unlock()
		}
		result := map[string]any{
			"success": true,
			"message": "SQL Review 工作区已就绪：连接保持打开并在 AI 助手中附加后，可使用 6 个只读评审工具。",
		}
		if connID != "" {
			result["connectionId"] = connID
		}
		return result, nil

	case "connection/disconnect":
		if connID := requestConnectionID(values, str); connID != "" {
			p.mu.Lock()
			delete(p.connections, connID)
			p.mu.Unlock()
		}
		return map[string]any{"success": true, "ok": true, "message": "SQL Review 工作区已断开"}, nil

	case "connection/action":
		return map[string]any{"success": true, "message": "SQL Review 工作区无需刷新"}, nil

	case "ai/config/get":
		return handleAIConfigGet(), nil

	case "ai/config/save":
		return handleAIConfigSave(values)

	case "ai/test":
		return handleAITest(values)

	case "ai/review":
		return handleAIReview(p, values)

	case "config/get":
		return p.cfg().publicConfig(), nil

	case "config/save":
		raw, ok := values["rules"]
		if !ok {
			return nil, dbxpluginsdk.NewError(-32602, "缺少 rules")
		}
		var rc RuleConfig
		if err := json.Unmarshal(raw, &rc); err != nil {
			return nil, dbxpluginsdk.NewError(-32602, "rules 格式错误")
		}
		cfg := p.cfg()
		cfg.Rules = normalizeRules(rc, cfg.Rules)
		if err := saveConfig(cfg); err != nil {
			return nil, dbxpluginsdk.NewError(-32000, "保存失败: "+err.Error())
		}
		return cfg.publicConfig(), nil

	case "rules/get":
		c := p.cfg()
		return map[string]any{"rules": Rules(c.Rules), "config": c.Rules,
			"thresholds": c.Rules.Thresholds, "schema": c.Schema,
			"schemaRules": schemaRulesMeta(c.Rules)}, nil

	case "rules/save":
		c := p.cfg()
		raw, ok := values["config"]
		if !ok {
			return nil, dbxpluginsdk.NewError(-32602, "缺少 config")
		}
		var rc RuleConfig
		if err := json.Unmarshal(raw, &rc); err != nil {
			return nil, dbxpluginsdk.NewError(-32602, "config 格式错误")
		}
		c.Rules = normalizeRules(rc, c.Rules)
		// schema 是架构评审子配置（开关 + 宽表阈值），可选传入。
		if rawSchema, ok := values["schema"]; ok {
			var sc SchemaConfig
			if err := json.Unmarshal(rawSchema, &sc); err != nil {
				return nil, dbxpluginsdk.NewError(-32602, "schema 格式错误")
			}
			if sc.WideTableCols <= 0 {
				sc.WideTableCols = defaultConfig().Schema.WideTableCols
			}
			c.Schema = sc
		}
		if err := saveConfig(c); err != nil {
			return nil, dbxpluginsdk.NewError(-32000, "保存失败: "+err.Error())
		}
		return map[string]any{"rules": Rules(c.Rules), "config": c.Rules, "schema": c.Schema}, nil

	case "review/sql":
		sqlText := str("sql")
		if strings.TrimSpace(sqlText) == "" {
			return nil, dbxpluginsdk.NewError(-32602, "SQL 为空")
		}
		cfg := p.cfg()
		file := str("file")
		if file == "" {
			file = "inline.sql"
		}
		dialect := resolveDialect(NormalizeDialect(str("dialect")), sqlText, file)
		opts := AnalyzeOptions{
			Migration: boolean("migration"),
			Dialect:   dialect,
			// 通用插件不假设「必须写 USE」——那是项目约定，不是通用质量问题。
			NoUseRequired: true,
			PlanArtifact:  str("planArtifact"),
			PlanFormat:    str("planFormat"),
		}
		res := AnalyzeSQL(sqlText, file, cfg.Rules, opts)
		res.withPractices()
		actor := str("actor")
		if actor == "" {
			actor = cfg.Actor
		}
		appendAudit("review", file, res.Level, res.Score, len(res.Findings), actor)
		note := "静态词法分析：未连接数据库，不执行被评审的 SQL。"
		review := p.reviews.put(sqlText, file, note, res, opts)
		return map[string]any{
			"reviewId":   review.ID,
			"result":     res,
			"reviewedAt": review.ReviewedAt.Format(time.RFC3339),
			"metrics":    res.Metrics,
			"note":       note,
		}, nil

	case "batch/begin":
		total := 0
		if raw, ok := values["total"]; ok {
			_ = json.Unmarshal(raw, &total)
		}
		sess := p.batches.create(total, str("dialect"))
		return map[string]any{"batchId": sess.ID}, nil

	case "batch/add":
		var files []batchInput
		if raw, ok := values["files"]; ok {
			if err := json.Unmarshal(raw, &files); err != nil {
				return nil, dbxpluginsdk.NewError(-32602, "files 格式错误")
			}
		}
		n, err := p.batches.addFiles(str("batchId"), files, p.cfg().Rules.Thresholds.MaxFilesPerBatch)
		if err != nil {
			return nil, dbxpluginsdk.NewError(-32602, err.Error())
		}
		return map[string]any{"received": n}, nil

	case "batch/run":
		report, err := p.runBatch(str("batchId"), emitter)
		if err != nil {
			return nil, dbxpluginsdk.NewError(-32000, err.Error())
		}
		return map[string]any{"report": report}, nil

	case "batch/get":
		sess := p.batches.get(str("batchId"))
		if sess == nil || sess.Report == nil {
			return nil, dbxpluginsdk.NewError(-32602, "批次不存在或尚未运行")
		}
		return map[string]any{"report": sess.Report, "running": sess.Running, "progress": sess.Progress}, nil

	case "batch/file":
		sess := p.batches.get(str("batchId"))
		if sess == nil || sess.Results == nil {
			return nil, dbxpluginsdk.NewError(-32602, "批次不存在或尚未运行")
		}
		want := str("path")
		for _, r := range sess.Results {
			if r.File == want {
				r.withPractices()
				return map[string]any{"result": r}, nil
			}
		}
		return nil, dbxpluginsdk.NewError(-32602, "文件不在本批次中："+want)

	case "batch/export":
		sess := p.batches.get(str("batchId"))
		if sess == nil || sess.Report == nil {
			return nil, dbxpluginsdk.NewError(-32602, "批次不存在或尚未运行")
		}
		return map[string]any{"markdown": exportMarkdown(sess.Report, sess.Results)}, nil

	case "batch/architecture":
		sess := p.batches.get(str("batchId"))
		if sess == nil || sess.Report == nil {
			return nil, dbxpluginsdk.NewError(-32602, "批次不存在或尚未运行")
		}
		return map[string]any{"architecture": sess.Report.Architecture}, nil

	case "batch/architecture/export":
		sess := p.batches.get(str("batchId"))
		if sess == nil || sess.Report == nil {
			return nil, dbxpluginsdk.NewError(-32602, "批次不存在或尚未运行")
		}
		return map[string]any{"markdown": exportArchitectureMarkdown(sess.Report)}, nil

	case "schema/review":
		// 直接对传入的多文件文本做架构评审（无需建 session）。
		var files []batchInput
		if raw, ok := values["files"]; ok && len(raw) > 0 {
			_ = json.Unmarshal(raw, &files)
		}
		if sqlText := str("sql"); strings.TrimSpace(sqlText) != "" {
			files = append(files, batchInput{Path: str("file"), Content: sqlText})
		}
		if len(files) == 0 {
			return nil, dbxpluginsdk.NewError(-32602, "files 或 sql 不能为空")
		}
		cfg := p.cfg()
		dialect := NormalizeDialect(str("dialect"))
		model := BuildSchemaModel(files, dialect)
		// 显式调用：不受批量链路的开关影响，但沿用宽表阈值等配置。
		sc := cfg.Schema
		sc.Enabled = true
		report := RunSchemaReview(model, cfg.Rules, sc)
		// 与 MCP sql_schema_review 一致落审计：同一份架构评审走哪条入口都留痕。
		actor := str("actor")
		if actor == "" {
			actor = cfg.Actor
		}
		subject := auditSubject(files)
		appendAudit("schema-review", subject, report.Grade, report.Score, len(report.Findings), actor)
		return map[string]any{"architecture": report, "dialect": string(model.Dialect),
			"note": "静态词法分析：未连接数据库，不执行被评审的 SQL。"}, nil

	case "audit/list":
		limit := 200
		if raw, ok := values["limit"]; ok {
			_ = json.Unmarshal(raw, &limit)
		}
		entries := readAudit()
		if limit > 0 && len(entries) > limit {
			entries = entries[len(entries)-limit:]
		}
		// 倒序，最新在前
		for i, j := 0, len(entries)-1; i < j; i, j = i+1, j-1 {
			entries[i], entries[j] = entries[j], entries[i]
		}
		okChain, brokenAt, total := verifyAudit()
		return map[string]any{"entries": entries, "chainOk": okChain, "brokenAt": brokenAt, "total": total}, nil

	case "audit/verify":
		okChain, brokenAt, total := verifyAudit()
		return map[string]any{"ok": okChain, "brokenAt": brokenAt, "total": total}, nil

	case "practices/list":
		// 最佳实践目录：按方言/分类过滤，供「最佳实践」标签页展示。
		var dialect Dialect
		if raw, ok := values["dialect"]; ok {
			_ = json.Unmarshal(raw, &dialect)
		}
		dialect = NormalizeDialect(string(dialect))
		if raw := str("dialect"); raw != "" && dialect == "" {
			dialect = NormalizeDialect(raw)
		}
		category := str("category")
		items := Practices(dialect, category)
		return map[string]any{
			"version": pluginVersion, "total": len(items), "practices": items,
			"categories": PracticeCategories(dialect),
			"dialects":   []string{"mysql", "postgres", "sqlserver", "sqlite"},
		}, nil

	case "practices/suggest":
		// 依据一段 SQL 的评审命中，推荐关联的最佳实践（不执行 SQL）。
		sqlText := str("sql")
		if strings.TrimSpace(sqlText) == "" {
			return nil, dbxpluginsdk.NewError(-32602, "SQL 为空")
		}
		cfg := p.cfg()
		file := str("file")
		if file == "" {
			file = "inline.sql"
		}
		dialect := resolveDialect(NormalizeDialect(str("dialect")), sqlText, file)
		res := AnalyzeSQL(sqlText, file, cfg.Rules, AnalyzeOptions{Dialect: dialect, NoUseRequired: true})
		return map[string]any{
			"dialect":   string(dialect),
			"practices": SuggestPractices(res.Findings, dialect),
			"ruleIds":   collectRuleIDs(res.Findings),
		}, nil

	case "mcp/tool", "mcp/tools":
		return handleMcpTool(params), nil

	case "mcp/call":
		return p.handleMcpCall(values)
	}
	return nil, dbxpluginsdk.MethodNotFound(method)
}

// requestConnectionID 从生命周期 payload 的 connection.id 或工作台请求的 connectionId 取连接标识。
func requestConnectionID(values map[string]json.RawMessage, str func(string) string) string {
	if id := str("connectionId"); id != "" {
		return id
	}
	if raw, ok := values["connection"]; ok {
		var conn struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(raw, &conn); err == nil {
			return conn.ID
		}
	}
	return ""
}

// optionalBool 读取「可能没传」的布尔参数。
// auditSubject 给审计记录一个可读的评审对象：单文件用文件名，多文件标注数量。
func auditSubject(files []batchInput) string {
	if len(files) == 0 {
		return "unknown"
	}
	if len(files) == 1 {
		return files[0].Path
	}
	return fmt.Sprintf("%s 等 %d 个文件", files[0].Path, len(files))
}

func optionalBool(values map[string]json.RawMessage, key string) (bool, bool) {
	raw, ok := values[key]
	if !ok {
		return false, false
	}
	var v bool
	if err := json.Unmarshal(raw, &v); err != nil {
		return false, false
	}
	return v, true
}

func normalizeRules(rc RuleConfig, fallback RuleConfig) RuleConfig {
	if rc.Severity == nil {
		rc.Severity = map[string]string{}
	}
	if rc.Thresholds.LargeTableRows <= 0 {
		rc.Thresholds.LargeTableRows = fallback.Thresholds.LargeTableRows
	}
	if rc.Thresholds.MaxStatements <= 0 {
		rc.Thresholds.MaxStatements = fallback.Thresholds.MaxStatements
	}
	if rc.Thresholds.DeepPageOffset <= 0 {
		rc.Thresholds.DeepPageOffset = fallback.Thresholds.DeepPageOffset
	}
	if rc.Thresholds.InListSize <= 0 {
		rc.Thresholds.InListSize = fallback.Thresholds.InListSize
	}
	if rc.Thresholds.PlanScanRows <= 0 {
		rc.Thresholds.PlanScanRows = fallback.Thresholds.PlanScanRows
	}
	if rc.Thresholds.PlanCostPct <= 0 {
		rc.Thresholds.PlanCostPct = fallback.Thresholds.PlanCostPct
	}
	if rc.Thresholds.RowSkewRatio <= 0 {
		rc.Thresholds.RowSkewRatio = fallback.Thresholds.RowSkewRatio
	}
	if rc.Thresholds.JoinTables <= 0 {
		rc.Thresholds.JoinTables = fallback.Thresholds.JoinTables
	}
	if rc.Disabled == nil {
		// nil 表示「没传这个字段」，保留既有配置；不能置空数组，
		// 否则会把房规类规则（默认关闭）全部打开。
		rc.Disabled = fallback.Disabled
	}
	if rc.Disabled == nil {
		rc.Disabled = defaultDisabled()
	}
	return rc
}
