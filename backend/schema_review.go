package main

import (
	"fmt"
	"math"
	"sort"
	"strings"
)

// 架构评审规则引擎（ARCH001–ARCH032）。
//
// 与 SQL0xx 文件级规则完全隔离：架构分是独立评分（设计 §5），
// 不计入既有六维质量分，保证历史报告等级不漂移。
// 全程静态分析：不连库、不执行 SQL、不发网络请求。

// SchemaRuleMeta 是一条架构规则的静态定义。
type SchemaRuleMeta struct {
	ID              string
	Title           string
	Category        string
	DefaultSeverity string
	Advice          string
	PracticeIDs     []string
}

// schemaRuleCatalog 与设计 §3 的规则目录一一对应。
var schemaRuleCatalog = []SchemaRuleMeta{
	// ---- 表设计（T）
	{"ARCH001", "表缺少主键", "schema", "high", "补自增主键或业务唯一键。", []string{"BP-MY-001", "BP-LT-001"}},
	{"ARCH002", "主键非整型/非递增", "schema", "medium", "主键优先使用有序整型（BIGINT/IDENTITY/rowid），避免随机 UUID 主键放大索引分裂。", []string{"BP-MY-001", "BP-PG-004", "BP-MS-001"}},
	{"ARCH003", "跨表主键类型不一致", "schema", "medium", "统一关联键类型，避免 JOIN 隐式转换导致索引失效。", []string{"BP-GEN-001"}},
	{"ARCH004", "表/列缺少 COMMENT", "schema", "info", "补 COMMENT，说明业务含义与取值范围。", nil},
	{"ARCH005", "字符集/排序规则不统一", "schema", "medium", "统一字符集与排序规则（如 utf8mb4 / utf8mb4_unicode_ci），避免跨表 JOIN 隐式转换。", []string{"BP-MY-006"}},
	{"ARCH006", "引擎未声明 / 混用", "schema", "medium", "显式声明引擎（MySQL 统一 InnoDB），避免实例默认值在异构环境产生差异。", []string{"BP-MY-007"}},
	{"ARCH007", "宽表（列数超阈值）", "schema", "low", "按领域拆分宽表，高频列与大字段分离，降低单行宽度与回表成本。", nil},
	{"ARCH008", "表名命名不规范", "schema", "low", "统一小写下划线（snake_case）命名，避免大小写混用造成跨平台差异。", nil},
	{"ARCH009", "标识符过长 / 使用保留字", "schema", "medium", "表/列名控制长度并避开方言保留字，必要时加业务前缀。", nil},

	// ---- 列与类型（C）
	{"ARCH010", "关联列跨表类型/排序规则不一致", "schema", "high", "统一关联键类型与排序规则；先确认是否业务故意，否则按 BIGINT 等一致类型收敛。", []string{"BP-GEN-001"}},
	{"ARCH011", "金额使用浮点类型", "schema", "high", "金额/配额改用 DECIMAL(p,2) 或以最小货币单位存储的 BIGINT。", []string{"BP-GEN-012"}},
	{"ARCH012", "大字段/TEXT 出现在高频查询列", "schema", "low", "TEXT/BLOB/JSON 等大字段拆到扩展表，避免拖慢主表查询与放大回表。", nil},
	{"ARCH013", "可空列无默认值", "schema", "info", "为可空列补显式默认值，避免历史数据与新写入语义不一致。", []string{"BP-GEN-015"}},
	{"ARCH014", "PG 时间类型未统一 TIMESTAMPTZ", "schema", "low", "需要绝对时间点时使用 TIMESTAMPTZ；只有明确本地时刻才用无时区类型。", []string{"BP-PG-006"}},
	{"ARCH015", "PG 使用 JSON 而非 JSONB", "schema", "medium", "除必须逐字保留输入外，统一使用 JSONB，并为高频查询键建表达式 GIN 索引。", []string{"BP-PG-005"}},

	// ---- 索引设计（I）
	{"ARCH016", "同表索引名重复", "index", "high", "同一表内索引名保持唯一，避免重放与维护时混淆。", nil},
	{"ARCH017", "冗余索引（前缀重叠）", "index", "medium", "删除被更长前缀索引覆盖的冗余单列索引，降低写入与存储成本。", []string{"BP-GEN-001"}},
	{"ARCH018", "单列低区分度索引", "index", "low", "状态/性别/类型等低区分度列只作为复合索引后缀，不建单列索引。", []string{"BP-GEN-003"}},
	{"ARCH019", "单表索引过多", "index", "medium", "控制单表索引数量（≤6），合并重叠索引，降低写入放大。", []string{"BP-MY-003"}},
	{"ARCH020", "外键/引用列无索引", "index", "high", "为外键/关联列补索引，避免级联更新与 JOIN 时全表扫描。", []string{"BP-GEN-001"}},
	{"ARCH021", "表达式索引的列被函数包裹", "index", "medium", "避免在索引列上套函数；需要函数过滤时改用表达式索引。", []string{"BP-GEN-004"}},
	{"ARCH022", "复合索引顺序可疑", "index", "low", "等值列放左边、范围列放右边，遵循最左前缀。", []string{"BP-GEN-001"}},
	{"ARCH023", "谓词覆盖缺口", "index", "medium", "为高频 WHERE/JOIN 过滤列评估补索引；先确认真实执行计划，避免盲目加索引。", []string{"BP-GEN-002"}},
	{"ARCH024", "索引命名不规范", "index", "info", "索引名遵循 idx_<table>_<cols> / uk_<table>_<cols> 约定。", nil},

	// ---- 关系完整性（R）
	{"ARCH025", "外键目标表不在批次内", "relation", "medium", "确认目标表是否漏传脚本；跨库/历史表需在评审记录里注明。", nil},
	{"ARCH026", "隐式引用（xxx_id）无 FK 也无索引", "relation", "low", "命名推断的关联列建议补索引；是否落外键按多服务共库约定决定。", nil},
	{"ARCH027", "循环外键", "relation", "high", "解除表间循环依赖，改为应用层校验或中间关联表。", nil},
	{"ARCH028", "外键 ON DELETE CASCADE 风险", "relation", "medium", "确认级联删除的影响范围；高风险表改为应用层显式删除并留痕。", []string{"BP-PG-010"}},

	// ---- 迁移与演进安全（M）
	{"ARCH029", "新增 NOT NULL 列无默认值", "migration", "high", "先补默认值或回填存量数据，再加 NOT NULL 约束，避免迁移失败。", []string{"BP-PG-003"}},
	{"ARCH030", "建索引未用在线方式（汇总）", "migration", "medium", "新建索引声明在线方式（MySQL ALGORITHM/LOCK，PG CONCURRENTLY），超大表用 gh-ost/pt-osc。", []string{"BP-MY-007", "BP-PG-001"}},
	{"ARCH031", "单文件跨多表结构变更", "migration", "low", "按表/主题拆分迁移脚本，提高回滚粒度与失败定位效率。", nil},
	{"ARCH032", "表/索引重复定义", "schema", "high", "同一批次内重复 CREATE 同名表需加 IF NOT EXISTS 或合并为单条定义。", nil},
}

var schemaRuleIndex = func() map[string]SchemaRuleMeta {
	m := make(map[string]SchemaRuleMeta, len(schemaRuleCatalog))
	for _, r := range schemaRuleCatalog {
		m[r.ID] = r
	}
	return m
}()

// schemaRulesMeta 把 ARCH 规则目录转成规则面板可渲染的元数据。
// 分类统一为 arch（前端显示「架构评审」），启停与级别复用 RuleConfig.Disabled/Severity。
func schemaRulesMeta(cfg RuleConfig) []RuleMeta {
	out := make([]RuleMeta, 0, len(schemaRuleCatalog))
	for _, r := range schemaRuleCatalog {
		sev := r.DefaultSeverity
		if s, ok := cfg.Severity[r.ID]; ok && s != "" {
			sev = s
		}
		out = append(out, RuleMeta{
			ID: r.ID, Title: r.Title, Category: "arch", CategoryLabel: "架构评审",
			DefaultSeverity: sev, Help: r.Advice,
		})
	}
	return out
}

// SchemaSuggest 是按表聚合的优化建议卡。
type SchemaSuggest struct {
	Table       string   `json:"table"`
	RuleIDs     []string `json:"ruleIds"`
	Title       string   `json:"title"`
	Message     string   `json:"message"`
	Advice      string   `json:"advice"`
	PracticeIDs []string `json:"practiceIds,omitempty"`
	GoodSQL     string   `json:"goodSql,omitempty"`
	BadSQL      string   `json:"badSql,omitempty"`
	Files       []string `json:"files,omitempty"`
}

// ArchitectureStats 是架构报告的客观规模统计。
type ArchitectureStats struct {
	Tables      int `json:"tables"`
	Columns     int `json:"columns"`
	Indexes     int `json:"indexes"`
	References  int `json:"references"`
	Findings    int `json:"findings"`
	ParseErrors int `json:"parseErrors"`
}

// ArchitectureReport 是架构评审的完整结果（独立评分，不并入六维质量分）。
type ArchitectureReport struct {
	Score       int               `json:"score"`
	Grade       string            `json:"grade"`
	GradeLabel  string            `json:"gradeLabel"`
	Findings    []SchemaFinding   `json:"findings"`
	Tables      []TableDef        `json:"tables"`
	Indexes     []IndexDef        `json:"indexes"`
	Suggestions []SchemaSuggest   `json:"suggestions"`
	Stats       ArchitectureStats `json:"stats"`
	// Truncated 是被单规则上限截掉的条数（规则 → 另有几条），空表示没有截断。
	Truncated map[string]int `json:"truncated,omitempty"`
}

// schemaReviewConfig 是架构评审的可调开关与阈值。
type schemaReviewConfig struct {
	Enabled       bool
	WideTableCols int
	Disabled      map[string]bool
	Severity      map[string]string
}

// wideTableColumnsDefault 是 ARCH007 宽表列数阈值的默认值。
const wideTableColumnsDefault = 50

// architectureFindingsPerRule 是单条架构规则最多保留的发现项数量，
// 超出部分计入报告的 truncated 统计而不是静默丢弃。
const architectureFindingsPerRule = 50

func loadSchemaConfig(cfg RuleConfig, schema SchemaConfig) schemaReviewConfig {
	wide := schema.WideTableCols
	if wide <= 0 {
		wide = wideTableColumnsDefault
	}
	out := schemaReviewConfig{Enabled: schema.Enabled, WideTableCols: wide, Disabled: map[string]bool{}, Severity: cfg.Severity}
	for _, d := range cfg.Disabled {
		out.Disabled[strings.ToUpper(strings.TrimSpace(d))] = true
	}
	return out
}

// RunSchemaReview 在 VDD 上跑全部架构规则，产出独立评分的报告。
// schema 是架构评审子配置：批量链路跟随 config.schema（开关 + 宽表阈值）；
// schema/review 与 MCP sql_schema_review 属显式调用，调用方传 Enabled: true。
func RunSchemaReview(model *SchemaModel, cfg RuleConfig, schema SchemaConfig) *ArchitectureReport {
	sc := loadSchemaConfig(cfg, schema)
	eng := &schemaEngine{model: model, cfg: sc, findings: []SchemaFinding{}}

	if sc.Enabled {
		eng.runRules()
	}
	eng.dedupeAndCap(architectureFindingsPerRule)
	sortFindings(eng.findings)

	report := &ArchitectureReport{Findings: eng.findings, Truncated: eng.truncated}
	report.Score, report.Grade, report.GradeLabel = scoreSchema(eng.findings)
	report.Tables = modelTableList(model)
	report.Indexes = model.Indexes
	report.Suggestions = eng.buildSuggestions()
	report.Stats = ArchitectureStats{
		Tables:      len(model.Tables),
		Indexes:     len(model.Indexes),
		References:  len(model.Refs),
		Findings:    len(eng.findings),
		ParseErrors: len(model.ParseErrors),
	}
	for _, t := range model.Tables {
		report.Stats.Columns += len(t.Columns)
	}
	return report
}

type schemaEngine struct {
	model    *SchemaModel
	cfg      schemaReviewConfig
	findings []SchemaFinding
	// truncated 记录被单规则上限截掉的条数（规则 → 条数）。
	truncated map[string]int
	// hot 是 ARCH023 已判定「高频过滤但用不上索引」的表列，ARCH026 不再重复建议。
	hot map[string]bool
}

func (e *schemaEngine) add(ruleID, msg, advice string, tables, files []string, ev map[string]any) {
	if e.cfg.Disabled[strings.ToUpper(ruleID)] {
		return
	}
	meta, ok := schemaRuleIndex[ruleID]
	if !ok {
		return
	}
	sev := meta.DefaultSeverity
	if s, ok := e.cfg.Severity[ruleID]; ok && s != "" {
		sev = s
	}
	f := SchemaFinding{
		RuleID: ruleID, Severity: sev, Category: meta.Category, Title: meta.Title,
		Message: msg, Advice: advice, Tables: tables, Files: files,
		Evidence: ev, PracticeIDs: meta.PracticeIDs,
	}
	e.findings = append(e.findings, f)
}

func (e *schemaEngine) runRules() {
	e.checkTables()
	e.checkColumns()
	e.checkIndexes()
	e.checkRelations()
	e.checkMigration()
	e.checkIndexBuilds()
	e.checkMultiTableAlterFile()
}

// ---------------- 表设计 ARCH001–009

func (e *schemaEngine) checkTables() {
	wide := e.cfg.WideTableCols
	if wide <= 0 {
		wide = wideTableColumnsDefault
	}
	for name, t := range e.model.Tables {
		files := []string{t.SourceFile}

		if len(t.PrimaryKey) == 0 {
			e.add("ARCH001", fmt.Sprintf("表 %s 未定义主键", t.QualifiedName),
				schemaRuleIndex["ARCH001"].Advice, []string{name}, files,
				map[string]any{"table": name})
		} else {
			e.checkPKType(name, t, files)
		}

		if t.Comment == "" && !hasColumnComment(t) {
			e.add("ARCH004", fmt.Sprintf("表 %s 与列缺少 COMMENT", t.QualifiedName),
				schemaRuleIndex["ARCH004"].Advice, []string{name}, files,
				map[string]any{"table": name})
		}

		if e.model.Dialect == DialectMySQL {
			if t.Charset != "" && t.Charset != "utf8mb4" {
				e.add("ARCH005", fmt.Sprintf("表 %s 字符集为 %s，与 utf8mb4 不一致", t.QualifiedName, t.Charset),
					schemaRuleIndex["ARCH005"].Advice, []string{name}, files,
					map[string]any{"table": name, "charset": t.Charset})
			}
			if t.Engine != "" && t.Engine != "innodb" {
				e.add("ARCH006", fmt.Sprintf("表 %s 使用引擎 %s（建议统一 InnoDB）", t.QualifiedName, t.Engine),
					schemaRuleIndex["ARCH006"].Advice, []string{name}, files,
					map[string]any{"table": name, "engine": t.Engine})
			}
		}

		if len(t.Columns) > wide {
			e.add("ARCH007", fmt.Sprintf("宽表 %s：%d 列（阈值 %d）", t.QualifiedName, len(t.Columns), wide),
				schemaRuleIndex["ARCH007"].Advice, []string{name}, files,
				map[string]any{"table": name, "columns": len(t.Columns), "threshold": wide})
		}

		// 表名 key 已统一转小写，判定必须用建表原文，否则本规则恒不命中。
		if raw := bareTable(t.QualifiedName); raw != "" && !snakeCase(raw) {
			e.add("ARCH008", fmt.Sprintf("表名 %s 不符合 snake_case", t.QualifiedName),
				schemaRuleIndex["ARCH008"].Advice, []string{name}, files,
				map[string]any{"table": name})
		}
		if isReservedWord(name) {
			e.add("ARCH009", fmt.Sprintf("表名 %s 命中方言保留字", t.QualifiedName),
				schemaRuleIndex["ARCH009"].Advice, []string{name}, files,
				map[string]any{"table": name})
		}
	}

	// ARCH005：跨表字符集不一致（MySQL）
	if e.model.Dialect == DialectMySQL {
		charsetSet := map[string]string{}
		for name, t := range e.model.Tables {
			if t.Charset != "" {
				charsetSet[t.Charset] = name
			}
		}
		if len(charsetSet) > 1 {
			for cs, tn := range charsetSet {
				e.add("ARCH005", fmt.Sprintf("批次内字符集混用：%s 出现在 %s 等表", cs, tn),
					schemaRuleIndex["ARCH005"].Advice, nil, nil,
					map[string]any{"charsets": keysOf(charsetSet)})
				break
			}
		}
		// ARCH006：引擎混用
		engineSet := map[string]string{}
		for name, t := range e.model.Tables {
			if t.Engine != "" {
				engineSet[t.Engine] = name
			}
		}
		if len(engineSet) > 1 {
			for eng, tn := range engineSet {
				e.add("ARCH006", fmt.Sprintf("批次内引擎混用：%s 出现在 %s 等表", eng, tn),
					schemaRuleIndex["ARCH006"].Advice, nil, nil,
					map[string]any{"engines": keysOf(engineSet)})
				break
			}
		}
	}

	// ARCH003：跨表主键类型不一致（同主键列名，类型不同）
	pkByCol := map[string][]pkUsage{}
	for name, t := range e.model.Tables {
		for _, pk := range t.PrimaryKey {
			if c := t.Column(pk); c != nil {
				pkByCol[strings.ToLower(pk)] = append(pkByCol[strings.ToLower(pk)], pkUsage{table: name, typ: columnTypeNormalize(c.Type), raw: c.Type, file: t.SourceFile})
			}
		}
	}
	for col, uses := range pkByCol {
		if len(uses) < 2 {
			continue
		}
		types := map[string]string{}
		for _, u := range uses {
			types[u.typ] = u.raw
		}
		if len(types) > 1 {
			var files []string
			for _, u := range uses {
				files = append(files, u.file)
			}
			e.add("ARCH003", fmt.Sprintf("主键列 %s 跨表类型不一致：%s", col, describeUsages(uses)),
				schemaRuleIndex["ARCH003"].Advice, nil, files,
				map[string]any{"column": col, "usages": usageMap(uses)})
		}
	}
}

type pkUsage struct {
	table string
	typ   string
	raw   string
	file  string
}

func describeUsages(uses []pkUsage) string {
	parts := make([]string, 0, len(uses))
	for _, u := range uses {
		parts = append(parts, fmt.Sprintf("%s.%s", u.table, u.raw))
	}
	return strings.Join(parts, "，")
}

func usageMap(uses []pkUsage) []map[string]string {
	out := make([]map[string]string, 0, len(uses))
	for _, u := range uses {
		out = append(out, map[string]string{"table": u.table, "type": u.raw, "file": u.file})
	}
	return out
}

func (e *schemaEngine) checkPKType(name string, t *TableDef, files []string) {
	for _, pk := range t.PrimaryKey {
		c := t.Column(pk)
		if c == nil {
			continue
		}
		typ := strings.ToLower(strings.ReplaceAll(c.Type, " ", ""))
		// 自增列 / 序列 / *SERIAL 本身就是有序整数：BIGSERIAL 的类型名既不是
		// bigint 也不是 int，不认这条路会误报「非有序整型」。
		ok := c.AutoIncrement || c.Identity || strings.Contains(typ, "serial") ||
			strings.Contains(strings.ToLower(c.Default), "sequence")
		if !ok {
			switch e.model.Dialect {
			case DialectMySQL:
				ok = strings.HasPrefix(typ, "bigint") || strings.HasPrefix(typ, "int") ||
					strings.HasPrefix(typ, "smallint") || strings.HasPrefix(typ, "tinyint") ||
					strings.HasPrefix(typ, "mediumint")
			case DialectPostgreSQL:
				ok = strings.HasPrefix(typ, "bigint") || strings.HasPrefix(typ, "int")
			case DialectSQLServer:
				ok = strings.HasPrefix(typ, "bigint") || strings.HasPrefix(typ, "int") ||
					strings.HasPrefix(typ, "smallint")
			case DialectSQLite:
				ok = strings.HasPrefix(typ, "integer") || strings.HasPrefix(typ, "int")
			}
		}
		if !ok {
			e.add("ARCH002", fmt.Sprintf("表 %s 主键 %s 类型为 %s（非有序整型）", t.QualifiedName, c.Name, c.Type),
				schemaRuleIndex["ARCH002"].Advice, []string{name}, files,
				map[string]any{"table": name, "column": c.Name, "type": c.Type})
		}
	}
}

func hasColumnComment(t *TableDef) bool {
	for _, c := range t.Columns {
		if c.Comment != "" {
			return true
		}
	}
	return false
}

// pkMember 判断列是否属于表主键（大小写不敏感）。
func pkMember(t *TableDef, col string) bool {
	for _, pk := range t.PrimaryKey {
		if strings.EqualFold(pk, col) {
			return true
		}
	}
	return false
}

// ---------------- 列与类型 ARCH010–015

func (e *schemaEngine) checkColumns() {
	// 同名列跨表类型索引：col -> []colUsage
	byName := map[string][]colUsage{}
	for name, t := range e.model.Tables {
		for _, c := range t.Columns {
			byName[strings.ToLower(c.Name)] = append(byName[strings.ToLower(c.Name)],
				colUsage{table: name, col: c, file: t.SourceFile, line: c.Line})
		}
	}

	for col, uses := range byName {
		if len(uses) < 2 {
			continue
		}
		// ARCH010：逻辑关联列（xxx_id / 主键名）跨表类型不一致
		rel := strings.HasSuffix(col, "_id") || col == "id"
		types := map[string][]colUsage{}
		for _, u := range uses {
			types[columnTypeNormalize(u.col.Type)] = append(types[columnTypeNormalize(u.col.Type)], u)
		}
		if len(types) > 1 && rel {
			var files []string
			var tables []string
			for _, u := range uses {
				files = append(files, u.file)
				tables = append(tables, u.table)
			}
			e.add("ARCH010", fmt.Sprintf("关联列 %s 跨表类型不一致：%s", col, describeColUsages(uses)),
				schemaRuleIndex["ARCH010"].Advice, tables, files,
				map[string]any{"column": col, "usages": colUsageMap(uses)})
		}
	}

	// ARCH010（外键两端）：外键列与主键列常常不同名（orders.customer_id → customers.id），
	// 只比同名列会漏掉隐式转换最主要的来源；排序规则/字符集不一致同样会让
	// MySQL 用不上索引，因此两端都有明确取值时才比较，缺失不猜。
	for _, ref := range e.model.Refs {
		if ref.Kind != "FK" {
			continue
		}
		ft, tt := e.model.Tables[ref.FromTable], e.model.Tables[ref.ToTable]
		if ft == nil || tt == nil {
			continue
		}
		fromCols, toCols := splitRefCols(ref.FromColumns), splitRefCols(ref.ToColumns)
		if len(fromCols) == 0 || len(fromCols) != len(toCols) {
			continue
		}
		var pairs []colUsage
		var files, tables []string
		mismatch := false
		for i := range fromCols {
			if strings.EqualFold(fromCols[i], toCols[i]) {
				continue // 同名对已由上面的同名列判定覆盖，避免重复报
			}
			fc, tc := ft.Column(fromCols[i]), tt.Column(toCols[i])
			if fc == nil || tc == nil {
				continue
			}
			fu := colUsage{table: ft.Name, col: *fc, file: ft.SourceFile, line: fc.Line}
			tu := colUsage{table: tt.Name, col: *tc, file: tt.SourceFile, line: tc.Line}
			pairs = append(pairs, fu, tu)
			files = append(files, ft.SourceFile, tt.SourceFile)
			tables = append(tables, ft.Name, tt.Name)
			if columnTypeNormalize(fc.Type) != columnTypeNormalize(tc.Type) {
				mismatch = true
			}
			if cs1, cs2 := ft.effectiveCharset(fc), tt.effectiveCharset(tc); cs1 != "" && cs2 != "" && cs1 != cs2 {
				mismatch = true
			}
			if co1, co2 := ft.effectiveCollation(fc), tt.effectiveCollation(tc); co1 != "" && co2 != "" && co1 != co2 {
				mismatch = true
			}
		}
		if !mismatch || len(pairs) == 0 {
			continue
		}
		e.add("ARCH010", fmt.Sprintf("外键 %s(%s) → %s(%s) 两端类型/排序规则不一致：%s",
			ft.Name, strings.Join(fromCols, ","), tt.Name, strings.Join(toCols, ","),
			describeFKPairUsages(pairs, e.model)),
			schemaRuleIndex["ARCH010"].Advice, tables, files,
			map[string]any{"fk": ref.Name, "pairs": fkPairMap(pairs, e.model)})
	}

	for name, t := range e.model.Tables {
		for _, c := range t.Columns {
			typ := strings.ToUpper(strings.ReplaceAll(c.Type, " ", ""))
			files := []string{t.SourceFile}

			if isMoneyColumn(c.Name) && (strings.HasPrefix(typ, "FLOAT") || strings.HasPrefix(typ, "DOUBLE") || strings.HasPrefix(typ, "REAL")) {
				e.add("ARCH011", fmt.Sprintf("金额列 %s.%s 使用浮点类型 %s", t.QualifiedName, c.Name, c.Type),
					schemaRuleIndex["ARCH011"].Advice, []string{name}, files,
					map[string]any{"table": name, "column": c.Name, "type": c.Type})
			}

			if isLargeType(typ) {
				e.add("ARCH012", fmt.Sprintf("大字段 %s.%s 类型 %s 出现在主表", t.QualifiedName, c.Name, c.Type),
					schemaRuleIndex["ARCH012"].Advice, []string{name}, files,
					map[string]any{"table": name, "column": c.Name, "type": c.Type})
			}

			if c.Nullable && c.Default == "" {
				e.add("ARCH013", fmt.Sprintf("列 %s.%s 可空且无默认值", t.QualifiedName, c.Name),
					schemaRuleIndex["ARCH013"].Advice, []string{name}, files,
					map[string]any{"table": name, "column": c.Name})
			}

			if e.model.Dialect == DialectPostgreSQL {
				colType := strings.ToLower(c.Type)
				if strings.Contains(colType, "timestamp") &&
					!strings.Contains(colType, "timestamptz") &&
					!strings.Contains(colType, "with time zone") {
					e.add("ARCH014", fmt.Sprintf("PG 时间列 %s.%s 使用无时区类型 %s", t.QualifiedName, c.Name, c.Type),
						schemaRuleIndex["ARCH014"].Advice, []string{name}, files,
						map[string]any{"table": name, "column": c.Name, "type": c.Type})
				}
				if strings.EqualFold(columnBase(c.Type), "json") {
					e.add("ARCH015", fmt.Sprintf("PG 列 %s.%s 使用 JSON（建议 JSONB）", t.QualifiedName, c.Name),
						schemaRuleIndex["ARCH015"].Advice, []string{name}, files,
						map[string]any{"table": name, "column": c.Name})
				}
			}
		}
	}
}

type colUsage struct {
	table string
	col   ColumnDef
	file  string
	line  int
}

func describeColUsages(uses []colUsage) string {
	parts := make([]string, 0, len(uses))
	for _, u := range uses {
		parts = append(parts, fmt.Sprintf("%s.%s %s", u.table, u.col.Name, u.col.Type))
	}
	return strings.Join(parts, "，")
}

func colUsageMap(uses []colUsage) []map[string]string {
	out := make([]map[string]string, 0, len(uses))
	for _, u := range uses {
		out = append(out, map[string]string{"table": u.table, "column": u.col.Name, "type": u.col.Type, "file": u.file})
	}
	return out
}

// splitRefCols 拆外键定义里的列清单。
func splitRefCols(csv string) []string {
	parts := strings.Split(csv, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if s := strings.ToLower(strings.TrimSpace(p)); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// fkPairUsage 带上表级默认字符集/排序规则的生效值：列没显式声明时，
// 实际取值来自表定义，只看列级字段会把不一致漏掉。
func fkPairUsage(m *SchemaModel, u colUsage) map[string]string {
	out := map[string]string{"table": u.table, "column": u.col.Name, "type": u.col.Type, "file": u.file}
	t := m.Tables[u.table]
	if t == nil {
		return out
	}
	c := t.Column(u.col.Name)
	if c == nil {
		return out
	}
	if cs := t.effectiveCharset(c); cs != "" {
		out["charset"] = cs
	}
	if co := t.effectiveCollation(c); co != "" {
		out["collation"] = co
	}
	return out
}

func fkPairMap(uses []colUsage, m *SchemaModel) []map[string]string {
	out := make([]map[string]string, 0, len(uses))
	for _, u := range uses {
		out = append(out, fkPairUsage(m, u))
	}
	return out
}

func describeFKPairUsages(uses []colUsage, m *SchemaModel) string {
	parts := make([]string, 0, len(uses))
	for _, u := range uses {
		s := fmt.Sprintf("%s.%s %s", u.table, u.col.Name, u.col.Type)
		if ev := fkPairUsage(m, u); ev["charset"] != "" || ev["collation"] != "" {
			s += " [" + ev["charset"] + "/" + ev["collation"] + "]"
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, "，")
}

func isMoneyColumn(name string) bool {
	n := strings.ToLower(name)
	for _, k := range []string{"amount", "price", "fee", "balance", "salary", "money", "cost", "quota", "total"} {
		if strings.Contains(n, k) {
			return true
		}
	}
	return false
}

func isLargeType(typ string) bool {
	for _, k := range []string{"TEXT", "BLOB", "CLOB", "JSON", "VARCHAR(MAX)", "NVARCHAR(MAX)"} {
		if strings.Contains(typ, k) {
			return true
		}
	}
	return false
}

func columnBase(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if i := strings.Index(s, "("); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}

// ---------------- 索引 ARCH016–024

func (e *schemaEngine) checkIndexes() {
	// ARCH016：同表索引名重复（MySQL 索引名本就允许跨表同名，按表判唯一）
	nameCount := map[string][]IndexDef{}
	for _, idx := range e.model.Indexes {
		if idx.Name != "" {
			k := strings.ToLower(idx.Table) + "\x00" + strings.ToLower(idx.Name)
			nameCount[k] = append(nameCount[k], idx)
		}
	}
	for _, group := range nameCount {
		if len(group) > 1 {
			var files []string
			for _, g := range group {
				files = append(files, g.SourceFile)
			}
			e.add("ARCH016", fmt.Sprintf("表 %s 索引名 %s 重复 %d 次", group[0].Table, group[0].Name, len(group)),
				schemaRuleIndex["ARCH016"].Advice, []string{group[0].Table}, files,
				map[string]any{"table": group[0].Table, "index": group[0].Name, "count": len(group)})
		}
	}

	byTable := map[string][]IndexDef{}
	for _, idx := range e.model.Indexes {
		byTable[idx.Table] = append(byTable[idx.Table], idx)
	}

	for table, idxs := range byTable {
		// ARCH017：前缀重叠冗余索引
		for i, a := range idxs {
			for j, b := range idxs {
				if i == j || len(a.Columns) == 0 || len(b.Columns) == 0 {
					continue
				}
				if prefixOf(a.Columns, b.Columns) && !a.Unique {
					e.add("ARCH017", fmt.Sprintf("索引 %s(%s) 被 %s(%s) 前缀覆盖，存在冗余",
						a.Name, strings.Join(a.Columns, ","), b.Name, strings.Join(b.Columns, ",")),
						schemaRuleIndex["ARCH017"].Advice, []string{table}, []string{a.SourceFile, b.SourceFile},
						map[string]any{"table": table, "redundant": a.Name, "covering": b.Name})
				}
			}
		}

		// ARCH018：单列低区分度
		for _, idx := range idxs {
			if len(idx.Columns) == 1 && lowSelectivityCol(idx.Columns[0]) {
				e.add("ARCH018", fmt.Sprintf("单列低区分度索引 %s(%s)", idx.Name, idx.Columns[0]),
					schemaRuleIndex["ARCH018"].Advice, []string{table}, []string{idx.SourceFile},
					map[string]any{"table": table, "index": idx.Name, "column": idx.Columns[0]})
			}
		}

		// ARCH019：索引过多
		if len(idxs) > 6 {
			e.add("ARCH019", fmt.Sprintf("表 %s 索引 %d 个（阈值 6）", table, len(idxs)),
				schemaRuleIndex["ARCH019"].Advice, []string{table}, nil,
				map[string]any{"table": table, "indexes": len(idxs)})
		}

		// ARCH024：索引命名
		for _, idx := range idxs {
			if idx.Name != "" && !indexNameConvention(idx.Name, table) {
				e.add("ARCH024", fmt.Sprintf("索引名 %s 不符合 idx_<table>_<cols> 约定", idx.Name),
					schemaRuleIndex["ARCH024"].Advice, []string{table}, []string{idx.SourceFile},
					map[string]any{"table": table, "index": idx.Name})
			}
		}
	}

	// ARCH020：外键/引用列无索引。InnoDB 要求外键列按声明顺序作为某个索引的最左前缀；
	// PostgreSQL / SQL Server / SQLite 的引用完整性检查对全部外键列做等值匹配，同一索引覆盖即可。
	for _, ref := range e.model.Refs {
		if ref.Kind != "FK" || ref.FromColumns == "" {
			continue
		}
		covered := fkIndexCovered(e.model.servingIndexes(ref.FromTable), ref.FromTable, ref.FromColumns)
		if e.model.Dialect == DialectMySQL {
			covered = fkColumnsAreIndexPrefix(e.model.servingIndexes(ref.FromTable), ref.FromTable, ref.FromColumns)
		}
		if !covered {
			e.add("ARCH020", fmt.Sprintf("外键列 %s.%s 缺少索引", ref.FromTable, ref.FromColumns),
				schemaRuleIndex["ARCH020"].Advice, []string{ref.FromTable}, []string{ref.SourceFile},
				map[string]any{"table": ref.FromTable, "column": ref.FromColumns})
		}
	}

	// ARCH023：谓词覆盖缺口
	e.checkPredicateCoverage()
}

func prefixOf(a, b []string) bool {
	if len(a) >= len(b) {
		return false
	}
	for i := range a {
		if !strings.EqualFold(a[i], b[i]) {
			return false
		}
	}
	return true
}

func lowSelectivityCol(col string) bool {
	n := strings.ToLower(col)
	for _, k := range []string{"status", "state", "type", "gender", "sex", "level", "is_", "enabled", "flag", "category"} {
		if strings.Contains(n, k) {
			return true
		}
	}
	return false
}

// indexHasColumn 判断某张表上是否有索引包含该列（不看列位置）。
func indexHasColumn(idxs []IndexDef, table, col string) bool {
	for _, idx := range idxs {
		if strings.EqualFold(idx.Table, table) && columnInList(idx.Columns, col) {
			return true
		}
	}
	return false
}

// indexLeading 判断某张表上是否有「可用于定位」的索引以该列为第一列。
// 复合索引 (a, b) 只对 a 有效：b 单独做过滤条件时用不上它（最左前缀）。
func indexLeading(idxs []IndexDef, table, col string) bool {
	for _, idx := range idxs {
		if strings.EqualFold(idx.Table, table) && len(idx.Columns) > 0 && strings.EqualFold(idx.Columns[0], col) {
			return true
		}
	}
	return false
}

// indexSeekable 判断索引类型能否用于等值/范围定位（全文与空间索引不能）。
func indexSeekable(idx IndexDef) bool {
	return idx.Kind != "FULLTEXT" && idx.Kind != "SPATIAL"
}

// predicateServed 判断一条谓词能否用上索引：该列在某个索引的第 k 位，
// 且同一条语句里对索引前 k 位（按顺序）都有未被函数包裹的等值条件。
// 例如索引 (a, b)：WHERE a = ? AND b = ? 用得上，WHERE b = ? 用不上。
func predicateServed(idxs []IndexDef, p PredicateUsage, eq func(table, col string, stmt int) bool) bool {
	for _, idx := range idxs {
		if !strings.EqualFold(idx.Table, p.Table) || !indexSeekable(idx) {
			continue
		}
		pos := -1
		for i, c := range idx.Columns {
			if strings.EqualFold(c, p.Column) {
				pos = i
				break
			}
		}
		if pos < 0 {
			continue
		}
		ok := true
		for i := 0; i < pos; i++ {
			if !eq(p.Table, idx.Columns[i], p.Stmt) {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

// fkIndexCovered 判断外键的每一列（逗号分隔清单）是否被同一索引的列清单覆盖。
func fkIndexCovered(idxs []IndexDef, table, colsCSV string) bool {
	for _, idx := range idxs {
		if !strings.EqualFold(idx.Table, table) {
			continue
		}
		ok := true
		for _, c := range strings.Split(colsCSV, ",") {
			if !indexHasColumn([]IndexDef{idx}, table, strings.TrimSpace(c)) {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

// fkColumnsAreIndexPrefix 按 InnoDB 的要求判断外键列是否按声明顺序构成某个索引的最左前缀。
func fkColumnsAreIndexPrefix(idxs []IndexDef, table, colsCSV string) bool {
	cols := strings.Split(colsCSV, ",")
	for _, idx := range idxs {
		if !strings.EqualFold(idx.Table, table) || len(idx.Columns) < len(cols) {
			continue
		}
		ok := true
		for i, c := range cols {
			if !strings.EqualFold(strings.TrimSpace(c), idx.Columns[i]) {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

// indexNameConvention 判断索引名是否符合可辨识的命名约定：带约定前缀，
// 或名字里含表名（orders_idx_status 一类）。系统生成名不参与判定。
func indexNameConvention(name, table string) bool {
	low := strings.ToLower(name)
	if low == "" || low == "primary" {
		return true
	}
	// 数据库自己生成的名字（InnoDB 外键索引、SQL Server 自动约束名、SQLite 内部索引）
	// 不由开发者命名，报出来只是噪声。
	if strings.HasPrefix(low, "sqlite_autoindex") || strings.HasPrefix(low, "ibfk_") ||
		strings.HasPrefix(low, "sys_") || strings.Contains(low, "__") {
		return true
	}
	for _, p := range []string{"idx_", "ix_", "uk_", "uq_", "fk_", "pk_", "i_"} {
		if strings.HasPrefix(low, p) {
			return true
		}
	}
	for _, mid := range []string{"_idx_", "_ix_", "_uk_", "_uq_", "_fk_", "_key_", "_index_"} {
		if strings.Contains(low, mid) {
			return true
		}
	}
	// 名字里按整段出现表名也算成体系（orders_idx_status / idx_status_orders）。
	if t := strings.ToLower(table); t != "" && len(t) > 1 {
		if strings.HasPrefix(low, t) || strings.HasSuffix(low, t) ||
			strings.Contains(low, t+"_") || strings.Contains(low, "_"+t) {
			return true
		}
	}
	return false
}

// equalityIndex 汇总「同一条语句里对某表某列的等值条件」，供最左前缀判定。
func (e *schemaEngine) equalityIndex() func(table, col string, stmt int) bool {
	eq := map[string]bool{}
	for _, p := range e.model.Predicates {
		if p.Func == "" && (p.Where || p.Join) && (p.Op == "=" || p.Op == "in") {
			eq[fmt.Sprintf("%s\x00%s\x00%d", strings.ToLower(p.Table), strings.ToLower(p.Column), p.Stmt)] = true
		}
	}
	return func(table, col string, stmt int) bool {
		return eq[fmt.Sprintf("%s\x00%s\x00%d", strings.ToLower(table), strings.ToLower(col), stmt)]
	}
}

// checkPredicateCoverage 实现 ARCH021（函数包裹索引列）、ARCH022（复合索引顺序）与 ARCH023（谓词覆盖缺口）。
// 三条规则共用同一份谓词清单，且都按「索引能否用于定位」判定，而不是「列是否出现在某个索引里」。
func (e *schemaEngine) checkPredicateCoverage() {
	if len(e.model.Predicates) == 0 {
		return
	}
	eq := e.equalityIndex()

	// ARCH021：索引首列在 WHERE/JOIN 中被函数包裹，普通索引无法用于定位。
	seenFn := map[string]bool{}
	for _, p := range e.model.Predicates {
		if p.Func == "" || (!p.Where && !p.Join) || !e.tableExists(p.Table) {
			continue
		}
		k := p.Table + "\x00" + p.Column
		if seenFn[k] || !indexSeekableOn(e.model.servingIndexes(p.Table), p.Table, p.Column) {
			continue
		}
		seenFn[k] = true
		e.add("ARCH021", fmt.Sprintf("表 %s 的索引列 %s 在过滤条件中被 %s() 包裹，普通索引无法用于定位", p.Table, p.Column, p.Func),
			schemaRuleIndex["ARCH021"].Advice, []string{p.Table}, nil,
			map[string]any{"table": p.Table, "column": p.Column, "function": p.Func})
	}

	// ARCH023：高频过滤/连接列用不上任何索引。
	type usage struct {
		hits     int
		unserved PredicateUsage // 第一条用不上索引的普通谓词
		plainN   int            // 用不上索引的普通谓词次数
		fnN      int            // 用不上索引、且被函数包裹的次数
	}
	colUse := map[string]map[string]*usage{} // table -> col -> usage
	for _, p := range e.model.Predicates {
		if !e.tableExists(p.Table) {
			continue // 动态/无法确定表名的引用跳过，避免误报
		}
		if colUse[p.Table] == nil {
			colUse[p.Table] = map[string]*usage{}
		}
		u := colUse[p.Table][p.Column]
		if u == nil {
			u = &usage{}
			colUse[p.Table][p.Column] = u
		}
		u.hits++
		if predicateServed(e.model.servingIndexes(p.Table), p, eq) {
			continue
		}
		if p.Func != "" {
			u.fnN++
		} else if u.plainN == 0 {
			u.unserved, u.plainN = p, 1
		} else {
			u.plainN++
		}
	}
	for table, cols := range colUse {
		for col, u := range cols {
			if u.hits < 2 {
				continue // 偶发过滤不提示
			}
			if u.plainN == 0 && (u.fnN == 0 || indexSeekableOn(e.model.servingIndexes(table), table, col)) {
				continue // 每次都能用上索引：不报；列是索引首列、只是被函数包裹：归 ARCH021
			}
			// 低区分度列不能直接建议建单列索引，否则与 ARCH018 自相矛盾。
			advice := schemaRuleIndex["ARCH023"].Advice
			if lowSelectivityCol(col) {
				advice = "该列区分度低，不建议单独建索引：把它作为复合索引的非首列，或与高区分度列一起收敛过滤范围。"
			}
			if e.hot == nil {
				e.hot = map[string]bool{}
			}
			e.hot[table+"|"+col] = true
			e.add("ARCH023", fmt.Sprintf("表 %s 过滤/连接列 %s 出现 %d 次但用不上索引", table, col, u.hits),
				advice, []string{table}, nil,
				map[string]any{"table": table, "column": col, "hits": u.hits, "predicate": u.unserved.Op})
		}
	}

	e.checkCompositeOrder()
}

// indexSeekableOn 判断某列是否是某个可用于定位的索引的首列。
func indexSeekableOn(idxs []IndexDef, table, col string) bool {
	for _, idx := range idxs {
		if indexSeekable(idx) && strings.EqualFold(idx.Table, table) && len(idx.Columns) > 0 && strings.EqualFold(idx.Columns[0], col) {
			return true
		}
	}
	return false
}

func (e *schemaEngine) tableExists(table string) bool {
	_, ok := e.model.Tables[table]
	return ok
}

// checkCompositeOrder 实现 ARCH022：同一条语句里，范围列排在等值列之前的复合索引，
// 等值列无法参与索引定位（应为：等值列在左、范围列在右）。
func (e *schemaEngine) checkCompositeOrder() {
	type cols struct{ eq, rng map[string]bool }
	stmtCols := map[int]map[string]*cols{} // stmt -> table -> cols
	for _, p := range e.model.Predicates {
		if p.Func != "" || (!p.Where && !p.Join) || !e.tableExists(p.Table) {
			continue
		}
		if stmtCols[p.Stmt] == nil {
			stmtCols[p.Stmt] = map[string]*cols{}
		}
		c := stmtCols[p.Stmt][p.Table]
		if c == nil {
			c = &cols{eq: map[string]bool{}, rng: map[string]bool{}}
			stmtCols[p.Stmt][p.Table] = c
		}
		switch p.Op {
		case "=", "in":
			c.eq[p.Column] = true
		case "<", ">", "<=", ">=", "like", "between":
			c.rng[p.Column] = true
		}
	}
	seen := map[string]bool{}
	for _, tables := range stmtCols {
		for table, c := range tables {
			for _, idx := range e.model.Indexes {
				if !strings.EqualFold(idx.Table, table) || len(idx.Columns) < 2 || !indexSeekable(idx) {
					continue
				}
				firstEq, firstRange := -1, -1
				for pos, ic := range idx.Columns {
					lc := strings.ToLower(ic)
					if c.eq[lc] && firstEq < 0 {
						firstEq = pos
					}
					if c.rng[lc] && firstRange < 0 {
						firstRange = pos
					}
				}
				if firstEq < 0 || firstRange < 0 || firstRange >= firstEq {
					continue
				}
				k := table + "\x00" + idx.Name + "\x00" + strings.Join(idx.Columns, ",")
				if seen[k] {
					continue
				}
				seen[k] = true
				e.add("ARCH022", fmt.Sprintf("索引 %s(%s)：范围列 %s 排在等值列 %s 之前，等值列无法参与索引定位",
					idx.Name, strings.Join(idx.Columns, ","), idx.Columns[firstRange], idx.Columns[firstEq]),
					schemaRuleIndex["ARCH022"].Advice, []string{table}, []string{idx.SourceFile},
					map[string]any{"table": table, "index": idx.Name, "columns": idx.Columns,
						"rangeColumn": idx.Columns[firstRange], "equalityColumn": idx.Columns[firstEq]})
			}
		}
	}
}

// checkIndexBuilds 实现 ARCH030：把批次里未声明在线方式的建索引语句汇总成一条。
// 同一文件里「先建表、再建索引」属于初始化脚本，表是空的，不参与统计；
// 之后（跨文件）追加的索引才作用在存量数据上。
func (e *schemaEngine) checkIndexBuilds() {
	var risky []IndexBuild
	for _, b := range e.model.IndexBuilds {
		if b.Online || !e.tableExists(b.Table) {
			continue
		}
		freshTable := false
		for _, src := range e.model.seenCreate[b.Table] {
			if src.File == b.File {
				freshTable = true
			}
		}
		if !freshTable {
			risky = append(risky, b)
		}
	}
	if len(risky) == 0 {
		return
	}
	files := []string{}
	for _, b := range risky {
		files = append(files, b.File)
	}
	e.add("ARCH030", fmt.Sprintf("本次变更 %d 处建索引未声明在线方式（涉及 %d 个文件），大表上会锁表或阻塞写入",
		len(risky), len(dedupStrings(files))),
		schemaRuleIndex["ARCH030"].Advice, nil, dedupStrings(files),
		map[string]any{"count": len(risky), "files": dedupStrings(files)})
}

// multiTableAlterThreshold 是 ARCH031「单文件跨多表结构变更」的表数阈值。
const multiTableAlterThreshold = 3

// checkMultiTableAlterFile 实现 ARCH031：一个文件 ALTER 多张表，失败时回滚粒度过大。
// 只统计 ALTER：初始化脚本里连续 CREATE 多张表是正常写法。
func (e *schemaEngine) checkMultiTableAlterFile() {
	files := []string{}
	for file := range e.model.AlterTables {
		files = append(files, file)
	}
	sort.Strings(files)
	for _, file := range files {
		tables := keysOfBool(e.model.AlterTables[file])
		if len(tables) < multiTableAlterThreshold {
			continue
		}
		shown := tables
		more := ""
		if len(shown) > 6 {
			shown, more = shown[:6], fmt.Sprintf(" 等 %d 张表", len(tables))
		}
		e.add("ARCH031", fmt.Sprintf("文件 %s 对 %s%s 做结构变更，回滚粒度过大", file, strings.Join(shown, "、"), more),
			schemaRuleIndex["ARCH031"].Advice, nil, []string{file},
			map[string]any{"file": file, "tables": tables, "threshold": multiTableAlterThreshold})
	}
}

func keysOfBool(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k, v := range m {
		if v {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// ---------------- 关系完整性 ARCH025–028

func (e *schemaEngine) checkRelations() {
	// ARCH025：外键目标表不在批次内
	for _, ref := range e.model.Refs {
		if _, ok := e.model.Tables[ref.ToTable]; !ok {
			e.add("ARCH025", fmt.Sprintf("外键 %s.%s 指向批次内不存在的表 %s", ref.FromTable, ref.FromColumns, ref.ToTable),
				schemaRuleIndex["ARCH025"].Advice, []string{ref.FromTable}, []string{ref.SourceFile},
				map[string]any{"from": ref.FromTable, "to": ref.ToTable})
		}
	}

	// ARCH026：隐式引用 xxx_id 无 FK 也无索引
	for name, t := range e.model.Tables {
		for _, c := range t.Columns {
			col := strings.ToLower(c.Name)
			if !strings.HasSuffix(col, "_id") || col == "id" {
				continue
			}
			if refExists(e.model.Refs, name, col) {
				continue
			}
			// ARCH023 已经按真实谓词建议过给这一列建索引，不再按命名重复扣分。
			if e.hot[name+"|"+col] {
				continue
			}
			// 隐式关联列通常出现在 JOIN 等值条件里：只有作为索引首列才用得上。
			if !indexLeading(e.model.servingIndexes(name), name, col) {
				e.add("ARCH026", fmt.Sprintf("隐式引用列 %s.%s 无外键，也没有以它开头的索引", t.QualifiedName, c.Name),
					schemaRuleIndex["ARCH026"].Advice, []string{name}, []string{t.SourceFile},
					map[string]any{"table": name, "column": col})
			}
		}
	}

	// ARCH027：循环外键（DFS 邻接表）
	e.detectCycleFK()

	// ARCH028：CASCADE 风险
	for _, ref := range e.model.Refs {
		if strings.EqualFold(ref.OnDelete, "CASCADE") {
			e.add("ARCH028", fmt.Sprintf("外键 %s.%s ON DELETE CASCADE，级联删除影响范围需确认", ref.FromTable, ref.FromColumns),
				schemaRuleIndex["ARCH028"].Advice, []string{ref.FromTable}, []string{ref.SourceFile},
				map[string]any{"table": ref.FromTable, "column": ref.FromColumns})
		}
	}
}

func refExists(refs []Reference, table, col string) bool {
	for _, r := range refs {
		if strings.EqualFold(r.FromTable, table) && strings.EqualFold(r.FromColumns, col) {
			return true
		}
	}
	return false
}

func (e *schemaEngine) detectCycleFK() {
	graph := map[string][]string{}
	for _, r := range e.model.Refs {
		if r.Kind == "FK" {
			graph[r.FromTable] = append(graph[r.FromTable], r.ToTable)
		}
	}
	state := map[string]int{} // 0 unvisited,1 visiting,2 done
	var dfs func(node string) bool
	dfs = func(node string) bool {
		state[node] = 1
		for _, next := range graph[node] {
			if state[next] == 1 && next != node { // 自引用外键（parent_id → 本表）是树形结构的常规写法，不是循环依赖
				return true
			}
			if state[next] == 0 && dfs(next) {
				return true
			}
		}
		state[node] = 2
		return false
	}
	for node := range graph {
		if state[node] == 0 && dfs(node) {
			e.add("ARCH027", "外键关系存在循环依赖",
				schemaRuleIndex["ARCH027"].Advice, nil, nil, nil)
			return
		}
	}
}

// ---------------- 迁移与演进安全 ARCH029–032

func (e *schemaEngine) checkMigration() {
	// ARCH029：新增 NOT NULL 列无默认值。
	// 只判 ALTER ADD/MODIFY/CHANGE 引入的列：CREATE TABLE 的 NOT NULL 列
	// 本就没有存量数据（表是新建的），报「存量数据无法填充」属于误报；
	// 主键/自增/IDENTITY 列也豁免。
	for name, t := range e.model.Tables {
		for _, c := range t.Columns {
			if !c.AddedByAlter {
				continue
			}
			if c.Nullable || c.Default != "" || c.AutoIncrement || c.Identity || pkMember(t, c.Name) {
				continue
			}
			e.add("ARCH029", fmt.Sprintf("列 %s.%s 为 NOT NULL 且无默认值，存量数据无法填充", t.QualifiedName, c.Name),
				schemaRuleIndex["ARCH029"].Advice, []string{name}, []string{t.SourceFile},
				map[string]any{"table": name, "column": c.Name})
		}
	}

	// ARCH032：重复 CREATE TABLE（无 IF NOT EXISTS 守卫由调用方在词法层近似；
	// 这里按同一表名被多次登记为 CREATE 判定）。
	for key, srcs := range e.model.seenCreate {
		if len(srcs) > 1 {
			var files []string
			for _, s := range srcs {
				files = append(files, s.File)
			}
			e.add("ARCH032", fmt.Sprintf("表 %s 在 %d 个脚本中重复定义", key, len(srcs)),
				schemaRuleIndex["ARCH032"].Advice, []string{key}, files,
				map[string]any{"table": key, "files": files})
		}
	}
}

// ---------------- 去重 / 上限 / 排序 / 建议聚合

// dedupeAndCap 去重、定序并按规则截断。
// 发现项大多来自 map 遍历，插入顺序本身不确定：先按（严重度、规则、表、消息）
// 排成全序，再去重和截断，同一份模型每次跑出的结果才可比。
// 被上限截掉的条数记进 e.truncated，供报告标注「另有 N 条」。
func (e *schemaEngine) dedupeAndCap(perRule int) {
	sort.SliceStable(e.findings, func(i, j int) bool {
		a, b := e.findings[i], e.findings[j]
		if ri, rj := severityRank[a.Severity], severityRank[b.Severity]; ri != rj {
			return ri > rj
		}
		if a.RuleID != b.RuleID {
			return a.RuleID < b.RuleID
		}
		if s := strings.Compare(strings.Join(a.Tables, ","), strings.Join(b.Tables, ",")); s != 0 {
			return s < 0
		}
		return a.Message < b.Message
	})
	seen := map[string]struct{}{}
	out := make([]SchemaFinding, 0, len(e.findings))
	count := map[string]int{}
	for _, f := range e.findings {
		key := f.RuleID + "|" + strings.Join(f.Tables, ",") + "|" + strings.Join(f.Files, ",") + "|" + f.Message
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		count[f.RuleID]++
		if count[f.RuleID] > perRule {
			if e.truncated == nil {
				e.truncated = map[string]int{}
			}
			e.truncated[f.RuleID]++
			continue
		}
		out = append(out, f)
	}
	e.findings = out
}

func sortFindings(fs []SchemaFinding) {
	sort.SliceStable(fs, func(i, j int) bool {
		ri, rj := severityRank[fs[i].Severity], severityRank[fs[j].Severity]
		if ri != rj {
			return ri > rj
		}
		return fs[i].RuleID < fs[j].RuleID
	})
}

func modelTableList(m *SchemaModel) []TableDef {
	out := make([]TableDef, 0, len(m.Tables))
	for _, t := range m.Tables {
		out = append(out, *t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// buildSuggestions 按表聚合建议卡，关联规则与最佳实践。
func (e *schemaEngine) buildSuggestions() []SchemaSuggest {
	byTable := map[string][]SchemaFinding{}
	for _, f := range e.findings {
		if len(f.Tables) == 0 {
			continue
		}
		for _, t := range f.Tables {
			byTable[t] = append(byTable[t], f)
		}
	}
	out := []SchemaSuggest{}
	for table, fs := range byTable {
		ruleIDs := map[string]bool{}
		practiceIDs := map[string]bool{}
		var files []string
		var msgs []string
		for _, f := range fs {
			ruleIDs[f.RuleID] = true
			for _, p := range f.PracticeIDs {
				practiceIDs[p] = true
			}
			files = append(files, f.Files...)
			msgs = append(msgs, f.Message)
		}
		sg := SchemaSuggest{
			Table:   table,
			Title:   fmt.Sprintf("表 %s 优化建议", table),
			Message: strings.Join(msgs, "；"),
			Advice:  fs[0].Advice,
			Files:   dedupStrings(files),
		}
		for r := range ruleIDs {
			sg.RuleIDs = append(sg.RuleIDs, r)
		}
		for p := range practiceIDs {
			sg.PracticeIDs = append(sg.PracticeIDs, p)
		}
		sort.Strings(sg.RuleIDs)
		sort.Strings(sg.PracticeIDs)
		// 关联最佳实践的正反 DDL 片段
		if p := firstPractice(fs[0].PracticeIDs); p != nil {
			sg.GoodSQL = p.GoodSQL
			sg.BadSQL = p.BadSQL
		}
		out = append(out, sg)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Table < out[j].Table })
	return out
}

func firstPractice(ids []string) *Practice {
	for _, id := range ids {
		for i := range practiceCatalog {
			if practiceCatalog[i].ID == id {
				return &practiceCatalog[i]
			}
		}
	}
	return nil
}

func dedupStrings(in []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, s := range in {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func keysOf(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ---------------- 评分（独立，不改动六维质量分）

// scoreSchema 复用 v0.1.32 同规则递减计分：首次全额、其后 25%、单规则封顶 2×。
func scoreSchema(fs []SchemaFinding) (int, string, string) {
	seen := map[string]int{}
	acc := map[string]float64{}
	total := 0.0
	level := "pass"
	for _, f := range fs {
		if severityRank[f.Severity] > severityRank[level] {
			level = f.Severity
		}
		w := float64(severityWeight[f.Severity])
		add := w
		if seen[f.RuleID] > 0 {
			add = w * 0.25
		}
		cap := 2 * w
		if acc[f.RuleID]+add > cap {
			add = cap - acc[f.RuleID]
		}
		if add < 0 {
			add = 0
		}
		acc[f.RuleID] += add
		total += add
		seen[f.RuleID]++
	}
	score := 100 - int(math.Round(total))
	if score < 0 {
		score = 0
	}
	if len(fs) > 0 && level == "pass" {
		level = "info"
	}
	grade, label, _ := gradeOf(score, level)
	return score, grade, label
}

// ---------------- 命名与保留字

func snakeCase(s string) bool {
	for _, r := range s {
		if r >= 'A' && r <= 'Z' {
			return false
		}
	}
	return true
}

var reservedWords = map[string]bool{
	"order": true, "group": true, "user": true, "select": true, "from": true,
	"table": true, "index": true, "key": true, "primary": true, "foreign": true,
	"default": true, "check": true, "unique": true, "column": true, "view": true,
	"schema": true, "database": true, "grant": true, "references": true, "where": true,
}

func isReservedWord(name string) bool {
	return reservedWords[strings.ToLower(name)]
}
