package main

import (
	"math"
	"sort"
	"strings"
	"testing"
)

func planTestCfg() RuleConfig {
	return RuleConfig{Thresholds: Thresholds{
		LargeTableRows: 1000000, MaxStatements: 40,
		PlanScanRows: 100000, PlanCostPct: 50, RowSkewRatio: 10, JoinTables: 5,
	}, Severity: map[string]string{}}
}

func planIDs(fs []Finding) []string {
	out := []string{}
	for _, f := range fs {
		out = append(out, f.RuleID)
	}
	sort.Strings(out)
	return out
}

func planHasID(fs []Finding, id string) bool {
	for _, f := range fs {
		if f.RuleID == id {
			return true
		}
	}
	return false
}

const testShowPlanXML = `<?xml version="1.0" encoding="utf-8"?>
<ShowPlanXML xmlns="http://schemas.microsoft.com/sqlserver/2004/07/showplan" Version="1.539" Build="15.0.2000.5">
  <BatchSequence>
    <Batch>
      <Statements>
        <StmtSimple StatementText="SELECT o.id, c.name FROM dbo.t_order o JOIN dbo.t_customer c ON c.id = o.customer_id WHERE o.status = 1" StatementType="SELECT" StatementSubTreeCost="1.25">
          <QueryPlan DegreeOfParallelism="1" CachedPlanSize="32">
            <RelOp NodeId="0" PhysicalOp="Nested Loops" LogicalOp="Inner Join" EstimateRows="100000" EstimateTotalSubtreeCost="1.25">
              <RelOp NodeId="1" PhysicalOp="Clustered Index Scan" LogicalOp="Clustered Index Scan" EstimateRows="500000" EstimateTotalSubtreeCost="1.0">
                <Object Database="[asdm]" Schema="[dbo]" Table="[t_order]" Index="[PK_t_order]"/>
                <Predicate><ScalarOperator ScalarString="[t_order].[status]=(1)"/></Predicate>
              </RelOp>
              <RelOp NodeId="2" PhysicalOp="Key Lookup" LogicalOp="Key Lookup" EstimateRows="90000" EstimateTotalSubtreeCost="0.25">
                <Object Database="[asdm]" Schema="[dbo]" Table="[t_customer]" Index="[IX_name]"/>
                <RunTimeInformation>
                  <RunTimeCountersPerThread Thread="0" ActualRows="990000" ActualExecutions="1"/>
                </RunTimeInformation>
              </RelOp>
            </RelOp>
          </QueryPlan>
        </StmtSimple>
      </Statements>
    </Batch>
  </BatchSequence>
</ShowPlanXML>`

const testShowPlanSQL = "SELECT o.id, c.name FROM dbo.t_order o JOIN dbo.t_customer c ON c.id = o.customer_id WHERE o.status = 1"

func mustFloat(t *testing.T, v *float64, want float64) {
	t.Helper()
	if v == nil {
		t.Fatalf("期望 %.2f，实际为空", want)
	}
	if math.Abs(*v-want) > 0.01 {
		t.Fatalf("期望 %.2f，实际 %.2f", want, *v)
	}
}

func TestParseShowPlanXML(t *testing.T) {
	plans, err := ParsePlanArtifact(testShowPlanXML, "auto")
	if err != nil {
		t.Fatalf("解析失败：%v", err)
	}
	if len(plans) != 1 {
		t.Fatalf("期望 1 条语句，实际 %d", len(plans))
	}
	ps := plans[0]
	if ps.Source != "showplan-xml" || len(ps.Roots) != 1 {
		t.Fatalf("树结构异常：source=%s roots=%d", ps.Source, len(ps.Roots))
	}
	if len(ps.Nodes) != 3 {
		t.Fatalf("期望 3 个操作符，实际 %d", len(ps.Nodes))
	}
	root := ps.Roots[0]
	if root.Operator != "Nested Loops" || len(root.Children) != 2 {
		t.Fatalf("根节点异常：%+v", root)
	}
	scan, lookup := root.Children[0], root.Children[1]
	if scan.Table != "asdm.dbo.t_order" || scan.Index != "PK_t_order" {
		t.Fatalf("对象解析异常：table=%q index=%q", scan.Table, scan.Index)
	}
	if scan.Predicate != "[t_order].[status]=(1)" {
		t.Fatalf("谓词解析异常：%q", scan.Predicate)
	}
	if lookup.Operator != "Key Lookup" || lookup.Table != "asdm.dbo.t_customer" {
		t.Fatalf("Lookup 节点异常：%+v", lookup)
	}
	mustFloat(t, scan.EstRows, 500000)
	mustFloat(t, lookup.ActualRows, 990000)
	if ps.TotalCost == nil || math.Abs(*ps.TotalCost-1.25) > 0.01 {
		t.Fatalf("语句总成本异常：%v", ps.TotalCost)
	}
	// 成本分摊：root=1.25-1.0-0.25=0；scan=1.0（80%）；lookup=0.25（20%）。
	mustFloat(t, scan.OperatorCost, 1.0)
	mustFloat(t, scan.CostPct, 80)
	mustFloat(t, lookup.OperatorCost, 0.25)
	mustFloat(t, lookup.CostPct, 20)
}

func TestPlanCostRejectsInconsistentSubtree(t *testing.T) {
	childCost, rootCost := 2.0, 1.0
	child := &PlanNode{Operator: "Table Scan", SubtreeCost: &childCost}
	root := &PlanNode{Operator: "SELECT", SubtreeCost: &rootCost, Children: []*PlanNode{child}}
	ps := &PlanStatement{Roots: []*PlanNode{root}, Nodes: []*PlanNode{root, child}, TotalCost: &rootCost}
	calculateOperatorCosts(ps)
	if root.OperatorCost != nil {
		t.Fatalf("父子成本不一致时父节点应留空，实际 %v", *root.OperatorCost)
	}
	// 子节点没有更深的子树，它自己的成本 2.0 仍然成立。
	mustFloat(t, child.OperatorCost, 2.0)
}

func TestShowPlanRejectsDTDAndEntity(t *testing.T) {
	cases := []string{
		`<!DOCTYPE foo [<!ENTITY xxe SYSTEM "file:///etc/passwd">]><ShowPlanXML xmlns="` + showPlanNamespace + `"/>`,
		`<ShowPlanXML xmlns="` + showPlanNamespace + `"><BatchSequence><Batch><Statements><StmtSimple StatementText="SELECT 1" StatementSubTreeCost="0.1"><QueryPlan><RelOp PhysicalOp="Constant Scan" EstimateRows="1"/></QueryPlan></StmtSimple></Statements></Batch></BatchSequence></ShowPlanXML> &xxe;`,
	}
	for i, raw := range cases {
		if _, err := ParsePlanArtifact(raw, "xml"); err == nil {
			t.Errorf("case %d：含 DTD/ENTITY 的制品应被拒绝", i)
		}
	}
}

func TestParseMySQLExplainJSON(t *testing.T) {
	raw := `{
      "query_block": {
        "select_id": 1,
        "cost_info": {"query_cost": "100.00"},
        "ordering_operation": {
          "using_filesort": true,
          "nested_loop": [
            {"table": {"table_name": "t_order", "access_type": "ALL",
              "rows_examined_per_scan": 200000, "rows_produced_per_join": 20000,
              "cost_info": {"read_cost": "60.00", "eval_cost": "6.00"},
              "attached_condition": "(t_order.status = 1)"}},
            {"table": {"table_name": "t_customer", "access_type": "ref",
              "key": "idx_name", "rows_examined_per_scan": 100, "rows_produced_per_join": 100,
              "cost_info": {"read_cost": "20.00", "eval_cost": "2.00"}}}
          ]
        },
        "limit": {"offset": 0, "rows": 10}
      }
    }`
	plans, err := ParsePlanArtifact(raw, "json")
	if err != nil {
		t.Fatalf("解析失败：%v", err)
	}
	ps := plans[0]
	if ps.Source != "explain-json" || !ps.HasLimit {
		t.Fatalf("元信息异常：source=%s hasLimit=%v", ps.Source, ps.HasLimit)
	}
	if ps.TotalCost == nil || math.Abs(*ps.TotalCost-100) > 0.01 {
		t.Fatalf("query_cost 解析异常：%v", ps.TotalCost)
	}
	var scan, seek *PlanNode
	for _, n := range ps.Nodes {
		switch n.Operator {
		case "Table Scan":
			scan = n
		case "Index Seek":
			seek = n
		}
	}
	if scan == nil || seek == nil {
		t.Fatalf("访问路径节点缺失：%+v", ps.Nodes)
	}
	if scan.Table != "t_order" || scan.EstRows == nil || *scan.EstRows != 200000 {
		t.Fatalf("扫描节点异常：%+v", scan)
	}
	if seek.Table != "t_customer" || seek.Index != "idx_name" {
		t.Fatalf("索引节点异常：%+v", seek)
	}
	mustFloat(t, scan.CostPct, 66)
	mustFloat(t, seek.CostPct, 22)
	if !hasPlanOp(ps, "Sort") || !hasPlanOp(ps, "Limit") {
		t.Fatalf("排序/限制节点缺失：%+v", operators(ps))
	}
}

func hasPlanOp(ps *PlanStatement, op string) bool {
	for _, n := range ps.Nodes {
		if n.Operator == op {
			return true
		}
	}
	return false
}

func operators(ps *PlanStatement) []string {
	out := []string{}
	for _, n := range ps.Nodes {
		out = append(out, n.Operator)
	}
	return out
}

func TestParseQueryPlanRows(t *testing.T) {
	raw := "QUERY PLAN\n" +
		"2|0|0|SCAN t_order\n" +
		"3|2|0|SEARCH t_customer USING INDEX idx_name (id=?)\n" +
		"5|0|0|USE TEMP B-TREE FOR ORDER BY\n"
	plans, err := ParsePlanArtifact(raw, "text")
	if err != nil {
		t.Fatalf("解析失败：%v", err)
	}
	ps := plans[0]
	if ps.Source != "query-plan" || ps.NodeCount != 3 || len(ps.Roots) != 2 {
		t.Fatalf("结构异常：source=%s nodes=%d roots=%d", ps.Source, ps.NodeCount, len(ps.Roots))
	}
	var scan *PlanNode
	for _, n := range ps.Nodes {
		if n.Operator == "Table Scan" {
			scan = n
		}
		if n.Operator == "Index Seek" && (n.Table != "t_customer" || n.Index != "idx_name") {
			t.Fatalf("SEARCH 解析异常：%+v", n)
		}
	}
	if scan == nil || scan.Table != "t_order" {
		t.Fatalf("SCAN 解析异常：%+v", scan)
	}
	for _, n := range ps.Nodes {
		if n.EstRows != nil || n.CostPct != nil {
			t.Fatalf("QUERY PLAN 没有行数/成本，不应臆造：%+v", n)
		}
	}
}

func TestMCPPlanArtifactRoundTrip(t *testing.T) {
	p := &plugin{reviews: newReviewStore()}
	out, err := p.dispatchTool("sql_review", map[string]any{
		"sql": testShowPlanSQL, "dialect": "sqlserver",
		"planArtifact": testShowPlanXML, "planFormat": "auto",
	})
	if err != nil {
		t.Fatalf("sql_review: %v", err)
	}
	m := out.(map[string]any)
	res, ok := m["result"].(*Result)
	if !ok || res.Plan == nil {
		t.Fatalf("MCP 评审应带回计划树: %#v", m["result"])
	}
	if !planHasID(res.Findings, "SQL045") {
		t.Fatalf("MCP 计划规则未命中: %v", planIDs(res.Findings))
	}
	id, _ := m["reviewId"].(string)
	got, err := p.dispatchTool("sql_review_result", map[string]any{"reviewId": id, "limit": float64(10)})
	if err != nil {
		t.Fatalf("sql_review_result: %v", err)
	}
	rm := got.(map[string]any)
	if rm["plan"] == nil {
		t.Fatalf("结果续查应带 plan: %#v", rm)
	}
	if _, has := rm["planNote"]; !has {
		t.Fatalf("结果续查应带 planNote 字段: %#v", rm)
	}
	if _, leaked := rm["sql"]; leaked {
		t.Fatal("结果续查不得返回原始 SQL")
	}
}

func TestPlanArtifactRules(t *testing.T) {
	res := AnalyzeSQL(testShowPlanSQL, "inline.sql", planTestCfg(),
		AnalyzeOptions{Dialect: DialectSQLServer, PlanArtifact: testShowPlanXML, PlanFormat: "auto"})
	if res.Plan == nil {
		t.Fatalf("应附上计划树")
	}
	for _, id := range []string{"SQL045", "SQL046", "SQL048", "SQL049"} {
		if !planHasID(res.Findings, id) {
			t.Errorf("未命中 %s，实际 %v", id, planIDs(res.Findings))
		}
	}
	if planHasID(res.Findings, "SQL047") {
		t.Errorf("无排序节点时不应报 SQL047")
	}
	for _, f := range res.Findings {
		if f.RuleID == "SQL045" {
			if f.Evidence["source"] != "showplan-xml" || f.Evidence["table"] == nil {
				t.Errorf("SQL045 证据缺来源/对象：%+v", f.Evidence)
			}
		}
	}
}

func TestPlanArtifactWinsOverInferredFormat(t *testing.T) {
	res := AnalyzeSQL(testShowPlanSQL, "inline.sql", planTestCfg(),
		AnalyzeOptions{Dialect: DialectSQLServer, PlanArtifact: testShowPlanXML, PlanFormat: "inferred"})
	if res.Plan == nil || res.Plan.Source != "showplan-xml" {
		t.Fatalf("粘贴制品时结构推断应让位，实际 %+v", res.Plan)
	}
}

func TestPlanArtifactFailureFallsBack(t *testing.T) {
	res := AnalyzeSQL("SELECT * FROM t_order;", "inline.sql", planTestCfg(),
		AnalyzeOptions{PlanArtifact: "<not-showplan/>", PlanFormat: "auto"})
	if res.Plan != nil {
		t.Fatalf("坏制品不应产出计划树")
	}
	if !strings.Contains(res.PlanNote, "执行计划不可用") {
		t.Fatalf("应说明计划不可用，实际 %q", res.PlanNote)
	}
	if !planHasID(res.Findings, "SQL022") || planHasID(res.Findings, "SQL045") {
		t.Fatalf("坏制品不应阻断词法评审，也不应产出计划规则：%v", planIDs(res.Findings))
	}
}

func TestInferredPlanIsOptIn(t *testing.T) {
	sql := "SELECT * FROM t_a a JOIN t_b b ON a.id = b.id JOIN t_c c ON c.id = a.id " +
		"JOIN t_d d ON d.id = a.id JOIN t_e e ON e.id = a.id ORDER BY a.id"
	base := AnalyzeSQL(sql, "inline.sql", planTestCfg(), AnalyzeOptions{})
	if base.Plan != nil {
		t.Fatalf("默认不应生成推断计划")
	}
	for _, id := range []string{"SQL055", "SQL056", "SQL057"} {
		if planHasID(base.Findings, id) {
			t.Fatalf("默认不应命中 %s", id)
		}
	}

	inferred := AnalyzeSQL(sql, "inline.sql", planTestCfg(), AnalyzeOptions{PlanFormat: "inferred"})
	if inferred.Plan == nil || inferred.Plan.Source != "inferred" {
		t.Fatalf("应生成推断计划树")
	}
	for _, id := range []string{"SQL056", "SQL057"} {
		if !planHasID(inferred.Findings, id) {
			t.Errorf("推断计划未命中 %s，实际 %v", id, planIDs(inferred.Findings))
		}
	}
	// JOIN…ON 已经收窄候选行集，不能当成「无界扫描」误报。
	if planHasID(inferred.Findings, "SQL055") {
		t.Errorf("带 JOIN…ON 的查询不应命中 SQL055，实际 %v", planIDs(inferred.Findings))
	}
	for _, n := range inferred.Plan.Nodes {
		if n.EstRows != nil || n.OperatorCost != nil || n.CostPct != nil {
			t.Fatalf("推断节点不应带行数/成本：%+v", n)
		}
	}

	limited := "SELECT * FROM t_a a JOIN t_b b ON a.id = b.id ORDER BY a.id LIMIT 20"
	res := AnalyzeSQL(limited, "inline.sql", planTestCfg(), AnalyzeOptions{PlanFormat: "inferred"})
	if planHasID(res.Findings, "SQL056") {
		t.Fatalf("有 LIMIT 时不应报 SQL056")
	}
}

func TestInferredUnboundedScan(t *testing.T) {
	cases := []struct {
		name, sql string
		want      bool
	}{
		{"单表无过滤", "SELECT * FROM t_a", true},
		{"逗号交叉连接", "SELECT * FROM t_a, t_b", true},
		{"带 WHERE", "SELECT * FROM t_a WHERE id = 1", false},
		{"显式连接", "SELECT * FROM t_a a JOIN t_b b ON a.id = b.id", false},
		{"USING 连接", "SELECT * FROM t_a a JOIN t_b b USING (id)", false},
	}
	for _, c := range cases {
		res := AnalyzeSQL(c.sql, "inline.sql", planTestCfg(), AnalyzeOptions{PlanFormat: "inferred"})
		if got := planHasID(res.Findings, "SQL055"); got != c.want {
			t.Errorf("%s：%s 期望 SQL055=%v，实际 %v", c.name, c.sql, c.want, got)
		}
	}
}

func TestBigSortNodeRespectsLimit(t *testing.T) {
	est := 200000.0
	sort := &PlanNode{Operator: "Sort", EstRows: &est, Children: []*PlanNode{}}
	ps := &PlanStatement{Text: "SELECT * FROM t_order ORDER BY id", Nodes: []*PlanNode{sort}}
	if bigSortNode(ps, 100000) == nil {
		t.Fatalf("超阈值且无 LIMIT 应命中排序规则")
	}
	ps.HasLimit = true
	if bigSortNode(ps, 100000) != nil {
		t.Fatalf("有 LIMIT/TOP 时不应命中排序规则")
	}
}

func TestParsePlanArtifactSizeLimit(t *testing.T) {
	if _, err := ParsePlanArtifact(strings.Repeat("x", planMaxArtifactBytes+1), "auto"); err == nil {
		t.Fatalf("超过 10 MiB 的制品应被拒绝")
	}
	if _, err := ParsePlanArtifact(strings.Repeat("x", planMaxArtifactBytes+1), "inferred"); err == nil {
		t.Fatalf("inferred 格式不应走制品解析")
	}
}

// ---------------------------------------------------------------- 0.3.1 执行计划修复

// 嵌套 query_block 的 query_cost 属于子查询自己，不能覆盖外层总成本。
const testMySQLNestedCostJSON = `{
  "query_block": {
    "select_id": 1,
    "cost_info": {"query_cost": "100.00"},
    "nested_loop": [
      {
        "table": {
          "table_name": "t_order",
          "access_type": "ALL",
          "rows_examined_per_scan": 500000,
          "cost_info": {"read_cost": "80.00", "eval_cost": "5.00"}
        }
      },
      {
        "table": {
          "table_name": "t_customer",
          "access_type": "ref",
          "key": "idx_fk",
          "rows_examined_per_scan": 10,
          "materialized_from_subquery": {
            "query_block": {
              "select_id": 2,
              "cost_info": {"query_cost": "5.00"},
              "table": {
                "table_name": "t_vip",
                "access_type": "ALL",
                "rows_examined_per_scan": 3000,
                "cost_info": {"read_cost": "4.00", "eval_cost": "1.00"}
              }
            }
          }
        }
      }
    ]
  }
}`

func TestMySQLNestedQueryBlockKeepsOuterCost(t *testing.T) {
	plans, err := ParsePlanArtifact(testMySQLNestedCostJSON, "json")
	if err != nil {
		t.Fatalf("解析失败：%v", err)
	}
	ps := plans[0]
	mustFloat(t, ps.TotalCost, 100)
	var outer, inner *PlanNode
	for _, n := range ps.Nodes {
		switch n.Table {
		case "t_order":
			outer = n
		case "t_vip":
			inner = n
		}
	}
	if outer == nil || inner == nil {
		t.Fatalf("节点缺失：%+v", operators(ps))
	}
	mustFloat(t, outer.CostPct, 85)
	mustFloat(t, inner.CostPct, 5)
}

// 并行计划里 Thread="0" 常是汇总行，与各工作线程分行一起累加会把行数翻倍。
const testParallelXML = `<?xml version="1.0" encoding="utf-8"?>
<ShowPlanXML xmlns="` + showPlanNamespace + `" Version="1.539">
  <BatchSequence><Batch><Statements>
    <StmtSimple StatementText="SELECT count(*) FROM dbo.big t" StatementType="SELECT" StatementSubTreeCost="4.0">
      <QueryPlan DegreeOfParallelism="2">
        <RelOp NodeId="0" PhysicalOp="Aggregate" EstimateRows="1" EstimateTotalSubtreeCost="4.0">
          <RunTimeInformation><RunTimeCountersPerThread Thread="0" ActualRows="1"/></RunTimeInformation>
          <RelOp NodeId="1" PhysicalOp="Clustered Index Scan" EstimateRows="1000000" EstimateTotalSubtreeCost="3.0">
            <Object Database="[db]" Schema="[dbo]" Table="[big]"/>
            <RunTimeInformation>
              <RunTimeCountersPerThread Thread="0" ActualRows="2000000"/>
              <RunTimeCountersPerThread Thread="1" ActualRows="500000"/>
              <RunTimeCountersPerThread Thread="2" ActualRows="500000"/>
            </RunTimeInformation>
          </RelOp>
          <RelOp NodeId="2" PhysicalOp="Table Spool" EstimateRows="1000000" EstimateTotalSubtreeCost="1.0">
            <Object Database="[db]" Schema="[dbo]" Table="[spool]"/>
            <RunTimeInformation>
              <RunTimeCountersPerThread Thread="1" ActualRows="0"/>
              <RunTimeCountersPerThread Thread="2" ActualRows="0"/>
            </RunTimeInformation>
          </RelOp>
        </RelOp>
      </QueryPlan>
    </StmtSimple>
  </Statements></Batch></BatchSequence>
</ShowPlanXML>`

func TestShowPlanParallelRuntimeRows(t *testing.T) {
	plans, err := ParsePlanArtifact(testParallelXML, "xml")
	if err != nil {
		t.Fatalf("解析失败：%v", err)
	}
	ps := plans[0]
	var scan, spool, agg *PlanNode
	for _, n := range ps.Nodes {
		switch n.Operator {
		case "Clustered Index Scan":
			scan = n
		case "Table Spool":
			spool = n
		case "Aggregate":
			agg = n
		}
	}
	if scan == nil || spool == nil || agg == nil {
		t.Fatalf("节点缺失：%+v", operators(ps))
	}
	// 两个工作线程各 50 万行，汇总行 200 万不得再加一次。
	mustFloat(t, scan.ActualRows, 1000000)
	if scan.Threads != 2 {
		t.Errorf("期望 2 个线程，实际 %d", scan.Threads)
	}
	// 只有 Thread="0" 时按单线程取值。
	mustFloat(t, agg.ActualRows, 1)
	if agg.Threads != 1 {
		t.Errorf("非并行节点应记 1 个线程，实际 %d", agg.Threads)
	}
	// 实际 0 行不再被当成「无数据」跳过。
	mustFloat(t, spool.ActualRows, 0)

	res := AnalyzeSQL("SELECT count(*) FROM dbo.big t", "inline.sql", planTestCfg(),
		AnalyzeOptions{Dialect: DialectSQLServer, PlanArtifact: testParallelXML, PlanFormat: "xml"})
	var msg string
	for _, f := range res.Findings {
		if f.RuleID == "SQL049" {
			msg = f.Message
		}
	}
	if msg == "" {
		t.Fatalf("预估 100 万 / 实际 0 应命中 SQL049，实际 %v", planIDs(res.Findings))
	}
	if !strings.Contains(msg, "实际 0 行") || !strings.Contains(msg, "并行") {
		t.Errorf("SQL049 应说明实际 0 行与并行求和：%q", msg)
	}
}

// 三表等成本连接每个节点约 33%，阈值 30% 时必然命中。
const testBalancedXML = `<?xml version="1.0" encoding="utf-8"?>
<ShowPlanXML xmlns="` + showPlanNamespace + `">
  <BatchSequence><Batch><Statements>
    <StmtSimple StatementText="SELECT 1 FROM t_a a JOIN t_b b ON a.id = b.id" StatementType="SELECT" StatementSubTreeCost="3.0">
      <QueryPlan>
        <RelOp NodeId="0" PhysicalOp="Nested Loops" EstimateRows="10" EstimateTotalSubtreeCost="3.0">
          <RelOp NodeId="1" PhysicalOp="Clustered Index Scan" EstimateRows="10" EstimateTotalSubtreeCost="1.0">
            <Object Schema="[dbo]" Table="[t_a]"/>
          </RelOp>
          <RelOp NodeId="2" PhysicalOp="Clustered Index Scan" EstimateRows="10" EstimateTotalSubtreeCost="1.0">
            <Object Schema="[dbo]" Table="[t_b]"/>
          </RelOp>
        </RelOp>
      </QueryPlan>
    </StmtSimple>
  </Statements></Batch></BatchSequence>
</ShowPlanXML>`

func TestSQL048SkipsBalancedJoin(t *testing.T) {
	sql := "SELECT 1 FROM t_a a JOIN t_b b ON a.id = b.id"
	if res := AnalyzeSQL(sql, "inline.sql", planTestCfg(),
		AnalyzeOptions{Dialect: DialectSQLServer, PlanArtifact: testBalancedXML, PlanFormat: "xml"}); planHasID(res.Findings, "SQL048") {
		t.Errorf("默认阈值 50%% 时三节点等成本不应命中 SQL048：%v", planIDs(res.Findings))
	}
	cfg := planTestCfg()
	cfg.Thresholds.PlanCostPct = 30
	if res := AnalyzeSQL(sql, "inline.sql", cfg,
		AnalyzeOptions{Dialect: DialectSQLServer, PlanArtifact: testBalancedXML, PlanFormat: "xml"}); !planHasID(res.Findings, "SQL048") {
		t.Errorf("阈值调到 30%% 时应命中 SQL048：%v", planIDs(res.Findings))
	}
}

func TestSQL048DefaultThreshold(t *testing.T) {
	if got := defaultConfig().Rules.Thresholds.PlanCostPct; got != 50 {
		t.Errorf("出厂默认阈值应为 50%%，实际 %v", got)
	}
	// 阈值缺省时引擎内的兜底值同样要走到 50%，否则三表等成本连接必然命中。
	cfg := planTestCfg()
	cfg.Thresholds.PlanCostPct = 0
	res := AnalyzeSQL("SELECT 1 FROM t_a a JOIN t_b b ON a.id = b.id", "inline.sql", cfg,
		AnalyzeOptions{Dialect: DialectSQLServer, PlanArtifact: testBalancedXML, PlanFormat: "xml"})
	if planHasID(res.Findings, "SQL048") {
		t.Errorf("兜底阈值下等成本连接不应命中 SQL048：%v", planIDs(res.Findings))
	}
}

func TestPlanHasLimitOffsetFetch(t *testing.T) {
	est := 200000.0
	for _, text := range []string{
		"SELECT * FROM t_order ORDER BY id",
		"SELECT * FROM t_order ORDER BY id OFFSET 100",
	} {
		sortNode := &PlanNode{Operator: "Sort", EstRows: &est, Children: []*PlanNode{}}
		ps := &PlanStatement{Text: text, Nodes: []*PlanNode{sortNode}}
		if bigSortNode(ps, 100000) == nil {
			t.Errorf("未分页的语句应命中 SQL047：%s", text)
		}
	}
	for _, text := range []string{
		"SELECT * FROM t_order ORDER BY id LIMIT 10",
		"SELECT TOP 10 * FROM t_order ORDER BY id",
		"SELECT * FROM t_order ORDER BY id OFFSET 100 ROWS FETCH NEXT 20 ROWS ONLY",
		"SELECT * FROM t_order ORDER BY id OFFSET 100 ROWS ONLY",
		"SELECT * FROM t_order\nORDER BY id\nOFFSET 100 ROWS FETCH NEXT 20 ROWS ONLY",
	} {
		sortNode := &PlanNode{Operator: "Sort", EstRows: &est, Children: []*PlanNode{}}
		ps := &PlanStatement{Text: text, Nodes: []*PlanNode{sortNode}}
		if bigSortNode(ps, 100000) != nil {
			t.Errorf("分页语句不应命中 SQL047：%q", text)
		}
	}

	// 语句级的分页识别同样要认 OFFSET…FETCH。
	res := AnalyzeSQL("SELECT id FROM t_order ORDER BY id OFFSET 100 ROWS FETCH NEXT 20 ROWS ONLY",
		"inline.sql", planTestCfg(), AnalyzeOptions{Dialect: DialectPostgreSQL})
	for _, f := range res.Findings {
		if f.RuleID == "SQL023" {
			t.Errorf("OFFSET…FETCH 已分页，不应报「缺少 WHERE/LIMIT」：%s", f.Message)
		}
	}
}

func TestParseMySQLExplainTable(t *testing.T) {
	tabbed := strings.Join([]string{
		"id\tselect_type\ttable\ttype\tpossible_keys\tkey\tkey_len\tref\trows\tfiltered\tExtra",
		"1\tPRIMARY\to\tALL\tNULL\tNULL\tNULL\tNULL\t500000\t10.00\tUsing where; Using filesort",
		"1\tPRIMARY\tc\tref\tidx_fk\tidx_fk\t4\to.cust_id\t10\t100.00\tNULL",
		"2\tDEPENDENT SUBQUERY\tv\tALL\tNULL\tNULL\tNULL\tNULL\t3000\t100.00\tUsing where",
	}, "\n")
	bordered := strings.Join([]string{
		"+----+-------------+-------+------+---------------+------+---------+-----------+--------+----------+-----------------------+",
		"| id | select_type | table | type | possible_keys | key  | key_len | ref       | rows   | filtered | Extra                 |",
		"+----+-------------+-------+------+---------------+------+---------+-----------+--------+----------+-----------------------+",
		"|  1 | PRIMARY     | o     | ALL  | NULL          | NULL | NULL    | NULL      | 500000 |    10.00 | Using where; Using filesort |",
		"|  1 | PRIMARY     | c     | ref  | idx_fk        | idx_fk | 4     | o.cust_id |     10 |   100.00 | NULL                  |",
		"+----+-------------+-------+------+---------------+------+---------+-----------+--------+----------+-----------------------+",
	}, "\n")

	for _, tc := range []struct{ name, raw string }{{"制表符", tabbed}, {"边框", bordered}} {
		plans, err := ParsePlanArtifact(tc.raw, "auto")
		if err != nil {
			t.Fatalf("%s：解析失败：%v", tc.name, err)
		}
		ps := plans[0]
		if ps.Source != "explain-table" {
			t.Fatalf("%s：source=%s", tc.name, ps.Source)
		}
		var scan, seek *PlanNode
		var sort *PlanNode
		for _, n := range ps.Nodes {
			switch {
			case n.Operator == "Table Scan" && n.Table == "o":
				scan = n
			case n.Operator == "Index Seek" && n.Table == "c":
				seek = n
			case n.Operator == "Sort":
				sort = n
			}
		}
		if scan == nil || seek == nil || sort == nil {
			t.Fatalf("%s：节点缺失：%+v", tc.name, operators(ps))
		}
		mustFloat(t, scan.EstRows, 500000)
		if seek.Index != "idx_fk" {
			t.Errorf("%s：key 未解析：%+v", tc.name, seek)
		}
		if sort.Children[0].Operator != "Nested Loop" {
			t.Errorf("%s：filesort 应挂在连接之上：%+v", tc.name, operators(ps))
		}
		// 表格式没有成本与 SQL 原文，一律留空。
		if ps.TotalCost != nil {
			t.Errorf("%s：表格式不应臆造总成本", tc.name)
		}
		if ps.Text != "" {
			t.Errorf("%s：表格式不应臆造 SQL 原文", tc.name)
		}
		for _, n := range ps.Nodes {
			if n.Operator == "Sort" && n.EstRows != nil {
				t.Errorf("%s：排序节点行数未知，不应臆造", tc.name)
			}
		}
	}

	// 子查询按 id 分组，挂到外层节点之下。
	plans, err := ParsePlanArtifact(tabbed, "table")
	if err != nil {
		t.Fatalf("解析失败：%v", err)
	}
	ps := plans[0]
	var sub *PlanNode
	for _, n := range ps.Nodes {
		if n.Operator == "Subquery" {
			sub = n
		}
	}
	if sub == nil {
		t.Fatalf("缺少 Subquery 节点：%+v", operators(ps))
	}
	if len(sub.Children) != 1 || sub.Children[0].Table != "v" {
		t.Fatalf("Subquery 下应挂 id=2 的扫描：%+v", operators(ps))
	}
	if len(ps.Roots) != 1 {
		t.Fatalf("应只有一棵主树，实际 %d", len(ps.Roots))
	}
}

func TestMySQLExplainTableRules(t *testing.T) {
	tabbed := strings.Join([]string{
		"id\tselect_type\ttable\ttype\tkey\trows\tExtra",
		"1\tPRIMARY\to\tALL\tNULL\t500000\tUsing where",
	}, "\n")
	// 表格式制品没有 SQL 原文，脚本里又有多条语句：只能标注未对回。
	res := AnalyzeSQL("SELECT * FROM t_order o WHERE o.status = 1;\nSELECT * FROM t_item;",
		"inline.sql", planTestCfg(),
		AnalyzeOptions{Dialect: DialectMySQL, PlanArtifact: tabbed, PlanFormat: "auto"})
	if res.Plan == nil {
		t.Fatalf("应解析出计划树，note=%q", res.PlanNote)
	}
	if res.Plan.Source != "explain-table" {
		t.Fatalf("source=%s", res.Plan.Source)
	}
	var hit bool
	for _, f := range res.Findings {
		if f.RuleID == "SQL045" {
			hit = true
			if !strings.Contains(f.Message, "未能对回") {
				t.Errorf("应说明未对回语句：%q", f.Message)
			}
		}
	}
	if !hit {
		t.Errorf("50 万行 ALL 扫描应命中 SQL045：%v", planIDs(res.Findings))
	}
	if planHasID(res.Findings, "SQL048") {
		t.Errorf("表格式无成本信息，不应命中 SQL048：%v", planIDs(res.Findings))
	}
	if !strings.Contains(res.PlanNote, "未对回") {
		t.Errorf("planNote 应说明未对回，实际 %q", res.PlanNote)
	}
}

func TestMySQLExplainTableSingleStatementBinds(t *testing.T) {
	tabbed := strings.Join([]string{
		"id\tselect_type\ttable\ttype\tkey\trows\tExtra",
		"1\tPRIMARY\to\tALL\tNULL\t500000\tUsing where",
	}, "\n")
	res := AnalyzeSQL("SELECT * FROM t_order o WHERE o.status = 1;", "inline.sql", planTestCfg(),
		AnalyzeOptions{Dialect: DialectMySQL, PlanArtifact: tabbed, PlanFormat: "auto"})
	for _, f := range res.Findings {
		if f.RuleID == "SQL045" && strings.Contains(f.Message, "未能对回") {
			t.Errorf("脚本只有一条语句时应按位置绑定：%q", f.Message)
		}
	}
}

func TestParsePostgresExplainText(t *testing.T) {
	raw := `Limit  (cost=1.06..1.11 rows=5 width=4) (actual time=0.05..0.06 rows=5 loops=1)
  ->  Sort  (cost=1.06..1.11 rows=20 width=4) (actual time=0.04..0.04 rows=20 loops=1)
        Sort Key: o.id
        ->  Nested Loop  (cost=0.42..1.05 rows=20 width=4) (actual time=0.01..0.02 rows=20 loops=1)
              ->  Seq Scan on public.orders o  (cost=0.00..1.00 rows=20 width=4) (actual time=0.01..0.02 rows=20 loops=1)
                    Filter: (o.status = 1)
                    Rows Removed by Filter: 999980
              ->  Index Scan using t_customer_pkey on public.customer c  (cost=0.42..1.05 rows=1 width=4) (actual time=0.00..0.00 rows=1 loops=20)
                    Index Cond: (c.id = o.customer_id)
Planning Time: 0.123 ms
Execution Time: 0.200 ms
(8 rows)`

	plans, err := ParsePlanArtifact(raw, "auto")
	if err != nil {
		t.Fatalf("解析失败：%v", err)
	}
	ps := plans[0]
	if ps.Source != "explain-text" {
		t.Fatalf("source=%s", ps.Source)
	}
	if len(ps.Roots) != 1 || ps.Roots[0].Operator != "Limit" {
		t.Fatalf("主树异常：%+v", operators(ps))
	}
	if !ps.HasLimit {
		t.Errorf("应识别 Limit 节点为分页")
	}
	var scan, seek *PlanNode
	for _, n := range ps.Nodes {
		switch {
		case n.Operator == "Table Scan" && n.Table == "public.orders":
			scan = n
		case n.Operator == "Index Seek" && n.Table == "public.customer":
			seek = n
		}
	}
	if scan == nil || seek == nil {
		t.Fatalf("扫描/索引节点缺失：%+v", operators(ps))
	}
	mustFloat(t, scan.EstRows, 20)
	mustFloat(t, scan.ActualRows, 20)
	if scan.Predicate != "(o.status = 1)" {
		t.Errorf("Filter 未挂到节点：%q", scan.Predicate)
	}
	// loops=20 的 rows 是每次循环的平均值，不能与预估行数直接比。
	if seek.ActualRows != nil {
		t.Errorf("loops>1 时不应保留实际行数：%v", *seek.ActualRows)
	}
	if seek.Index != "t_customer_pkey" {
		t.Errorf("using 后的索引名异常：%q", seek.Index)
	}
	if ps.TotalCost != nil {
		t.Errorf("PG 文本没有成本，不应臆造总成本")
	}
	if planHasID(AnalyzeSQL("SELECT 1", "inline.sql", planTestCfg(),
		AnalyzeOptions{PlanArtifact: raw, PlanFormat: "postgres"}).Findings, "SQL049") {
		t.Errorf("loops>1 的节点不应触发 SQL049")
	}

	boxed := `+----------------------------------------------------+
| Sort  (cost=1.06 rows=20 width=4)                  |
|   ->  Seq Scan on t  (cost=1.00 rows=20)           |
|         Filter: (a = 1)                             |
+----------------------------------------------------+`
	plans, err = ParsePlanArtifact(boxed, "postgres")
	if err != nil {
		t.Fatalf("边框格式解析失败：%v", err)
	}
	if len(plans[0].Roots) != 1 || len(plans[0].Roots[0].Children) != 1 {
		t.Fatalf("边框格式树形异常：%+v", operators(plans[0]))
	}
}

func TestPostgresNeverExecutedNotZeroRows(t *testing.T) {
	raw := `Nested Loop  (cost=1.00..2.00 rows=10 width=4)
  ->  Index Scan using t_pkey on t  (cost=0.42..1.05 rows=1000000 width=4) (Never executed)
  ->  Index Scan using u_pkey on u  (cost=0.42..1.05 rows=1 width=4)`
	plans, err := ParsePlanArtifact(raw, "postgres")
	if err != nil {
		t.Fatalf("解析失败：%v", err)
	}
	for _, n := range plans[0].Nodes {
		if n.Table == "t" && n.ActualRows != nil {
			t.Errorf("Never executed 应留空实际行数，实际 %v", *n.ActualRows)
		}
	}
	if planHasID(AnalyzeSQL("SELECT 1", "inline.sql", planTestCfg(),
		AnalyzeOptions{PlanArtifact: raw, PlanFormat: "postgres"}).Findings, "SQL049") {
		t.Errorf("未执行的分支不应报行数偏离")
	}
}

func TestPlanBindingDoesNotGuessLine(t *testing.T) {
	res := AnalyzeSQL("SELECT /* 第一条 */ 1;\n"+testShowPlanSQL,
		"inline.sql", planTestCfg(),
		AnalyzeOptions{Dialect: DialectSQLServer, PlanArtifact: testShowPlanXML, PlanFormat: "xml"})
	if res.Plan == nil {
		t.Fatalf("应解析出计划树")
	}
	var found bool
	for _, f := range res.Findings {
		if f.Evidence["source"] != "showplan-xml" {
			continue
		}
		found = true
		if f.Line != 2 || f.StmtIndex != 2 {
			t.Errorf("按 StatementText 应对到第 2 条语句，实际 line=%d stmt=%d", f.Line, f.StmtIndex)
		}
	}
	if !found {
		t.Fatalf("未产生计划类发现项：%v", planIDs(res.Findings))
	}

	// 制品文本与 SQL 对不上，且脚本里有多条语句：不给定位，只标注未对回。
	other := strings.Replace(testShowPlanXML,
		"SELECT o.id, c.name FROM dbo.t_order o JOIN dbo.t_customer c",
		"SELECT x.a FROM dbo.t_other x JOIN dbo.t_b y", 1)
	res = AnalyzeSQL("SELECT * FROM t_order;\nSELECT * FROM t_item;", "inline.sql", planTestCfg(),
		AnalyzeOptions{Dialect: DialectSQLServer, PlanArtifact: other, PlanFormat: "xml"})
	var n int
	for _, f := range res.Findings {
		if f.Evidence["source"] != "showplan-xml" {
			continue
		}
		n++
		if f.StmtIndex != 0 || !strings.Contains(f.Message, "未能对回") {
			t.Errorf("对不上 SQL 时应标注未对回，实际 stmt=%d msg=%q", f.StmtIndex, f.Message)
		}
	}
	if n == 0 {
		t.Fatalf("未产生计划类发现项：%v", planIDs(res.Findings))
	}
	if !strings.Contains(res.PlanNote, "未对回") {
		t.Errorf("planNote 应说明未对回，实际 %q", res.PlanNote)
	}
}
