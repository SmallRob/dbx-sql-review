package main

// SQL 执行计划解析（0.1.28）
//
// 目标：在不执行被评审 SQL 的前提下，把「已经存在的计划制品」解析成操作符树，
// 供计划形态规则与 UI 只读视图使用。三条硬边界：
//  1. 只解析制品，不复刻优化器：计划里没有的行数/成本/索引一律留空；
//  2. 制品只在内存解析，不落盘、不进审计、不上报；
//  3. 防御性上限：10 MiB、5000 个操作符、15 万个 XML 元素；拒绝 DTD/ENTITY。
//
// 支持格式：SQL Server ShowPlan XML、MySQL EXPLAIN FORMAT=JSON、MySQL 传统表格式
// EXPLAIN（含边框/制表符/EXPLAIN ANALYZE）、PostgreSQL EXPLAIN 文本、SQLite
// EXPLAIN QUERY PLAN 行式文本。启发式结构推断在 plan_rules.go。

import (
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

const (
	planMaxArtifactBytes = 10 << 20
	planMaxNodes         = 5000
	planMaxElements      = 150000
	planMaxDepth         = 64
	planMaxPredicateRune = 240
	showPlanNamespace    = "http://schemas.microsoft.com/sqlserver/2004/07/showplan"
)

// PlanStatement 一条语句的解析结果。
type PlanStatement struct {
	Text      string      `json:"text,omitempty"`
	Type      string      `json:"type,omitempty"` // SELECT / INSERT / UPDATE / DELETE ...
	Roots     []*PlanNode `json:"roots"`
	TotalCost *float64    `json:"totalCost,omitempty"` // StatementSubTreeCost / query_cost
	Source    string      `json:"source"`              // showplan-xml / explain-json / query-plan / inferred
	Truncated bool        `json:"truncated,omitempty"`
	HasLimit  bool        `json:"hasLimit,omitempty"`
	NodeCount int         `json:"nodeCount"`
	// Line / StmtIndex 在对回 SQL 语句后填充，便于 finding 定位。
	Line      int `json:"line,omitempty"`
	StmtIndex int `json:"stmtIndex,omitempty"`

	// Nodes 是扁平操作符列表，规则遍历用；序列化只给 roots，避免树+列表双份体积。
	Nodes []*PlanNode `json:"-"`
}

// PlanNode 计划树中的一个操作符。
type PlanNode struct {
	Operator     string      `json:"operator"`
	LogicalOp    string      `json:"logicalOp,omitempty"`
	PhysicalOp   string      `json:"physicalOp,omitempty"`
	Table        string      `json:"table,omitempty"`
	Index        string      `json:"index,omitempty"`
	EstRows      *float64    `json:"estRows,omitempty"`
	ActualRows   *float64    `json:"actualRows,omitempty"`
	SubtreeCost  *float64    `json:"subtreeCost,omitempty"`
	OperatorCost *float64    `json:"operatorCost,omitempty"` // 分摊后的独占成本
	CostPct      *float64    `json:"costPct,omitempty"`
	Predicate    string      `json:"predicate,omitempty"`
	Children     []*PlanNode `json:"children"`
	// Threads 是运行时计数器覆盖的线程数；并行计划的实际行数按线程分行给出。
	Threads int `json:"threads,omitempty"`

	parent *PlanNode

	// 运行时行数暂存：Thread="0" 是协调线程（常为汇总行），Thread="1..N" 是工作线程。
	rtThread0 *float64
	rtPartSum float64
	rtParts   int
}

// ParsePlanArtifact 按 format（auto/xml/json/text）解析计划制品，返回按语句分组的树。
// inferred 不走这里：它由分析器基于 SQL 结构生成，没有制品可解析。
func ParsePlanArtifact(raw, format string) ([]*PlanStatement, error) {
	body := strings.TrimSpace(strings.TrimPrefix(raw, "\uFEFF"))
	if body == "" {
		return nil, errors.New("计划制品为空")
	}
	if len(body) > planMaxArtifactBytes {
		return nil, fmt.Errorf("计划制品超过 %d MiB 上限", planMaxArtifactBytes>>20)
	}
	f := strings.ToLower(strings.TrimSpace(format))
	if f == "" || f == "auto" {
		f = detectPlanFormat(body)
	}
	switch f {
	case "xml", "showplan", "showplan-xml":
		return parseShowPlanXML(body)
	case "json", "explain-json":
		ps, err := parseMySQLExplainJSON(body)
		if err != nil {
			return nil, err
		}
		return []*PlanStatement{ps}, nil
	case "table", "explain-table", "mysql-table":
		return parseMySQLExplainTable(body)
	case "pg", "postgres", "postgresql", "explain-text":
		return parsePostgresExplainText(body)
	case "text", "query-plan", "sqlite", "sqlite-query-plan":
		return parseQueryPlanRows(body)
	case "inferred":
		return nil, errors.New("inferred 计划由分析器生成，请留空 planArtifact")
	default:
		return nil, fmt.Errorf("不支持的计划格式：%s（可用 auto / xml / json / table / postgres / text / inferred）", format)
	}
}

func detectPlanFormat(body string) string {
	switch {
	case strings.HasPrefix(body, "<"):
		return "xml"
	case strings.HasPrefix(body, "{"), strings.HasPrefix(body, "["):
		return "json"
	case looksLikePostgresPlan(body):
		return "postgres"
	case looksLikeMySQLExplainTable(body):
		return "table"
	default:
		return "text"
	}
}

// ---------------------------------------------------------------- ShowPlan XML

func parseShowPlanXML(raw string) ([]*PlanStatement, error) {
	lower := strings.ToLower(raw)
	if strings.Contains(lower, "<!doctype") || strings.Contains(lower, "<!entity") {
		return nil, errors.New("计划 XML 含 DTD/ENTITY 声明，已拒绝解析")
	}

	dec := xml.NewDecoder(strings.NewReader(raw))
	dec.Strict = true

	type openStmt struct {
		name    string
		ps      *PlanStatement
		relBase int
	}
	var (
		stmts      []*PlanStatement
		stmtStack  []openStmt
		relStack   []*PlanNode // 与 RelOp 嵌套深度对齐；nil 表示该层因上限被跳过
		rootOK     bool
		elementCnt int
		nodeTotal  int
	)

	closeStmt := func(o openStmt) {
		if o.ps.NodeCount == 0 {
			o.ps.NodeCount = len(o.ps.Nodes)
		}
		finalizeRuntimeRows(o.ps)
		calculateOperatorCosts(o.ps)
		if strings.TrimSpace(o.ps.Text) != "" || len(o.ps.Roots) > 0 {
			stmts = append(stmts, o.ps)
		}
	}

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("XML 解析失败：%w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			elementCnt++
			if elementCnt > planMaxElements {
				return nil, fmt.Errorf("XML 元素数超过 %d 上限", planMaxElements)
			}
			local := t.Name.Local
			if !rootOK {
				rootOK = true
				if local != "ShowPlanXML" {
					return nil, fmt.Errorf("不是 SQL Server ShowPlan XML：根元素为 <%s>", local)
				}
				if t.Name.Space != "" && t.Name.Space != showPlanNamespace {
					return nil, fmt.Errorf("未知 ShowPlan 命名空间：%s", t.Name.Space)
				}
			}

			if isShowPlanStatement(local, t) {
				ps := &PlanStatement{
					Text:   cleanPlanText(xmlAttr(t, "StatementText")),
					Type:   strings.ToUpper(xmlAttr(t, "StatementType")),
					Source: "showplan-xml",
					Roots:  []*PlanNode{},
					Nodes:  []*PlanNode{},
				}
				if v, ok := planNum(xmlAttr(t, "StatementSubTreeCost")); ok {
					ps.TotalCost = &v
				}
				stmtStack = append(stmtStack, openStmt{name: local, ps: ps, relBase: len(relStack)})
				continue
			}

			switch local {
			case "RelOp":
				var parent *PlanNode
				var cur *PlanStatement
				base := 0
				if len(stmtStack) > 0 {
					cur = stmtStack[len(stmtStack)-1].ps
					base = stmtStack[len(stmtStack)-1].relBase
				}
				for i := len(relStack) - 1; i >= base; i-- {
					if relStack[i] != nil {
						parent = relStack[i]
						break
					}
				}
				if cur == nil || nodeTotal >= planMaxNodes {
					if cur != nil {
						cur.Truncated = true
					}
					relStack = append(relStack, nil)
					continue
				}
				op := xmlAttr(t, "PhysicalOp")
				if op == "" {
					op = xmlAttr(t, "LogicalOp")
				}
				if op == "" {
					op = "Operator"
				}
				n := &PlanNode{
					Operator:   op,
					PhysicalOp: xmlAttr(t, "PhysicalOp"),
					LogicalOp:  xmlAttr(t, "LogicalOp"),
					Children:   []*PlanNode{},
					parent:     parent,
				}
				if v, ok := planNum(xmlAttr(t, "EstimateRows")); ok {
					n.EstRows = &v
				}
				if v, ok := planNum(xmlAttr(t, "EstimateTotalSubtreeCost")); ok {
					n.SubtreeCost = &v
				}
				if parent != nil {
					parent.Children = append(parent.Children, n)
				} else {
					cur.Roots = append(cur.Roots, n)
				}
				cur.Nodes = append(cur.Nodes, n)
				nodeTotal++
				cur.NodeCount = len(cur.Nodes)
				if strings.Contains(strings.ToLower(op), "top") {
					cur.HasLimit = true
				}
				relStack = append(relStack, n)

			case "RunTimeCountersPerThread":
				if n := topRelNode(relStack); n != nil {
					v, ok := planNum(xmlAttr(t, "ActualRows"))
					if !ok {
						break
					}
					if strings.TrimSpace(xmlAttr(t, "Thread")) == "0" {
						c := v
						n.rtThread0 = &c
						break
					}
					n.rtPartSum += v
					n.rtParts++
				}

			case "Object":
				if n := topRelNode(relStack); n != nil {
					if tbl := showPlanObjectName(t); tbl != "" && n.Table == "" {
						n.Table = tbl
					}
					if idx := cleanPlanObjectName(xmlAttr(t, "Index")); idx != "" && n.Index == "" {
						n.Index = idx
					}
				}

			case "ScalarOperator":
				if n := topRelNode(relStack); n != nil && n.Predicate == "" {
					if s := xmlAttr(t, "ScalarString"); strings.TrimSpace(s) != "" {
						n.Predicate = truncStr(strings.TrimSpace(s), planMaxPredicateRune)
					}
				}
			}

		case xml.EndElement:
			local := t.Name.Local
			if len(stmtStack) > 0 && local == stmtStack[len(stmtStack)-1].name {
				o := stmtStack[len(stmtStack)-1]
				stmtStack = stmtStack[:len(stmtStack)-1]
				if len(relStack) > o.relBase {
					relStack = relStack[:o.relBase]
				}
				closeStmt(o)
				continue
			}
			if local == "RelOp" && len(relStack) > 0 {
				relStack = relStack[:len(relStack)-1]
			}
		}
	}

	for len(stmtStack) > 0 {
		o := stmtStack[len(stmtStack)-1]
		stmtStack = stmtStack[:len(stmtStack)-1]
		closeStmt(o)
	}
	if len(stmts) == 0 {
		return nil, errors.New("没有找到 Stmt 节点，可能不是 ShowPlan XML")
	}
	return stmts, nil
}

func isShowPlanStatement(local string, se xml.StartElement) bool {
	if !strings.HasPrefix(local, "Stmt") {
		return false
	}
	if xmlAttr(se, "StatementText") != "" {
		return true
	}
	return local == "StmtSimple" || local == "StmtCursor" || local == "StmtReceiveCursor"
}

func xmlAttr(se xml.StartElement, name string) string {
	for _, a := range se.Attr {
		if strings.EqualFold(a.Name.Local, name) {
			return a.Value
		}
	}
	return ""
}

func topRelNode(relStack []*PlanNode) *PlanNode {
	for i := len(relStack) - 1; i >= 0; i-- {
		if relStack[i] != nil {
			return relStack[i]
		}
	}
	return nil
}

func cleanPlanObjectName(s string) string {
	s = strings.TrimSpace(s)
	s = strings.NewReplacer("[", "", "]", "").Replace(s)
	return strings.Trim(s, "`\"' ")
}

// showPlanObjectName 把 <Object Database Schema Table> 拼成 db.schema.table；
// 只有 Table 时退回表名，不补猜库/模式。
func showPlanObjectName(se xml.StartElement) string {
	table := cleanPlanObjectName(xmlAttr(se, "Table"))
	if table == "" {
		return ""
	}
	var parts []string
	for _, attr := range []string{"Database", "Schema"} {
		if v := cleanPlanObjectName(xmlAttr(se, attr)); v != "" {
			parts = append(parts, v)
		}
	}
	parts = append(parts, table)
	return strings.Join(parts, ".")
}

func cleanPlanText(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 4000 {
		return truncStr(s, 4000)
	}
	return s
}

// finalizeRuntimeRows 结算运行时实际行数。并行计划会为每个线程各写一条
// RunTimeCountersPerThread，同时可能保留一条 Thread="0" 的汇总行；两者都累加会
// 把行数翻倍，因此有工作线程分行时只取分行之和，否则取协调线程那条。
func finalizeRuntimeRows(ps *PlanStatement) {
	for _, n := range ps.Nodes {
		switch {
		case n.rtParts > 0:
			v := n.rtPartSum
			n.ActualRows = &v
			n.Threads = n.rtParts
		case n.rtThread0 != nil:
			v := *n.rtThread0
			n.ActualRows = &v
			n.Threads = 1
		}
		n.rtThread0, n.rtPartSum, n.rtParts = nil, 0, 0
	}
}

// calculateOperatorCosts 按 SQL Server 子树累计成本分摊：
// 单操作成本 = 子树成本 − Σ 直接子节点子树成本；缺值/负值/不一致一律留空。
func calculateOperatorCosts(ps *PlanStatement) {
	total := ps.TotalCost
	if total == nil && len(ps.Roots) == 1 && ps.Roots[0].SubtreeCost != nil {
		total = ps.Roots[0].SubtreeCost
		ps.TotalCost = total
	}
	for _, n := range ps.Nodes {
		if n.SubtreeCost == nil {
			continue
		}
		sum, ok := 0.0, true
		for _, c := range n.Children {
			if c.SubtreeCost == nil {
				ok = false
				break
			}
			sum += *c.SubtreeCost
		}
		if !ok {
			continue
		}
		op := *n.SubtreeCost - sum
		if op < -1e-6 {
			continue // 父子成本不一致：不臆造
		}
		if op < 0 {
			op = 0
		}
		n.OperatorCost = &op
		if total != nil && *total > 0 {
			pct := op / *total * 100
			n.CostPct = &pct
		}
	}
}

// ---------------------------------------------------------------- MySQL EXPLAIN JSON

func parseMySQLExplainJSON(raw string) (*PlanStatement, error) {
	var doc map[string]any
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("EXPLAIN JSON 解析失败：%w", err)
	}
	return parseMySQLExplainDoc(doc)
}

func parseMySQLExplainDoc(doc map[string]any) (*PlanStatement, error) {
	qb, ok := doc["query_block"].(map[string]any)
	if !ok {
		return nil, errors.New("缺少 query_block，不是 MySQL EXPLAIN FORMAT=JSON")
	}
	b := &mysqlPlanBuilder{ps: &PlanStatement{
		Type: "SELECT", Source: "explain-json", Roots: []*PlanNode{}, Nodes: []*PlanNode{},
	}}
	root := b.block(qb, 0)
	if root == nil {
		return nil, errors.New("query_block 中没有可解析的节点")
	}
	b.ps.Roots = []*PlanNode{root}
	b.ps.NodeCount = len(b.ps.Nodes)
	if b.ps.TotalCost != nil && *b.ps.TotalCost > 0 {
		for _, n := range b.ps.Nodes {
			if n.OperatorCost != nil && n.CostPct == nil {
				pct := *n.OperatorCost / *b.ps.TotalCost * 100
				n.CostPct = &pct
			}
		}
	}
	return b.ps, nil
}

type mysqlPlanBuilder struct {
	ps *PlanStatement
}

func (b *mysqlPlanBuilder) newNode(op string) *PlanNode {
	if len(b.ps.Nodes) >= planMaxNodes {
		b.ps.Truncated = true
		return nil
	}
	n := &PlanNode{Operator: op, LogicalOp: op, PhysicalOp: op, Children: []*PlanNode{}}
	b.ps.Nodes = append(b.ps.Nodes, n)
	b.ps.NodeCount = len(b.ps.Nodes)
	return n
}

func (b *mysqlPlanBuilder) addChild(parent, child *PlanNode) {
	if parent == nil || child == nil {
		return
	}
	child.parent = parent
	parent.Children = append(parent.Children, child)
}

func (b *mysqlPlanBuilder) block(qb map[string]any, depth int) *PlanNode {
	if depth > planMaxDepth {
		b.ps.Truncated = true
		return nil
	}
	n := b.newNode("SELECT")
	if n == nil {
		return nil
	}
	// 只有顶层 query_block 的 query_cost 才是整条语句的总成本；
	// 内层子查询块的成本是它自己的，不能覆盖外层，否则成本占比会按子查询规模放大。
	// 顶层缺 cost_info 时才退用第一个能拿到的 query_cost。
	if ci, ok := qb["cost_info"].(map[string]any); ok {
		if v, ok := planNum(ci["query_cost"]); ok && (depth == 0 || b.ps.TotalCost == nil) {
			b.ps.TotalCost = &v
		}
	}
	b.attachChildren(n, qb, depth+1)
	return n
}

// attachChildren 按固定键序展开 MySQL EXPLAIN JSON 的嵌套结构。
func (b *mysqlPlanBuilder) attachChildren(parent *PlanNode, m map[string]any, depth int) {
	if parent == nil || m == nil {
		return
	}
	if depth > planMaxDepth {
		b.ps.Truncated = true
		return
	}
	keys := []string{
		"nested_loop", "table", "ordering_operation", "grouping_operation",
		"duplicates_removal", "having", "union_result", "materialized_from_subquery",
		"query_block", "subqueries", "attached_subqueries", "optimized_away_subqueries", "limit",
	}
	for _, k := range keys {
		v, ok := m[k]
		if !ok {
			continue
		}
		switch k {
		case "table":
			if tm, ok := v.(map[string]any); ok {
				b.addChild(parent, b.tableNode(tm, depth+1))
			}
		case "nested_loop":
			arr, ok := v.([]any)
			if !ok {
				break
			}
			j := b.newNode("Nested Loop")
			if j == nil {
				break
			}
			j.LogicalOp = "Join"
			b.addChild(parent, j)
			for _, el := range arr {
				if em, ok := el.(map[string]any); ok {
					b.attachChildren(j, em, depth+1)
				}
			}
		case "ordering_operation":
			tm, _ := v.(map[string]any)
			op := "Order"
			if planBool(tm["using_filesort"]) {
				op = "Sort"
			}
			n := b.newNode(op)
			if n == nil {
				break
			}
			b.addChild(parent, n)
			b.attachChildren(n, tm, depth+1)
		case "grouping_operation":
			tm, _ := v.(map[string]any)
			n := b.newNode("Aggregate")
			if n == nil {
				break
			}
			b.addChild(parent, n)
			b.attachChildren(n, tm, depth+1)
		case "duplicates_removal":
			tm, _ := v.(map[string]any)
			n := b.newNode("Distinct")
			if n == nil {
				break
			}
			b.addChild(parent, n)
			b.attachChildren(n, tm, depth+1)
		case "having":
			tm, _ := v.(map[string]any)
			n := b.newNode("Filter")
			if n == nil {
				break
			}
			b.addChild(parent, n)
			b.attachChildren(n, tm, depth+1)
		case "union_result":
			tm, _ := v.(map[string]any)
			n := b.newNode("Union")
			if n == nil {
				break
			}
			b.addChild(parent, n)
			if arr, ok := tm["query_specifications"].([]any); ok {
				for _, el := range arr {
					if em, ok := el.(map[string]any); ok {
						b.attachChildren(n, em, depth+1)
					}
				}
			}
		case "materialized_from_subquery":
			tm, _ := v.(map[string]any)
			n := b.newNode("Materialize")
			if n == nil {
				break
			}
			b.addChild(parent, n)
			b.attachChildren(n, tm, depth+1)
		case "query_block":
			if qb, ok := v.(map[string]any); ok {
				b.addChild(parent, b.block(qb, depth+1))
			}
		case "subqueries", "attached_subqueries", "optimized_away_subqueries":
			arr, ok := v.([]any)
			if !ok {
				break
			}
			n := b.newNode("Subquery")
			if n == nil {
				break
			}
			b.addChild(parent, n)
			for _, el := range arr {
				if em, ok := el.(map[string]any); ok {
					b.attachChildren(n, em, depth+1)
				}
			}
		case "limit":
			n := b.newNode("Limit")
			if n == nil {
				break
			}
			b.ps.HasLimit = true
			b.addChild(parent, n)
		}
	}
}

func (b *mysqlPlanBuilder) tableNode(t map[string]any, depth int) *PlanNode {
	at := strings.ToLower(planStr(t["access_type"]))
	op, logical := "Table Access", "Table Access"
	switch at {
	case "all":
		op, logical = "Table Scan", "Table Scan"
	case "index":
		op, logical = "Index Scan", "Index Scan"
	case "range", "ref", "eq_ref", "const", "system", "ref_or_null",
		"unique_subquery", "index_subquery":
		op, logical = "Index Seek", "Index Seek"
	case "index_merge":
		op, logical = "Index Merge", "Index Merge"
	case "fulltext":
		op, logical = "Full Text", "Full Text"
	}
	n := b.newNode(op)
	if n == nil {
		return nil
	}
	n.LogicalOp, n.PhysicalOp = logical, op
	n.Table = planStr(t["table_name"])
	if k := planStr(t["key"]); k != "" {
		n.Index = k
	}
	if v, ok := planNum(t["rows_examined_per_scan"]); ok {
		n.EstRows = &v
	} else if v, ok := planNum(t["rows_produced_per_join"]); ok {
		n.EstRows = &v
	}
	if s := planStr(t["attached_condition"]); s != "" {
		n.Predicate = truncStr(s, planMaxPredicateRune)
	} else if s := planStr(t["index_condition"]); s != "" {
		n.Predicate = truncStr(s, planMaxPredicateRune)
	}
	if ci, ok := t["cost_info"].(map[string]any); ok {
		read, _ := planNum(ci["read_cost"])
		eval, _ := planNum(ci["eval_cost"])
		if read > 0 || eval > 0 {
			opCost := read + eval
			n.OperatorCost = &opCost
		}
	}
	b.attachChildren(n, t, depth+1)
	return n
}

// ---------------------------------------------------------------- SQLite QUERY PLAN

func parseQueryPlanRows(raw string) ([]*PlanStatement, error) {
	type row struct {
		id, parent string
		node       *PlanNode
	}
	var rows []row
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if line == "" {
			continue
		}
		parts := strings.Split(line, "|")
		if len(parts) < 4 {
			continue
		}
		id, parent := strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
		if !isDigits(id) || !isDigits(parent) {
			continue
		}
		detail := strings.TrimSpace(strings.Join(parts[3:], "|"))
		n := queryPlanDetailNode(detail)
		if n == nil {
			continue
		}
		rows = append(rows, row{id: id, parent: parent, node: n})
	}
	if len(rows) == 0 {
		return nil, errors.New("未识别到 EXPLAIN QUERY PLAN 行（应为 id|parent|notused|detail）")
	}

	ps := &PlanStatement{
		Source: "query-plan", Roots: []*PlanNode{}, Nodes: []*PlanNode{},
	}
	index := map[string]*PlanNode{}
	for _, r := range rows {
		index[r.id] = r.node
	}
	for _, r := range rows {
		ps.Nodes = append(ps.Nodes, r.node)
		if r.parent != "0" {
			if p, ok := index[r.parent]; ok {
				r.node.parent = p
				p.Children = append(p.Children, r.node)
				continue
			}
		}
		ps.Roots = append(ps.Roots, r.node)
	}
	ps.NodeCount = len(ps.Nodes)
	// 计划树根的操作符通常就是整条语句的形态；没有文本可对回 SQL，交给上层按顺序绑定。
	return []*PlanStatement{ps}, nil
}

func queryPlanDetailNode(detail string) *PlanNode {
	up := strings.ToUpper(strings.TrimSpace(detail))
	n := &PlanNode{Children: []*PlanNode{}, Predicate: truncStr(detail, planMaxPredicateRune)}
	switch {
	case strings.HasPrefix(up, "SCAN "):
		n.Operator, n.LogicalOp, n.PhysicalOp = "Table Scan", "Table Scan", "Table Scan"
		n.Table = queryPlanTable(detail[5:])
	case strings.HasPrefix(up, "SEARCH "):
		n.Operator, n.LogicalOp, n.PhysicalOp = "Index Seek", "Index Seek", "Index Seek"
		rest := strings.TrimSpace(detail[7:])
		n.Table = queryPlanTable(rest)
		n.Index = queryPlanIndex(rest)
	case strings.Contains(up, "TEMP B-TREE FOR ORDER BY"):
		n.Operator, n.LogicalOp, n.PhysicalOp = "Sort", "Sort", "Sort"
	case strings.Contains(up, "TEMP B-TREE FOR GROUP BY"):
		n.Operator, n.LogicalOp, n.PhysicalOp = "Aggregate", "Aggregate", "Aggregate"
	case strings.Contains(up, "TEMP B-TREE FOR DISTINCT"):
		n.Operator, n.LogicalOp, n.PhysicalOp = "Distinct", "Distinct", "Distinct"
	case strings.HasPrefix(up, "CO-ROUTINE"):
		n.Operator, n.LogicalOp, n.PhysicalOp = "Subquery", "Subquery", "Subquery"
	case strings.HasPrefix(up, "MATERIALIZE"):
		n.Operator, n.LogicalOp, n.PhysicalOp = "Materialize", "Materialize", "Materialize"
	case strings.HasPrefix(up, "MULTI-INDEX OR"):
		n.Operator, n.LogicalOp, n.PhysicalOp = "Index Merge", "Index Merge", "Index Merge"
	case strings.HasPrefix(up, "BLOOM FILTER"):
		n.Operator, n.LogicalOp, n.PhysicalOp = "Filter", "Filter", "Filter"
	default:
		n.Operator, n.LogicalOp, n.PhysicalOp = "Operator", "Operator", "Operator"
	}
	return n
}

func queryPlanTable(rest string) string {
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return ""
	}
	return strings.Trim(fields[0], "`\"'()")
}

func queryPlanIndex(rest string) string {
	up := strings.ToUpper(rest)
	for _, mark := range []string{"USING COVERING INDEX ", "USING INDEX ", "USING INTEGER PRIMARY KEY"} {
		if i := strings.Index(up, mark); i >= 0 {
			tail := strings.TrimSpace(rest[i+len(mark):])
			if mark == "USING INTEGER PRIMARY KEY" {
				return "INTEGER PRIMARY KEY"
			}
			fields := strings.Fields(tail)
			if len(fields) > 0 {
				return strings.Trim(fields[0], "`\"'()")
			}
		}
	}
	return ""
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------- 格式嗅探

// looksLikePostgresPlan 判定 PostgreSQL 的 EXPLAIN 文本。cost= / actual time= /
// Seq Scan on 这些特征不会出现在 SQLite 的 id|parent|notused|detail 里。
func looksLikePostgresPlan(body string) bool {
	lower := strings.ToLower(body)
	for _, mark := range []string{"cost=", "actual time=", "seq scan on", "index scan on", "never executed"} {
		if strings.Contains(lower, mark) {
			return true
		}
	}
	return false
}

// looksLikeMySQLExplainTable 判定 MySQL 传统表格式 EXPLAIN：表头同时出现 table
// 与 select_type / type / est_rows 列。只看前 12 行，避免把 SQL 正文当表头。
func looksLikeMySQLExplainTable(body string) bool {
	seen := 0
	for _, line := range strings.Split(body, "\n") {
		if seen >= 12 {
			break
		}
		seen++
		m := explainHeaderCells(splitExplainRow(line))
		if _, ok := m["table"]; !ok {
			continue
		}
		if _, ok := m["select_type"]; ok {
			return true
		}
		if _, ok := m["type"]; ok {
			return true
		}
		if _, ok := m["est_rows"]; ok {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------- MySQL 表格式 EXPLAIN

// parseMySQLExplainTable 解析 MySQL / MariaDB 传统表格式 EXPLAIN，兼容 mysql
// 客户端的边框表格、-B 的制表符输出与粘贴后的空格对齐，也认 EXPLAIN ANALYZE
// 的 est_rows / actual_rows / filtered 列。表格式没有成本与 SQL 原文，
// 因此 TotalCost 留空，SQL048 不参与评分。
func parseMySQLExplainTable(raw string) ([]*PlanStatement, error) {
	rows := splitExplainRows(raw)
	hdr, cols := -1, map[string]int(nil)
	for i, cells := range rows {
		m := explainHeaderCells(cells)
		if _, ok := m["table"]; !ok {
			continue
		}
		_, hasSel := m["select_type"]
		_, hasType := m["type"]
		_, hasEst := m["est_rows"]
		if hasSel || hasType || hasEst {
			hdr, cols = i, m
			break
		}
	}
	if hdr < 0 {
		return nil, errors.New("未识别到 MySQL EXPLAIN 表头（需要 table 与 select_type/type 列）")
	}

	type qgroup struct {
		nodes    []*PlanNode
		filesort bool
		temp     bool
		root     *PlanNode
	}
	groups := map[string]*qgroup{}
	var order []string

	for _, cells := range rows[hdr+1:] {
		if len(cells) == 0 {
			continue
		}
		get := func(name string) string {
			if j, ok := cols[name]; ok && j < len(cells) {
				return cells[j]
			}
			return ""
		}
		tbl := cleanPlanObjectName(get("table"))
		if tbl == "" || strings.HasPrefix(strings.ToLower(tbl), "<") {
			continue // <derived2> / <subquery3> 一类的合成表，没有可命名的对象
		}
		id := get("id")
		if id == "" {
			id = "1"
		}
		g := groups[id]
		if g == nil {
			g = &qgroup{}
			groups[id] = g
			order = append(order, id)
		}
		if len(g.nodes) >= planMaxNodes {
			break
		}
		op, logical := mysqlAccessType(get("type"))
		n := &PlanNode{Operator: op, LogicalOp: logical, PhysicalOp: op, Table: tbl, Children: []*PlanNode{}}
		if k := cleanPlanObjectName(get("key")); k != "" {
			n.Index = k
		}
		if v, ok := planNum(get("rows")); ok && v > 0 {
			n.EstRows = &v
		}
		if v, ok := planNum(get("est_rows")); ok && v > 0 {
			n.EstRows = &v
		}
		if v, ok := planNum(get("actual_rows")); ok && v >= 0 {
			n.ActualRows = &v
			n.Threads = 1
		}
		extra := strings.ToLower(get("extra"))
		if strings.Contains(extra, "using filesort") {
			g.filesort = true
		}
		if strings.Contains(extra, "using temporary") {
			g.temp = true
		}
		if s := get("attached_condition"); s != "" {
			n.Predicate = truncStr(s, planMaxPredicateRune)
		}
		g.nodes = append(g.nodes, n)
	}
	if len(order) == 0 {
		return nil, errors.New("MySQL EXPLAIN 表格里没有可解析的行")
	}

	ps := &PlanStatement{Source: "explain-table", Type: "SELECT", Roots: []*PlanNode{}, Nodes: []*PlanNode{}}
	claim := func(n *PlanNode) bool {
		if len(ps.Nodes) >= planMaxNodes {
			ps.Truncated = true
			return false
		}
		ps.Nodes = append(ps.Nodes, n)
		ps.NodeCount = len(ps.Nodes)
		return true
	}
	for _, id := range order {
		g := groups[id]
		if len(g.nodes) == 0 {
			continue
		}
		var cur *PlanNode
		if len(g.nodes) > 1 {
			j := &PlanNode{Operator: "Nested Loop", LogicalOp: "Join", PhysicalOp: "Nested Loop", Children: []*PlanNode{}}
			if !claim(j) {
				continue
			}
			for _, c := range g.nodes {
				if claim(c) {
					linkPlanNode(j, c)
				}
			}
			cur = j
		} else {
			cur = g.nodes[0]
			if !claim(cur) {
				continue
			}
		}
		if g.temp {
			agg := &PlanNode{Operator: "Aggregate", LogicalOp: "Aggregate", PhysicalOp: "Aggregate", Children: []*PlanNode{}}
			if claim(agg) {
				linkPlanNode(agg, cur)
				cur = agg
			}
		}
		if g.filesort {
			sort := &PlanNode{Operator: "Sort", LogicalOp: "Sort", PhysicalOp: "Sort", Children: []*PlanNode{}}
			if claim(sort) {
				linkPlanNode(sort, cur)
				cur = sort
			}
		}
		g.root = cur
	}

	var outer *PlanNode
	for _, id := range order {
		if groups[id].root != nil {
			outer = groups[id].root
			break
		}
	}
	if outer == nil {
		return nil, errors.New("MySQL EXPLAIN 表格里没有可解析的表访问行")
	}
	ps.Roots = []*PlanNode{outer}
	for _, id := range order[1:] {
		g := groups[id]
		if g.root == nil || g.root == outer {
			continue
		}
		sub := &PlanNode{Operator: "Subquery", LogicalOp: "Subquery", PhysicalOp: "Subquery", Children: []*PlanNode{}}
		if claim(sub) {
			linkPlanNode(outer, sub)
			linkPlanNode(sub, g.root)
		}
	}
	return []*PlanStatement{ps}, nil
}

func mysqlAccessType(at string) (string, string) {
	switch strings.ToLower(strings.TrimSpace(at)) {
	case "all":
		return "Table Scan", "Table Scan"
	case "index":
		return "Index Scan", "Index Scan"
	case "range", "ref", "eq_ref", "const", "system", "ref_or_null",
		"unique_subquery", "index_subquery":
		return "Index Seek", "Index Seek"
	case "index_merge":
		return "Index Merge", "Index Merge"
	case "fulltext":
		return "Full Text", "Full Text"
	default:
		return "Table Access", "Table Access"
	}
}

// splitExplainRows 把表格式输出切成单元格：先去掉边框分隔行，再按竖线 / 制表符 /
// 连续空格三种分隔方式解析。
func splitExplainRows(raw string) [][]string {
	var rows [][]string
	for _, line := range strings.Split(raw, "\n") {
		s := strings.TrimSpace(strings.TrimRight(line, "\r"))
		if s == "" || isBorderOnlyRow(s) {
			continue
		}
		if cells := splitExplainRow(s); len(cells) > 0 {
			rows = append(rows, cells)
		}
	}
	return rows
}

func isBorderOnlyRow(s string) bool {
	if !strings.Contains(s, "-") {
		return false
	}
	return strings.Trim(s, "+-| \t") == ""
}

func splitExplainRow(s string) []string {
	var cells []string
	switch {
	case strings.HasPrefix(s, "|") || strings.HasSuffix(s, "|"):
		cells = strings.Split(strings.Trim(s, "|"), "|")
	case strings.Contains(s, "\t"):
		cells = strings.Split(s, "\t")
	default:
		cells = splitAlignedRow(s)
	}
	for i := range cells {
		cells[i] = cleanExplainCell(cells[i])
	}
	return cells
}

// splitAlignedRow 处理没有制表符也没有边框的粘贴输出：优先按连续空格切列，
// 切不出多列时退回单空格，保证 "DEPENDENT SUBQUERY" 这类带空格取值不被拆碎。
func splitAlignedRow(s string) []string {
	if strings.Count(s, "  ") >= 2 {
		var out []string
		start := -1
		for i := 0; i < len(s); i++ {
			if s[i] == ' ' || s[i] == '\t' {
				if start >= 0 {
					out = append(out, s[start:i])
					start = -1
				}
				continue
			}
			if start < 0 {
				start = i
			}
		}
		if start >= 0 {
			out = append(out, s[start:])
		}
		if len(out) >= 3 {
			return out
		}
	}
	return strings.Fields(s)
}

func cleanExplainCell(s string) string {
	s = strings.TrimSpace(s)
	if strings.EqualFold(s, "NULL") {
		return ""
	}
	return s
}

func explainHeaderCells(cells []string) map[string]int {
	m := map[string]int{}
	for i, c := range cells {
		key := strings.ToLower(strings.TrimSpace(strings.ReplaceAll(c, " ", "_")))
		if key != "" {
			m[key] = i
		}
	}
	return m
}

// ---------------------------------------------------------------- PostgreSQL EXPLAIN 文本

// parsePostgresExplainText 解析 PostgreSQL 的 EXPLAIN / EXPLAIN (ANALYZE, BUFFERS)
// 文本输出，兼容默认缩进与 psql 边框；按 "->" 的列位置还原树形。
// 注意：PG 的 actual rows 是每次循环的平均值，loops>1 时不能直接与预估行数比，
// 因此这类节点不参与预估/实际偏离判定。
func parsePostgresExplainText(raw string) ([]*PlanStatement, error) {
	ps := &PlanStatement{Source: "explain-text", Roots: []*PlanNode{}, Nodes: []*PlanNode{}}
	type frame struct {
		indent int
		node   *PlanNode
	}
	var stack []frame
	var cur *PlanNode
	loops := map[*PlanNode]float64{}

	for _, line := range strings.Split(raw, "\n") {
		s := strings.TrimRight(line, "\r")
		s = strings.TrimRight(s, " \t")
		s = strings.Trim(s, "|")
		if strings.Trim(s, "-+| \t") == "" {
			continue
		}
		trimmed := strings.TrimLeft(s, " \t")
		indent := len(s) - len(trimmed)
		isChild := strings.HasPrefix(trimmed, "->")
		if isChild {
			trimmed = strings.TrimSpace(trimmed[2:])
		}
		if trimmed == "" {
			continue
		}

		n, lp := parsePostgresNodeLine(trimmed)
		if n == nil {
			if cur != nil {
				applyPostgresDetail(cur, trimmed)
			}
			continue
		}
		if len(ps.Nodes) >= planMaxNodes {
			ps.Truncated = true
			break
		}
		ps.Nodes = append(ps.Nodes, n)
		ps.NodeCount = len(ps.Nodes)
		if lp > 1 {
			loops[n] = lp
		}
		if !isChild {
			stack = stack[:0]
			ps.Roots = append(ps.Roots, n)
		} else {
			for len(stack) > 0 && stack[len(stack)-1].indent >= indent {
				stack = stack[:len(stack)-1]
			}
			if len(stack) > 0 {
				linkPlanNode(stack[len(stack)-1].node, n)
			} else if cur != nil {
				linkPlanNode(cur, n)
			} else {
				ps.Roots = append(ps.Roots, n)
			}
		}
		stack = append(stack, frame{indent: indent, node: n})
		cur = n
	}
	if len(ps.Nodes) == 0 {
		return nil, errors.New("未识别到 PostgreSQL EXPLAIN 节点行（应含 cost= 或 actual time=）")
	}
	for _, n := range ps.Nodes {
		if strings.EqualFold(n.Operator, "Limit") || strings.EqualFold(n.Operator, "Top") {
			ps.HasLimit = true
		}
	}
	// 预估/实际偏离只在未发生多次循环的节点上成立。
	for n, l := range loops {
		if l > 1 {
			n.ActualRows = nil
		}
	}
	if len(ps.Roots) > 0 {
		switch ps.Roots[0].Operator {
		case "INSERT", "UPDATE", "DELETE":
			ps.Type = ps.Roots[0].Operator
		}
	}
	// 表格式与文本制品都不含 SQL 原文，ps.Text 留空，交由上层标注「无法对回语句」。
	return []*PlanStatement{ps}, nil
}

// parsePostgresNodeLine 解析一个节点行，同时返回该节点的 loops。
// PG 把 cost 与 actual 分成两个括号块，必须分别取；只按最后一个 " (" 切分会把
// 实际行数当成预估行数。
func parsePostgresNodeLine(s string) (*PlanNode, float64) {
	low := strings.ToLower(s)
	i := strings.Index(low, " (cost=")
	if i < 0 {
		i = strings.Index(low, " (actual time=")
	}
	if i < 0 {
		i = strings.Index(low, " (never executed")
	}
	if i <= 0 {
		return nil, 0
	}
	head := strings.TrimSpace(s[:i])
	name, table, index := splitPostgresHead(head)
	op := postgresOperator(name)
	if op == "" {
		return nil, 0
	}
	cost, act, never := pgAttrBlocks(s[i+1:])
	n := &PlanNode{Operator: op, LogicalOp: op, PhysicalOp: name, Table: table, Index: index, Children: []*PlanNode{}}
	if v, ok := planNum(pgParenValue(cost, "rows")); ok {
		n.EstRows = &v
	}
	if v, ok := planNum(pgParenValue(act, "rows")); ok {
		n.ActualRows = &v
	}
	// Never executed 只说明这条支路没跑到，行数未知，不当成「实际 0 行」。
	if never {
		n.ActualRows = nil
	}
	lp, _ := planNum(pgParenValue(act, "loops"))
	return n, lp
}

// pgAttrBlocks 取出节点行尾的 cost 块与 actual 块。
func pgAttrBlocks(s string) (cost, act string, never bool) {
	depth, start := 0, -1
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '(':
			if depth == 0 {
				start = i + 1
			}
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
			if depth != 0 || start < 0 {
				continue
			}
			blk := strings.TrimSpace(s[start:i])
			low := strings.ToLower(blk)
			switch {
			case strings.HasPrefix(low, "cost="):
				cost = blk
			case strings.HasPrefix(low, "actual time="):
				act = blk
			case strings.HasPrefix(low, "never executed"):
				never = true
			}
			start = -1
		}
	}
	return cost, act, never
}

// splitPostgresHead 把 "Index Scan using idx_a on public.orders o" 拆成节点名、
// 表名、索引名。Bitmap Index Scan 例外：它的 "on" 后面跟的是索引名。
func splitPostgresHead(head string) (name, table, index string) {
	lower := strings.ToLower(head)
	if i := strings.Index(lower, " using "); i >= 0 {
		name = strings.TrimSpace(head[:i])
		rest := strings.TrimSpace(head[i+len(" using "):])
		if j := strings.Index(strings.ToLower(rest), " on "); j >= 0 {
			return name, pgTableName(rest[j+len(" on "):]), cleanPlanObjectName(rest[:j])
		}
		return name, "", cleanPlanObjectName(firstWord(rest))
	}
	i := strings.Index(lower, " on ")
	if i < 0 {
		return head, "", ""
	}
	name = strings.TrimSpace(head[:i])
	rest := strings.TrimSpace(head[i+len(" on "):])
	if strings.Contains(lower, "bitmap index scan") {
		return name, "", cleanPlanObjectName(rest)
	}
	return name, pgTableName(rest), ""
}

// pgTableName 取 "public.orders o" 的表名部分，丢掉别名。
func pgTableName(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	return cleanPlanObjectName(firstWord(s))
}

func firstWord(s string) string {
	if i := strings.IndexAny(s, " \t"); i >= 0 {
		return s[:i]
	}
	return s
}

func postgresOperator(name string) string {
	up := strings.ToUpper(strings.TrimSpace(name))
	switch {
	case up == "":
		return ""
	case strings.Contains(up, "NESTED LOOP"):
		return "Nested Loop"
	case strings.Contains(up, "MERGE JOIN"):
		return "Merge Join"
	case strings.Contains(up, "HASH JOIN"):
		return "Hash Join"
	case strings.Contains(up, "JOIN"):
		return "Hash Join"
	case strings.Contains(up, "SEQ SCAN"):
		return "Table Scan"
	case strings.Contains(up, "INDEX ONLY SCAN"):
		return "Index Scan"
	case strings.Contains(up, "BITMAP HEAP SCAN"):
		return "Table Scan"
	case strings.Contains(up, "BITMAP INDEX SCAN"), strings.Contains(up, "BITMAP OR"),
		strings.Contains(up, "BITMAP AND"):
		return "Index Scan"
	case strings.Contains(up, "INDEX SCAN"):
		return "Index Seek"
	case strings.Contains(up, "TID SCAN"), strings.Contains(up, "TID RANGE SCAN"):
		return "Table Scan"
	case strings.Contains(up, "FUNCTION SCAN"), strings.Contains(up, "VALUES SCAN"),
		strings.Contains(up, "CTE SCAN"):
		return "Table Access"
	case strings.Contains(up, "SORT"):
		return "Sort"
	case strings.Contains(up, "AGGREGATE"), up == "AGGREGATE", strings.Contains(up, "GROUP"):
		return "Aggregate"
	case strings.Contains(up, "UNIQUE"):
		return "Distinct"
	case strings.Contains(up, "WINDOWAGG"):
		return "WindowAgg"
	case up == "LIMIT":
		return "Limit"
	case strings.Contains(up, "MERGE APPEND"):
		return "Union"
	case up == "APPEND":
		return "Union"
	case strings.Contains(up, "MATERIALIZE"):
		return "Materialize"
	case strings.Contains(up, "SUBPLAN SCAN"):
		return "Subquery"
	case strings.Contains(up, "GATHER"):
		return "Gather"
	case strings.Contains(up, "SETOP"):
		return "Union"
	case up == "RESULT":
		return "Filter"
	case up == "PROJECT SET":
		return "ProjectSet"
	case strings.Contains(up, "LOCKROWS"):
		return "LockRows"
	case up == "INSERT", up == "UPDATE", up == "DELETE":
		return up
	case strings.Contains(up, "SCAN"):
		return "Table Scan"
	default:
		// 未知算子（Custom Scan、扩展插件节点）保留在树里，但不参与形态判定。
		return "Operator"
	}
}

// applyPostgresDetail 把 Filter / Index Cond / Sort Key 等附属行挂到当前节点。
func applyPostgresDetail(n *PlanNode, line string) {
	colon := strings.Index(line, ":")
	if colon <= 0 {
		return
	}
	key := strings.ToLower(strings.TrimSpace(line[:colon]))
	val := strings.TrimSpace(line[colon+1:])
	if val == "" {
		return
	}
	switch key {
	case "filter", "index cond", "join filter", "hash cond", "recheck cond",
		"one-time filter", "startup filter", "tlist cond", "output", "sort key", "group key":
		if n.Predicate == "" {
			n.Predicate = truncStr(val, planMaxPredicateRune)
		}
	}
}

// pgParenValue 在 "cost=0.00..1.23 rows=4 width=8 (actual ...)" 里取某个键的值。
func pgParenValue(s, key string) string {
	i := strings.Index(strings.ToLower(s), key)
	if i < 0 {
		return ""
	}
	rest := s[i+len(key):]
	if rest != "" && rest[0] == '=' {
		rest = rest[1:]
	}
	j := strings.IndexAny(rest, " )")
	if j >= 0 {
		rest = rest[:j]
	}
	if strings.Contains(rest, "..") {
		rest = strings.SplitN(rest, "..", 2)[1]
	}
	return rest
}

func linkPlanNode(parent, child *PlanNode) {
	if parent == nil || child == nil {
		return
	}
	child.parent = parent
	parent.Children = append(parent.Children, child)
}

// ---------------------------------------------------------------- 通用取值

func planNum(v any) (float64, bool) {
	switch x := v.(type) {
	case nil:
		return 0, false
	case float64:
		return x, true
	case float32:
		return float64(x), true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return 0, false
		}
		f, err := strconv.ParseFloat(s, 64)
		return f, err == nil
	}
	return 0, false
}

func planStr(v any) string {
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

func planBool(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case string:
		return strings.EqualFold(strings.TrimSpace(x), "true")
	}
	return false
}
