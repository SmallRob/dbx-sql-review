package main

// 计划形态规则与静态结构推断（0.3.1）
//
// 边界：
//   - 制品规则（SQL045–049）只在用户显式提供计划制品时参与评分；
//     插件不连库，因此不存在「连库 EXPLAIN 重复扣分」。
//   - 结构推断规则（SQL055–057）默认不跑：必须显式 planFormat=inferred，
//     否则无制品评审的风险分与 0.3.0 保持一致（避免与词法规则双重扣分噪声）。

import (
	"fmt"
	"math"
	"strings"
)

func (a *analyzer) checkPlan() {
	artifact := strings.TrimSpace(a.opts.PlanArtifact)
	format := strings.ToLower(strings.TrimSpace(a.opts.PlanFormat))
	if artifact != "" {
		// 制品优先：即使 UI 还停在「结构推断」，粘贴了制品也先解析制品。
		if format == "inferred" || format == "" {
			format = "auto"
		}
		plans, err := ParsePlanArtifact(artifact, format)
		if err != nil {
			a.planNote = "执行计划不可用：" + err.Error() + "；已回落到静态词法评审"
			return
		}
		unbound := len(plans) - a.bindPlanStatements(plans)
		var shown *PlanStatement
		for _, ps := range plans {
			if shown == nil && len(ps.Nodes) > 0 {
				shown = ps
			}
		}
		if shown == nil {
			a.planNote = "执行计划中没有操作符节点"
			return
		}
		a.plan = shown
		var notes []string
		if len(plans) > 1 {
			notes = append(notes, fmt.Sprintf("计划含 %d 条语句，展示第一条有节点的语句", len(plans)))
		}
		if unbound > 0 {
			notes = append(notes, fmt.Sprintf("%d 条计划未能按 SQL 原文对回语句，发现项已标注未对回", unbound))
		}
		if shown.Truncated {
			notes = append(notes, fmt.Sprintf("计划树超过 %d 个操作符，已截断", planMaxNodes))
		}
		a.planNote = strings.Join(notes, "；")
		a.checkPlanRules(plans)
		return
	}
	// 已经拿到连库 EXPLAIN 树时，真实计划优先于结构推断。
	if format == "inferred" && a.plan == nil {
		a.inferPlans()
	}
}

// bindPlanStatements 把计划语句对回 SQL 语句，给 finding 一个行号，返回对上的条数。
// 只有一条语句时按位置绑定即可；多条时必须按计划里的 SQL 原文对上，
// 否则宁可不给定位——把 finding 挂到无关语句的行号和片段上，比不给定位更容易误导读者。
func (a *analyzer) bindPlanStatements(plans []*PlanStatement) int {
	matched := 0
	for _, ps := range plans {
		if ps.Line != 0 {
			continue
		}
		if ps.Text != "" {
			want := normalizePlanSQL(ps.Text)
			for i := range a.stmts {
				if normalizePlanSQL(a.stmts[i].Raw) != want {
					continue
				}
				ps.Line, ps.StmtIndex = a.stmts[i].Line, a.stmts[i].Index
				matched++
				break
			}
			continue
		}
		if len(a.stmts) == 1 && len(plans) == 1 {
			ps.Line, ps.StmtIndex = a.stmts[0].Line, a.stmts[0].Index
			matched++
		}
	}
	return matched
}

// planLoc 在计划未能对回语句时给发现项加一句说明，避免读者把默认行号当成定位。
func planLoc(ps *PlanStatement, msg string) string {
	if ps.Line == 0 {
		return msg + "（计划制品未能对回 SQL 语句）"
	}
	return msg
}

func normalizePlanSQL(s string) string {
	s = strings.ToUpper(strings.TrimSpace(s))
	s = strings.Join(strings.Fields(s), " ")
	return strings.TrimRight(s, ";")
}

func (a *analyzer) inferPlans() {
	var plans []*PlanStatement
	for i := range a.stmts {
		if p := inferPlanForStatement(a.stmts[i]); p != nil {
			plans = append(plans, p)
		}
	}
	if len(plans) == 0 {
		a.planNote = "没有可推断结构的 SELECT 语句"
		return
	}
	a.plan = plans[0]
	if len(plans) > 1 {
		a.planNote = fmt.Sprintf("按 %d 条 SELECT 推断结构，展示第 1 条", len(plans))
	}
	a.checkPlanRules(plans)
}

// inferPlanForStatement 只推断结构操作符，不填行数/成本/索引（缺失属性不臆造）。
func inferPlanForStatement(s stmtInfo) *PlanStatement {
	if s.Kind != "SELECT" || len(s.Tables) == 0 {
		return nil
	}
	ps := &PlanStatement{
		Source: "inferred", Type: "SELECT", Text: truncStr(s.Raw, 4000),
		Line: s.Line, StmtIndex: s.Index, Roots: []*PlanNode{}, Nodes: []*PlanNode{},
	}
	var scans []*PlanNode
	for _, t := range s.Tables {
		n := &PlanNode{
			Operator: "Table Scan", LogicalOp: "Table Scan", PhysicalOp: "Table Scan",
			Table: bareTable(t), Children: []*PlanNode{},
		}
		scans = append(scans, n)
		ps.Nodes = append(ps.Nodes, n)
	}
	var cur *PlanNode
	if len(scans) == 1 {
		cur = scans[0]
	} else {
		join := &PlanNode{Operator: "Nested Loop", LogicalOp: "Join", PhysicalOp: "Nested Loop", Children: scans}
		for _, c := range scans {
			c.parent = join
		}
		ps.Nodes = append(ps.Nodes, join)
		cur = join
	}
	// 有 WHERE 或有连接条件（JOIN … ON / USING）时，候选行集都被收窄，
	// 按真实计划的样子在连接之上放一个过滤节点；只有两者都没有才算无界扫描。
	bounded := s.HasWhere || hasTopLevel(s.Tokens, "ON") || hasTopLevel(s.Tokens, "USING")
	if bounded {
		f := &PlanNode{Operator: "Filter", LogicalOp: "Filter", PhysicalOp: "Filter", Children: []*PlanNode{cur}}
		cur.parent = f
		ps.Nodes = append(ps.Nodes, f)
		cur = f
	}
	if hasTopLevel(s.Tokens, "GROUP") {
		agg := &PlanNode{Operator: "Aggregate", LogicalOp: "Aggregate", PhysicalOp: "Aggregate", Children: []*PlanNode{cur}}
		cur.parent = agg
		ps.Nodes = append(ps.Nodes, agg)
		cur = agg
	}
	if hasTopLevel(s.Tokens, "ORDER") {
		sort := &PlanNode{Operator: "Sort", LogicalOp: "Sort", PhysicalOp: "Sort", Children: []*PlanNode{cur}}
		cur.parent = sort
		ps.Nodes = append(ps.Nodes, sort)
		cur = sort
	}
	if s.HasLimit {
		top := &PlanNode{Operator: "Top", LogicalOp: "Top", PhysicalOp: "Top", Children: []*PlanNode{cur}}
		cur.parent = top
		ps.Nodes = append(ps.Nodes, top)
		cur = top
		ps.HasLimit = true
	}
	root := &PlanNode{Operator: "SELECT", LogicalOp: "SELECT", PhysicalOp: "SELECT", Children: []*PlanNode{cur}}
	cur.parent = root
	ps.Nodes = append(ps.Nodes, root)
	ps.Roots = []*PlanNode{root}
	ps.NodeCount = len(ps.Nodes)
	return ps
}

func (a *analyzer) checkPlanRules(plans []*PlanStatement) {
	slowRows := a.cfg.Thresholds.PlanScanRows
	if slowRows <= 0 {
		slowRows = 100000
	}
	costPct := a.cfg.Thresholds.PlanCostPct
	if costPct <= 0 {
		costPct = 50
	}
	skew := a.cfg.Thresholds.RowSkewRatio
	if skew <= 0 {
		skew = 10
	}
	joinTables := a.cfg.Thresholds.JoinTables
	if joinTables <= 0 {
		joinTables = 5
	}

	for _, ps := range plans {
		if ps.Source == "inferred" {
			a.checkInferredPlanRules(ps, joinTables)
			continue
		}
		// 045 计划-全表/索引扫描行数过大：取预估行数最大的扫描节点。
		if scan := worstScanNode(ps, slowRows); scan != nil {
			a.add("SQL045", ps.Line, ps.StmtIndex,
				planLoc(ps, fmt.Sprintf("执行计划中 %s 预估扫描 %s 行（阈值 %s）",
					planNodeLabel(scan), planRowsLabel(*scan.EstRows), humanRows(slowRows))),
				"核对扫描范围：补索引或收紧谓词；如果是覆盖索引扫描，确认扫描行数与结果集规模匹配。",
				planEvidence(scan, ps.Source), false)
		}
		// 046 计划-回表查找放大：Lookup 挂在预估行数很大的嵌套循环外侧。
		if lookup := lookupUnderLoop(ps, slowRows); lookup != nil {
			a.add("SQL046", ps.Line, ps.StmtIndex,
				planLoc(ps, fmt.Sprintf("%s 在嵌套循环外侧回表，外层预估 %s 行",
					planNodeLabel(lookup), planRowsLabel(*lookup.parent.EstRows))),
				"评估覆盖索引（把 SELECT 列放进 INCLUDE / 索引），减少回表；或改写连接顺序、先收窄驱动集。",
				planEvidence(lookup, ps.Source), false)
		}
		// 047 计划-大结果排序/聚合：无 LIMIT/TOP 且预估行数超阈值。
		if sort := bigSortNode(ps, slowRows); sort != nil {
			a.add("SQL047", ps.Line, ps.StmtIndex,
				planLoc(ps, fmt.Sprintf("%s 预估处理 %s 行且语句无 LIMIT/TOP/OFFSET…FETCH（阈值 %s）",
					planNodeLabel(sort), planRowsLabel(*sort.EstRows), humanRows(slowRows))),
				"为排序/分组键建索引避免 filesort 或落盘排序；分页、收紧谓词，或把聚合下推到更小的结果集。",
				planEvidence(sort, ps.Source), false)
		}
		// 048 计划-单操作符成本过高：取成本占比最高的节点。
		if n := worstCostNode(ps); n != nil && *n.CostPct >= costPct {
			a.add("SQL048", ps.Line, ps.StmtIndex,
				planLoc(ps, fmt.Sprintf("%s 独占成本 %.1f%%（阈值 %.0f%%）",
					planNodeLabel(n), *n.CostPct, costPct)),
				"定位成本最高的节点，检查它的扫描/回表/排序；补复合索引或改写该段查询。",
				planEvidence(n, ps.Source), false)
		}
		// 049 计划-预估/实际行数偏离。
		if n, ratio := worstRowSkew(ps); n != nil && ratio >= skew {
			msg := fmt.Sprintf("%s 预估 %s 行 / 实际 %s 行，偏离 %s（阈值 %.0f×）",
				planNodeLabel(n), planRowsLabel(*n.EstRows), planRowsLabel(*n.ActualRows),
				planRatioLabel(ratio), skew)
			if n.Threads > 1 {
				msg += fmt.Sprintf("；该节点并行执行，实际行数由 %d 个工作线程求和", n.Threads)
			}
			a.add("SQL049", ps.Line, ps.StmtIndex, planLoc(ps, msg),
				"更新统计信息（ANALYZE / UPDATE STATISTICS），再核对谓词与参数化方式；必要时拆分参数敏感查询。",
				planEvidence(n, ps.Source), false)
		}
	}
}

func (a *analyzer) checkInferredPlanRules(ps *PlanStatement, joinTables int) {
	// 055 形态-无界扫描：表扫描上方没有 Filter。
	var scan *PlanNode
	for _, n := range ps.Nodes {
		if n.Operator != "Table Scan" {
			continue
		}
		if hasPlanAncestorOp(n, "Filter") {
			continue
		}
		if scan == nil {
			scan = n
		}
	}
	if scan != nil {
		a.add("SQL055", ps.Line, ps.StmtIndex,
			"结构推断：表扫描 "+scan.Table+" 上方没有过滤节点（既无 WHERE，也无连接条件）",
			"补 WHERE 谓词；确需全量读取时加 LIMIT 并说明用途。",
			planEvidence(scan, ps.Source), false)
	}
	// 056 形态-无界排序：Sort 上方没有 Top/LIMIT。
	if !ps.HasLimit {
		for _, n := range ps.Nodes {
			if n.Operator != "Sort" {
				continue
			}
			if hasPlanAncestorOp(n, "Top") {
				break
			}
			a.add("SQL056", ps.Line, ps.StmtIndex,
				"结构推断：排序节点上方没有 Top/LIMIT，排序会作用于全部候选行",
				"加分页（LIMIT/OFFSET 或游标分页），或为排序键建索引让优化器免排序。",
				planEvidence(n, ps.Source), false)
			break
		}
	}
	// 057 形态-多表连接扇出：连接表数达到阈值。
	scans := 0
	for _, n := range ps.Nodes {
		if n.Operator == "Table Scan" {
			scans++
		}
	}
	if scans >= joinTables {
		a.add("SQL057", ps.Line, ps.StmtIndex,
			fmt.Sprintf("结构推断：%d 张表参与连接（阈值 %d）", scans, joinTables),
			"拆分查询；确认各连接谓词有索引、按小表驱动，必要时先物化中间结果。",
			map[string]any{"source": ps.Source, "tables": scans, "threshold": joinTables}, false)
	}
}

func worstScanNode(ps *PlanStatement, slowRows int64) *PlanNode {
	var best *PlanNode
	for _, n := range ps.Nodes {
		if !isPlanScan(n) || n.EstRows == nil || *n.EstRows < float64(slowRows) {
			continue
		}
		if best == nil || *n.EstRows > *best.EstRows {
			best = n
		}
	}
	return best
}

func isPlanScan(n *PlanNode) bool {
	if n.Table == "" {
		return false
	}
	op := strings.ToLower(n.Operator)
	return strings.Contains(op, "scan") && !strings.Contains(op, "seek") &&
		!strings.Contains(op, "lookup") && !strings.Contains(op, "constant")
}

func lookupUnderLoop(ps *PlanStatement, slowRows int64) *PlanNode {
	for _, n := range ps.Nodes {
		if !strings.Contains(strings.ToLower(n.Operator), "lookup") {
			continue
		}
		p := n.parent
		if p == nil || !strings.Contains(strings.ToLower(p.Operator), "nested loop") {
			continue
		}
		if p.EstRows != nil && *p.EstRows >= float64(slowRows) {
			return n
		}
	}
	return nil
}

func bigSortNode(ps *PlanStatement, slowRows int64) *PlanNode {
	if planHasLimit(ps) {
		return nil
	}
	for _, n := range ps.Nodes {
		op := strings.ToLower(n.Operator)
		if !strings.Contains(op, "sort") && !strings.Contains(op, "stream aggregate") {
			continue
		}
		if n.EstRows != nil && *n.EstRows >= float64(slowRows) {
			return n
		}
	}
	return nil
}

// planHasLimit 判断语句是否分页。计划树自带 Limit/Top 节点最可靠；
// 否则回看 SQL 原文里的 LIMIT / TOP / OFFSET…FETCH（含 OFFSET n ROWS ONLY）。
func planHasLimit(ps *PlanStatement) bool {
	if ps.HasLimit {
		return true
	}
	up := strings.ToUpper(strings.Join(strings.Fields(ps.Text), " "))
	if up == "" {
		return false
	}
	up = " " + up + " "
	if strings.Contains(up, " LIMIT ") || strings.Contains(up, " TOP ") {
		return true
	}
	if !strings.Contains(up, " OFFSET ") {
		return false
	}
	for _, w := range []string{" FETCH ", " ROWS ", " ROW "} {
		if strings.Contains(up, w) {
			return true
		}
	}
	return false
}

func worstCostNode(ps *PlanStatement) *PlanNode {
	var best *PlanNode
	for _, n := range ps.Nodes {
		if n.CostPct == nil {
			continue
		}
		if best == nil || *n.CostPct > *best.CostPct {
			best = n
		}
	}
	return best
}

func worstRowSkew(ps *PlanStatement) (*PlanNode, float64) {
	var best *PlanNode
	bestRatio := 0.0
	for _, n := range ps.Nodes {
		if n.EstRows == nil || n.ActualRows == nil || *n.EstRows <= 0 || *n.ActualRows < 0 {
			continue
		}
		// 实际 0 行是统计信息过期/参数嗅探最典型的形态，不能因为除零跳过：
		// 按分母下限 1 行折算，预估 100 万行 / 实际 0 行即偏离 100 万倍。
		act := *n.ActualRows
		if act < 1 {
			act = 1
		}
		ratio := math.Max(*n.EstRows/act, *n.ActualRows / *n.EstRows)
		if ratio > bestRatio {
			best, bestRatio = n, ratio
		}
	}
	return best, bestRatio
}

func planRatioLabel(r float64) string {
	if r >= 1000 {
		return fmt.Sprintf("%.0f 倍", r)
	}
	return fmt.Sprintf("%.1f 倍", r)
}

func hasPlanAncestorOp(n *PlanNode, op string) bool {
	for p := n.parent; p != nil; p = p.parent {
		if strings.Contains(strings.ToLower(p.Operator), strings.ToLower(op)) {
			return true
		}
	}
	return false
}

func planNodeLabel(n *PlanNode) string {
	if n == nil {
		return "?"
	}
	label := n.Operator
	if n.Table != "" {
		label += " " + n.Table
	}
	if n.Index != "" {
		label += " [" + n.Index + "]"
	}
	return label
}

func planRowsLabel(f float64) string {
	if f <= 0 {
		return "0"
	}
	if f >= 9e18 {
		return ">90 亿亿"
	}
	return humanRows(int64(math.Round(f)))
}

func planEvidence(n *PlanNode, source string) map[string]any {
	ev := map[string]any{"source": source, "operator": n.Operator}
	if n.Table != "" {
		ev["table"] = n.Table
	}
	if n.Index != "" {
		ev["index"] = n.Index
	}
	if n.EstRows != nil {
		ev["estRows"] = math.Round(*n.EstRows*100) / 100
	}
	if n.ActualRows != nil {
		ev["actualRows"] = math.Round(*n.ActualRows*100) / 100
	}
	if n.Threads > 1 {
		ev["threads"] = n.Threads
	}
	if n.OperatorCost != nil {
		ev["operatorCost"] = math.Round(*n.OperatorCost*10000) / 10000
	}
	if n.CostPct != nil {
		ev["costPct"] = math.Round(*n.CostPct*10) / 10
	}
	return ev
}

func humanRows(n int64) string {
	switch {
	case n >= 100000000:
		return fmt.Sprintf("%.1f 亿", float64(n)/1e8)
	case n >= 10000:
		return fmt.Sprintf("%.1f 万", float64(n)/1e4)
	default:
		return fmt.Sprintf("%d", n)
	}
}
