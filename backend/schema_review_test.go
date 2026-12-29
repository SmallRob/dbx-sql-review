package main

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"

	dbxpluginsdk "github.com/t8y2/dbx/plugins/sdk/go/dbx-plugin-sdk"
)

func TestSchemaModelMySQLDDL(t *testing.T) {
	files := []batchInput{{Path: "V1__init.sql", Content: `
CREATE TABLE orders (
  id BIGINT NOT NULL PRIMARY KEY AUTO_INCREMENT,
  order_no VARCHAR(32) NOT NULL,
  amount DOUBLE,
  buyer_id BIGINT NOT NULL,
  created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
  remark TEXT,
  KEY idx_buyer (buyer_id),
  CONSTRAINT fk_buyer FOREIGN KEY (buyer_id) REFERENCES users(id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

CREATE TABLE order_items (
  id BIGINT NOT NULL PRIMARY KEY,
  order_id BIGINT NOT NULL,
  price DECIMAL(12,2) NOT NULL
);
`}}
	model := BuildSchemaModel(files, DialectMySQL)
	if len(model.Tables) != 2 {
		t.Fatalf("应解析出 2 张表，实际 %d", len(model.Tables))
	}
	orders := model.Tables["orders"]
	if orders == nil {
		t.Fatal("orders 表缺失")
	}
	if len(orders.PrimaryKey) == 0 {
		t.Error("orders 应识别到主键")
	}
	if len(orders.Columns) != 6 {
		t.Errorf("orders 列数应为 6，实际 %d", len(orders.Columns))
	}
	if orders.Engine != "innodb" || orders.Charset != "utf8mb4" {
		t.Errorf("表级属性未解析: engine=%s charset=%s", orders.Engine, orders.Charset)
	}
	if len(model.Refs) != 1 || model.Refs[0].ToTable != "users" {
		t.Errorf("外键未解析: %+v", model.Refs)
	}
	if len(model.Indexes) != 1 {
		t.Errorf("索引数应为 1（orders.idx_buyer），实际 %d", len(model.Indexes))
	}
}

func TestSchemaReviewFindings(t *testing.T) {
	files := []batchInput{{Path: "V1__init.sql", Content: `
CREATE TABLE users (
  user_id BIGINT NOT NULL,
  amount DOUBLE,
  status VARCHAR(8),
  created_at TIMESTAMP
) ENGINE=MyISAM DEFAULT CHARSET=latin1;

CREATE TABLE users (
  id BIGINT NOT NULL PRIMARY KEY
);
`}}
	model := BuildSchemaModel(files, DialectMySQL)
	report := RunSchemaReview(model, defaultConfig().Rules, SchemaConfig{Enabled: true})

	ids := map[string]bool{}
	for _, f := range report.Findings {
		ids[f.RuleID] = true
	}
	// ARCH005 字符集非 utf8mb4；ARCH006 引擎非 innodb；ARCH011 金额浮点；
	// ARCH032 重复定义；第二份定义补回主键，故第一张表不再报 ARCH001。
	for _, want := range []string{"ARCH005", "ARCH006", "ARCH011", "ARCH032"} {
		if !ids[want] {
			t.Errorf("应命中 %s，实际命中：%v", want, ids)
		}
	}
	if report.Score < 0 || report.Score > 100 {
		t.Errorf("架构分越界: %d", report.Score)
	}
	if report.Stats.Tables != 1 {
		t.Errorf("统计表数应为 1（重复定义合并），实际 %d", report.Stats.Tables)
	}
	if report.Stats.Findings != len(report.Findings) {
		t.Error("Stats.Findings 与 Findings 数量不一致")
	}
	// 评分必须独立：架构报告不改动既有六维质量分（这里只校验结构可序列化）。
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("报告序列化失败: %v", err)
	}
	if !strings.Contains(string(raw), "score") || !strings.Contains(string(raw), "findings") {
		t.Error("JSON 缺少核心字段")
	}
}

func TestSchemaReviewDisabledByConfig(t *testing.T) {
	files := []batchInput{{Path: "V1.sql", Content: `CREATE TABLE t (id BIGINT);`}}
	cfg := defaultConfig().Rules
	cfg.Disabled = []string{"ARCH001"}
	model := BuildSchemaModel(files, DialectMySQL)
	report := RunSchemaReview(model, cfg, SchemaConfig{Enabled: true})
	for _, f := range report.Findings {
		if f.RuleID == "ARCH001" {
			t.Error("被禁用的 ARCH001 不应命中")
		}
	}
}

func TestSchemaReviewPostgresTypes(t *testing.T) {
	files := []batchInput{{Path: "V1.sql", Content: `
CREATE TABLE events (
  id BIGINT PRIMARY KEY,
  payload JSON,
  created_at TIMESTAMP WITHOUT TIME ZONE
);
`}}
	model := BuildSchemaModel(files, DialectPostgreSQL)
	report := RunSchemaReview(model, defaultConfig().Rules, SchemaConfig{Enabled: true})
	ids := map[string]bool{}
	for _, f := range report.Findings {
		ids[f.RuleID] = true
	}
	if !ids["ARCH014"] {
		t.Error("PG 无时区时间列应命中 ARCH014")
		for _, f := range report.Findings {
			t.Logf("%s: %s", f.RuleID, f.Message)
		}
	}
	if !ids["ARCH015"] {
		t.Error("PG JSON 应命中 ARCH015（建议 JSONB）")
	}
}

func TestSchemaCycleFK(t *testing.T) {
	files := []batchInput{{Path: "V1.sql", Content: `
CREATE TABLE a (id BIGINT PRIMARY KEY, b_id BIGINT);
CREATE TABLE b (id BIGINT PRIMARY KEY, a_id BIGINT);
ALTER TABLE a ADD CONSTRAINT fk_ab FOREIGN KEY (b_id) REFERENCES b(id);
ALTER TABLE b ADD CONSTRAINT fk_ba FOREIGN KEY (a_id) REFERENCES a(id);
`}}
	model := BuildSchemaModel(files, DialectMySQL)
	report := RunSchemaReview(model, defaultConfig().Rules, SchemaConfig{Enabled: true})
	hasCycle := false
	for _, f := range report.Findings {
		if f.RuleID == "ARCH027" {
			hasCycle = true
		}
	}
	if !hasCycle {
		t.Error("循环外键应命中 ARCH027")
	}
}

func keys(m map[string]bool) []string {
	out := []string{}
	for k := range m {
		out = append(out, k)
	}
	return out
}

// 回归：单条 CREATE TABLE 不得触发 ARCH032（AddTable/markCreate 曾双重计数）。
func TestSchemaNoFalseDuplicateCreate(t *testing.T) {
	files := []batchInput{{Path: "V1__init.sql", Content: `
CREATE TABLE t_order (
  id BIGINT NOT NULL PRIMARY KEY AUTO_INCREMENT,
  order_no VARCHAR(32) NOT NULL,
  amount DECIMAL(12,2) NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
`}}
	model := BuildSchemaModel(files, DialectMySQL)
	report := RunSchemaReview(model, defaultConfig().Rules, SchemaConfig{Enabled: true})
	for _, f := range report.Findings {
		if f.RuleID == "ARCH032" {
			t.Errorf("单次 CREATE 不应报 ARCH032，实际：%s", f.Message)
		}
	}
}

// 回归：CREATE TABLE 的 NOT NULL 列不报 ARCH029；ALTER ADD 的才报。
func TestSchemaARCH029OnlyForAlter(t *testing.T) {
	files := []batchInput{{Path: "V1__a.sql", Content: `
CREATE TABLE t_user (id BIGINT PRIMARY KEY, name VARCHAR(32) NOT NULL);
ALTER TABLE t_user ADD COLUMN nickname VARCHAR(32) NOT NULL;
`}}
	model := BuildSchemaModel(files, DialectMySQL)
	report := RunSchemaReview(model, defaultConfig().Rules, SchemaConfig{Enabled: true})
	var arch029 []SchemaFinding
	for _, f := range report.Findings {
		if f.RuleID == "ARCH029" {
			arch029 = append(arch029, f)
		}
	}
	if len(arch029) != 1 || !strings.Contains(arch029[0].Message, "nickname") {
		t.Errorf("ARCH029 应只命中 ALTER ADD 的 nickname 列，实际：%v", arch029)
	}
}

// 回归：自动方言下，首个文件判定为 MySQL 后不允许被后续 sqlite 文件翻转。
func TestSchemaDialectLockedByFirstFile(t *testing.T) {
	files := []batchInput{
		{Path: "V1__a.sql", Content: "CREATE TABLE a (id BIGINT PRIMARY KEY) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;"},
		{Path: "deploy/sqlite/sql/V1__b.sql", Content: "CREATE TABLE b (id INTEGER PRIMARY KEY);"},
	}
	model := BuildSchemaModel(files, "")
	if model.Dialect != DialectMySQL {
		t.Errorf("模型方言应锁定为首个文件的 mysql，实际 %q", model.Dialect)
	}
}

// 回归：别名限定列引用（o.buyer_id）不得对别名表报 ARCH023。
func TestSchemaPredicateAliasNotReported(t *testing.T) {
	files := []batchInput{{Path: "V2__dml.sql", Content: `
CREATE TABLE orders (id BIGINT PRIMARY KEY, status VARCHAR(8), buyer_id BIGINT);
UPDATE orders o SET status = 'x' WHERE o.buyer_id = 1 AND o.status = 'y';
`}}
	model := BuildSchemaModel(files, DialectMySQL)
	report := RunSchemaReview(model, defaultConfig().Rules, SchemaConfig{Enabled: true})
	for _, f := range report.Findings {
		if f.RuleID == "ARCH023" && strings.Contains(f.Message, "表 o ") {
			t.Errorf("别名 o 不应被当成表名报 ARCH023：%s", f.Message)
		}
	}
}

// 回归：ALTER COLUMN SET NOT NULL 不得把列类型污染成 "SET"。
func TestSchemaAlterColumnDoesNotCorruptType(t *testing.T) {
	files := []batchInput{{Path: "V3__alt.sql", Content: `
CREATE TABLE t_user (id BIGINT PRIMARY KEY, code VARCHAR(32) NULL);
ALTER TABLE t_user ALTER COLUMN code SET NOT NULL;
`}}
	model := BuildSchemaModel(files, DialectMySQL)
	tu := model.Tables["t_user"]
	if tu == nil {
		t.Fatal("t_user 缺失")
	}
	c := tu.Column("code")
	if c == nil {
		t.Fatal("code 列缺失")
	}
	if c.RawType != "VARCHAR(32)" {
		t.Errorf("ALTER COLUMN 不应破坏列类型，实际 RawType=%q", c.RawType)
	}
	if c.Nullable {
		t.Error("SET NOT NULL 后应不可空")
	}
}

// 回归：表级 COMMENT='x' 可解析；列级 COMMENT 不再覆盖表注释。
func TestSchemaTableCommentParsing(t *testing.T) {
	files := []batchInput{{Path: "V1.sql", Content: `
CREATE TABLE t_c (id BIGINT PRIMARY KEY COMMENT '主键'
) COMMENT='订单表' ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
`}}
	model := BuildSchemaModel(files, DialectMySQL)
	if got := model.Tables["t_c"].Comment; got != "订单表" {
		t.Errorf("表注释应为「订单表」，实际 %q", got)
	}
}

func TestSchemaToolDispatch(t *testing.T) {
	p := &plugin{reviews: newReviewStore()}
	out, err := p.dispatchTool("sql_schema_review", map[string]any{
		"sql": `CREATE TABLE t (id BIGINT NOT NULL, amount DOUBLE, status VARCHAR(8));`,
	})
	if err != nil {
		t.Fatalf("sql_schema_review: %v", err)
	}
	m := out.(map[string]any)
	arch, ok := m["architecture"].(*ArchitectureReport)
	if !ok {
		t.Fatalf("architecture 类型错误: %T", m["architecture"])
	}
	if arch.Stats.Tables != 1 {
		t.Errorf("应识别 1 张表，实际 %d", arch.Stats.Tables)
	}
}

// ---------------- 0.2.x/0.3.0 补强回归 ----------------

// CHANGE COLUMN：重命名 + 重定义，旧列名不得残留。
func TestSchemaChangeColumnRename(t *testing.T) {
	files := []batchInput{{Path: "V1.sql", Content: `
CREATE TABLE t_user (id BIGINT PRIMARY KEY, old_name VARCHAR(32) NOT NULL);
ALTER TABLE t_user CHANGE COLUMN old_name new_name VARCHAR(64) NOT NULL;
`}}
	model := BuildSchemaModel(files, DialectMySQL)
	tu := model.Tables["t_user"]
	if tu == nil {
		t.Fatal("t_user 缺失")
	}
	if tu.Column("old_name") != nil {
		t.Error("旧列名不应残留在模型中")
	}
	c := tu.Column("new_name")
	if c == nil {
		t.Fatal("新列名缺失")
	}
	if c.RawType != "VARCHAR(64)" {
		t.Errorf("新列类型应为 VARCHAR(64)，实际 %q", c.RawType)
	}
}

// 多列外键：FromColumns 保留完整列清单；引用侧建复合索引后 ARCH020 不误报。
func TestSchemaMultiColumnFK(t *testing.T) {
	files := []batchInput{{Path: "V1.sql", Content: `
CREATE TABLE t_order_item (
  order_id BIGINT NOT NULL,
  item_no INT NOT NULL,
  PRIMARY KEY (order_id, item_no)
);
CREATE TABLE t_shipment (
  order_id BIGINT NOT NULL,
  item_no INT NOT NULL,
  KEY idx_ship (order_id, item_no),
  CONSTRAINT fk_si FOREIGN KEY (order_id, item_no) REFERENCES t_order_item (order_id, item_no)
);
`}}
	model := BuildSchemaModel(files, DialectMySQL)
	report := RunSchemaReview(model, defaultConfig().Rules, SchemaConfig{Enabled: true})
	for _, f := range report.Findings {
		if f.RuleID == "ARCH020" {
			t.Errorf("复合索引已覆盖外键列，不应报 ARCH020：%s", f.Message)
		}
	}
	var fk *Reference
	for i := range model.Refs {
		if model.Refs[i].FromTable == "t_shipment" {
			fk = &model.Refs[i]
		}
	}
	if fk == nil || fk.FromColumns != "order_id,item_no" {
		t.Errorf("多列外键 FromColumns 应为 order_id,item_no，实际 %+v", fk)
	}
}

// 列级 REFERENCES（SQLite/标准语法）应进入关系规则；引用列有索引时 ARCH020 不报。
func TestSchemaColumnLevelReferences(t *testing.T) {
	files := []batchInput{{Path: "V1.sql", Content: `
CREATE TABLE t_order (id BIGINT PRIMARY KEY);
CREATE TABLE t_line (
  id BIGINT PRIMARY KEY,
  order_id BIGINT REFERENCES t_order (id),
  KEY idx_order (order_id)
);
`}}
	model := BuildSchemaModel(files, DialectMySQL)
	if len(model.Refs) != 1 || model.Refs[0].ToTable != "t_order" {
		t.Fatalf("列级 REFERENCES 未解析: %+v", model.Refs)
	}
	report := RunSchemaReview(model, defaultConfig().Rules, SchemaConfig{Enabled: true})
	found := map[string]bool{}
	for _, f := range report.Findings {
		found[f.RuleID] = true
	}
	if found["ARCH020"] {
		t.Error("引用列已有索引，不应报 ARCH020")
	}
	if found["ARCH025"] {
		t.Error("目标表 t_order 在批次内，不应报 ARCH025")
	}
}

// RENAME：ALTER TABLE a RENAME TO b 与 RENAME TABLE a TO b 都要同步 VDD 键。
func TestSchemaRenameTable(t *testing.T) {
	files := []batchInput{{Path: "V1.sql", Content: `
CREATE TABLE a (id BIGINT PRIMARY KEY);
CREATE TABLE c (a_id BIGINT, CONSTRAINT fk_c FOREIGN KEY (a_id) REFERENCES a (id));
ALTER TABLE a RENAME TO b;
RENAME TABLE c TO d;
`}}
	model := BuildSchemaModel(files, DialectMySQL)
	if _, ok := model.Tables["a"]; ok {
		t.Error("旧键 a 不应残留")
	}
	if _, ok := model.Tables["b"]; !ok {
		t.Error("ALTER RENAME 后应有表 b")
	}
	if _, ok := model.Tables["d"]; !ok {
		t.Error("RENAME TABLE 后应有表 d")
	}
	for i := range model.Refs {
		if model.Refs[i].ToTable == "a" {
			t.Errorf("外键引用未同步改名：%+v", model.Refs[i])
		}
	}
}

// ARCH016：跨表同名索引不再误报；同表同名仍报。
func TestSchemaARCH016PerTable(t *testing.T) {
	files := []batchInput{{Path: "V1.sql", Content: `
CREATE TABLE a (id BIGINT PRIMARY KEY, x INT, KEY idx_x (x));
CREATE TABLE b (id BIGINT PRIMARY KEY, x INT, KEY idx_x (x));
CREATE TABLE c (id BIGINT PRIMARY KEY, y INT, KEY idx_y (y), KEY idx_y (y));
`}}
	model := BuildSchemaModel(files, DialectMySQL)
	report := RunSchemaReview(model, defaultConfig().Rules, SchemaConfig{Enabled: true})
	for _, f := range report.Findings {
		if f.RuleID == "ARCH016" {
			if !strings.Contains(f.Message, "表 c") {
				t.Errorf("跨表同名索引不应报 ARCH016：%s", f.Message)
			}
		}
	}
}

// ARCH023：别名限定列要归还到真实表；真实表缺索引仍要报。
func TestSchemaPredicateAliasMapping(t *testing.T) {
	files := []batchInput{{Path: "V2__dml.sql", Content: `
CREATE TABLE orders (id BIGINT PRIMARY KEY, status VARCHAR(8), buyer_id BIGINT);
UPDATE orders o SET status = 'x' WHERE o.buyer_id = 1 AND o.status = 'y';
UPDATE orders SET status = 'z' WHERE orders.buyer_id = 2 AND orders.buyer_id = 3;
`}}
	model := BuildSchemaModel(files, DialectMySQL)
	report := RunSchemaReview(model, defaultConfig().Rules, SchemaConfig{Enabled: true})
	var arch023 []SchemaFinding
	for _, f := range report.Findings {
		if f.RuleID == "ARCH023" {
			arch023 = append(arch023, f)
		}
	}
	if len(arch023) != 1 || !strings.Contains(arch023[0].Message, "表 orders") {
		t.Errorf("别名应映射到 orders 且只报一条 ARCH023，实际：%v", arch023)
	}
}

// ---------------- v0.3.1 回归：模型失真与误报 ----------------

func schemaRuleIDs(r *ArchitectureReport) map[string]int {
	out := map[string]int{}
	for _, f := range r.Findings {
		out[f.RuleID]++
	}
	return out
}

func schemaMessages(r *ArchitectureReport, rule string) []string {
	out := []string{}
	for _, f := range r.Findings {
		if f.RuleID == rule {
			out = append(out, f.Message)
		}
	}
	return out
}

func schemaIndexNames(model *SchemaModel) []string {
	out := []string{}
	for _, idx := range model.Indexes {
		out = append(out, idx.Name)
	}
	sort.Strings(out)
	return out
}

func modelTableNames(model *SchemaModel) []string {
	out := []string{}
	for name := range model.Tables {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func schemaRun(sql string, d Dialect, sc SchemaConfig) (*SchemaModel, *ArchitectureReport) {
	model := BuildSchemaModel([]batchInput{{Path: "V1.sql", Content: sql}}, d)
	return model, RunSchemaReview(model, defaultConfig().Rules, sc)
}

// 回归：RENAME COLUMN / RENAME INDEX 曾被当成改表名，表 orders 会消失、凭空多出表 state。
func TestSchemaRenameColumnIsNotTableRename(t *testing.T) {
	model := BuildSchemaModel([]batchInput{{Path: "V2.sql", Content: `
CREATE TABLE orders (id BIGINT PRIMARY KEY, status VARCHAR(10) NOT NULL, KEY idx_status (status));
ALTER TABLE orders RENAME COLUMN status TO state;
ALTER TABLE orders RENAME INDEX idx_status TO idx_state;
`}}, DialectPostgreSQL)
	orders := model.Tables["orders"]
	if orders == nil {
		t.Fatalf("表 orders 不应消失，实际表：%v", modelTableNames(model))
	}
	if _, ghost := model.Tables["state"]; ghost {
		t.Error("RENAME COLUMN 不得把列名当成新表名")
	}
	if orders.Column("status") != nil || orders.Column("state") == nil {
		t.Errorf("列应从 status 改为 state，实际：%+v", orders.Columns)
	}
	if got := schemaIndexNames(model); strings.Join(got, ",") != "idx_state" {
		t.Errorf("索引应改名为 idx_state，实际 %v", got)
	}
	if len(model.Indexes) == 1 && strings.Join(model.Indexes[0].Columns, ",") != "state" {
		t.Errorf("索引列应同步改名，实际 %v", model.Indexes[0].Columns)
	}
	// PostgreSQL 的 ALTER TABLE a RENAME b（省略 TO）仍然是改表名。
	model2 := BuildSchemaModel([]batchInput{{Path: "V3.sql", Content: `
CREATE TABLE a (id BIGINT PRIMARY KEY);
ALTER TABLE a RENAME b;
`}}, DialectPostgreSQL)
	if model2.Tables["b"] == nil || model2.Tables["a"] != nil {
		t.Errorf("ALTER TABLE a RENAME b 应改表名，实际：%v", model2.Tables)
	}
}

// 回归：DROP INDEX / DROP FOREIGN KEY / DROP CONSTRAINT / DROP PRIMARY KEY / DROP COLUMN 曾不生效，
// 已删对象继续留在 VDD 里触发 ARCH017/020/025。
func TestSchemaDropRemovesObjectsFromVDD(t *testing.T) {
	model, report := schemaRun(`
CREATE TABLE t (id BIGINT PRIMARY KEY, a INT, b INT, KEY idx_a (a), KEY idx_b (b));
CREATE TABLE c (id BIGINT PRIMARY KEY, t_id BIGINT, CONSTRAINT fk_c_t FOREIGN KEY (t_id) REFERENCES t(id), KEY idx_c_t (t_id));
ALTER TABLE t ADD INDEX idx_ab (a, b);
ALTER TABLE t DROP INDEX idx_a;
ALTER TABLE c DROP FOREIGN KEY fk_c_t;
`, DialectMySQL, SchemaConfig{Enabled: true})
	if got := strings.Join(schemaIndexNames(model), ","); got != "idx_ab,idx_b,idx_c_t" {
		t.Errorf("已删索引 idx_a 不应残留，实际 %s", got)
	}
	if len(model.Refs) != 0 {
		t.Errorf("已删外键不应残留，实际 %+v", model.Refs)
	}
	if ids := schemaRuleIDs(report); ids["ARCH017"] > 0 || ids["ARCH020"] > 0 || ids["ARCH025"] > 0 {
		t.Errorf("已删对象不应再触发规则，实际 %v", ids)
	}

	// PostgreSQL：DROP CONSTRAINT [IF EXISTS] 按约束名移除外键与主键；DROP INDEX 是独立语句。
	model2, report2 := schemaRun(`
CREATE TABLE p (id BIGINT, x INT, CONSTRAINT pk_p PRIMARY KEY (id));
CREATE TABLE q (id BIGINT PRIMARY KEY, p_id BIGINT, CONSTRAINT fk_q_p FOREIGN KEY (p_id) REFERENCES p(id));
CREATE INDEX idx_q_p ON q (p_id);
ALTER TABLE q DROP CONSTRAINT IF EXISTS fk_q_p;
DROP INDEX IF EXISTS idx_q_p;
ALTER TABLE p DROP CONSTRAINT pk_p;
`, DialectPostgreSQL, SchemaConfig{Enabled: true})
	if len(model2.Refs) != 0 || len(model2.Indexes) != 0 {
		t.Errorf("DROP CONSTRAINT / DROP INDEX 未生效：refs=%+v indexes=%+v", model2.Refs, model2.Indexes)
	}
	if schemaRuleIDs(report2)["ARCH001"] == 0 {
		t.Error("DROP CONSTRAINT 移除主键后应报 ARCH001")
	}

	// MySQL：DROP PRIMARY KEY；DROP COLUMN 连带移除只含该列的索引、裁剪复合索引。
	model3, _ := schemaRun(`
CREATE TABLE t (id BIGINT, a INT, b INT, PRIMARY KEY (id), KEY idx_a (a), KEY idx_ab (a, b));
ALTER TABLE t DROP PRIMARY KEY;
ALTER TABLE t DROP COLUMN a;
`, DialectMySQL, SchemaConfig{Enabled: true})
	t3 := model3.Tables["t"]
	if len(t3.PrimaryKey) != 0 {
		t.Errorf("DROP PRIMARY KEY 未生效：%v", t3.PrimaryKey)
	}
	if got := strings.Join(schemaIndexNames(model3), ","); got != "idx_ab" {
		t.Errorf("删列后只含该列的索引应移除，实际 %s", got)
	}
	if cols := model3.Indexes[0].Columns; strings.Join(cols, ",") != "b" {
		t.Errorf("复合索引应裁掉被删的列，实际 %v", cols)
	}

	// ALTER ADD INDEX 曾不记索引名，后续 DROP INDEX 无法在 VDD 里定位。
	model4, _ := schemaRun(`
CREATE TABLE t (a INT);
ALTER TABLE t ADD INDEX idx_t_a (a);
ALTER TABLE t ADD UNIQUE KEY uk_t_a (a);
ALTER TABLE t DROP INDEX idx_t_a;
`, DialectMySQL, SchemaConfig{Enabled: true})
	if got := strings.Join(schemaIndexNames(model4), ","); got != "uk_t_a" {
		t.Errorf("ALTER ADD INDEX 应记名并支持 DROP，实际 %s", got)
	}

	// DROP TABLE 后同名重建：旧表不得残留，也不算 ARCH032 重复定义。
	_, report5 := schemaRun(`
CREATE TABLE t (id BIGINT);
DROP TABLE IF EXISTS t;
CREATE TABLE t (id BIGINT PRIMARY KEY, x INT);
`, DialectMySQL, SchemaConfig{Enabled: true})
	if ids := schemaRuleIDs(report5); ids["ARCH032"] > 0 || ids["ARCH001"] > 0 {
		t.Errorf("DROP TABLE 后重建不应报重复定义/缺主键，实际 %v", ids)
	}
}

// 回归：自引用外键（parent_id → 本表）是树形结构的常规写法，不是循环依赖。
func TestSchemaSelfReferenceFKIsNotCycle(t *testing.T) {
	_, report := schemaRun(`
CREATE TABLE category (id BIGINT PRIMARY KEY, parent_id BIGINT,
  CONSTRAINT fk_cat_parent FOREIGN KEY (parent_id) REFERENCES category(id), KEY idx_cat_parent (parent_id));
`, DialectMySQL, SchemaConfig{Enabled: true})
	for _, m := range schemaMessages(report, "ARCH027") {
		t.Errorf("自引用外键不应报循环依赖：%s", m)
	}
}

// 回归：config.schema.wideTableColumns 曾只存不用，引擎里写死 50。
func TestSchemaWideTableThresholdFromConfig(t *testing.T) {
	cols := []string{}
	for i := 0; i < 12; i++ {
		cols = append(cols, fmt.Sprintf("c%d INT", i))
	}
	ddl := "CREATE TABLE t (id BIGINT PRIMARY KEY, " + strings.Join(cols, ", ") + ");"
	_, tight := schemaRun(ddl, DialectMySQL, SchemaConfig{Enabled: true, WideTableCols: 10})
	if len(schemaMessages(tight, "ARCH007")) != 1 {
		t.Errorf("阈值 10 时 13 列应命中 ARCH007，实际 %v", tight.Findings)
	}
	_, dflt := schemaRun(ddl, DialectMySQL, SchemaConfig{Enabled: true})
	if len(schemaMessages(dflt, "ARCH007")) != 0 {
		t.Error("默认阈值 50 时不应命中 ARCH007")
	}
	_, off := schemaRun(ddl, DialectMySQL, SchemaConfig{})
	if len(off.Findings) != 0 {
		t.Errorf("schema.enabled=false 时不产出架构 finding，实际 %d 条", len(off.Findings))
	}
}

// 回归：外键列顺序与索引列顺序不同。InnoDB 要求外键列按顺序构成索引最左前缀；PG/SQL Server/SQLite 不要求。
func TestSchemaFKIndexOrderByDialect(t *testing.T) {
	sql := `
CREATE TABLE p (a INT, b INT, PRIMARY KEY (b, a));
CREATE TABLE c (id BIGINT PRIMARY KEY, a INT, b INT,
  CONSTRAINT fk_c_p FOREIGN KEY (b, a) REFERENCES p(b, a), KEY idx_c_ab (a, b));
`
	_, my := schemaRun(sql, DialectMySQL, SchemaConfig{Enabled: true})
	if len(schemaMessages(my, "ARCH020")) != 1 {
		t.Errorf("MySQL：外键 (b,a) 用不上索引 (a,b)，应报 ARCH020，实际 %v", my.Findings)
	}
	_, pg := schemaRun(sql, DialectPostgreSQL, SchemaConfig{Enabled: true})
	if len(schemaMessages(pg, "ARCH020")) != 0 {
		t.Errorf("PostgreSQL：同一索引覆盖全部外键列即可，不应报 ARCH020")
	}
}

// ---------------- v0.3.1 回归：谓词采集 ----------------

const schemaPredicateDDL = `
CREATE TABLE t (id BIGINT PRIMARY KEY, status INT, flag INT, created_at DATETIME, amount DECIMAL(10,2), name VARCHAR(64));
CREATE TABLE u (id BIGINT PRIMARY KEY, tid BIGINT, kind VARCHAR(8), status INT);
`

// predKey 把一条谓词编成 table.column|op|func|WJO，便于按集合断言。
func predKey(p PredicateUsage) string {
	role := ""
	if p.Where {
		role += "W"
	}
	if p.Join {
		role += "J"
	}
	if p.Order {
		role += "O"
	}
	return fmt.Sprintf("%s.%s|%s|%s|%s", p.Table, p.Column, p.Op, p.Func, role)
}

func schemaPredicates(sql string, d Dialect) []string {
	model := BuildSchemaModel([]batchInput{{Path: "V2__dml.sql", Content: schemaPredicateDDL + "\n" + sql}}, d)
	out := []string{}
	for _, p := range model.Predicates {
		out = append(out, predKey(p))
	}
	sort.Strings(out)
	return out
}

func TestSchemaPredicateCollection(t *testing.T) {
	cases := []struct {
		name, sql, dialect string
		want               []string
	}{
		{"函数包裹列（曾被括号整体跳过）",
			"SELECT * FROM t o WHERE DATE(o.created_at) = '2024-01-01';", "mysql",
			[]string{"t.created_at||DATE|W"}},
		{"括号分组条件（曾被整体跳过）",
			"SELECT * FROM t o WHERE (o.status = 1);", "mysql",
			[]string{"t.status|=||W"}},
		{"未限定列的 UPDATE：SET 里的列不算谓词",
			"UPDATE t SET status = 2 WHERE status = 1 AND flag = 0;", "mysql",
			[]string{"t.flag|=||W", "t.status|=||W"}},
		{"带别名的 UPDATE（别名曾不登记）",
			"UPDATE t o SET o.status = 1 WHERE o.flag = 2;", "mysql",
			[]string{"t.flag|=||W"}},
		{"未限定列的 DELETE", "DELETE FROM t WHERE flag = 3;", "mysql",
			[]string{"t.flag|=||W"}},
		{"子查询内的条件", "SELECT * FROM t WHERE flag = 1 AND id IN (SELECT u.tid FROM u WHERE u.kind = 'x');", "mysql",
			[]string{"t.flag|=||W", "t.id|in||W", "u.kind|=||W"}},
		{"相关子查询引用外层别名", "SELECT * FROM t o WHERE EXISTS (SELECT 1 FROM u WHERE u.tid = o.id);", "mysql",
			[]string{"t.id|=||W", "u.tid|=||W"}},
		{"表名/关键字/函数名/日期部分不得混入",
			"SELECT o.name FROM t o WHERE o.created_at > NOW() - INTERVAL 7 DAY AND o.status = 'paid' ORDER BY o.id DESC LIMIT 10;", "mysql",
			[]string{"t.created_at|>||W", "t.id|order||O", "t.status|=||W"}},
		{"JOIN ON 属于连接谓词", "SELECT * FROM t o JOIN u ON u.tid = o.id WHERE o.flag = 1;", "mysql",
			[]string{"t.flag|=||W", "t.id|=||J", "u.tid|=||J"}},
		{"参数占位符与各谓词形态",
			"SELECT * FROM t o WHERE o.status = :st AND o.amount > 5 AND o.name LIKE 'a%' AND o.flag IN (1, 2) AND o.id IS NOT NULL;", "mysql",
			[]string{"t.amount|>||W", "t.flag|in||W", "t.id|is||W", "t.name|like||W", "t.status|=||W"}},
		{"多表都有的未限定列不猜归属", "SELECT * FROM t o JOIN u ON u.tid = o.id WHERE status = 1;", "mysql",
			[]string{"t.id|=||J", "u.tid|=||J"}},
		{"多表中唯一拥有该列的表可以归属", "SELECT * FROM t o JOIN u ON u.tid = o.id WHERE kind = 'x';", "mysql",
			[]string{"t.id|=||J", "u.kind|=||W", "u.tid|=||J"}},
		{"BETWEEN / NOT LIKE", "SELECT * FROM t o WHERE o.amount BETWEEN 1 AND 2 AND o.name NOT LIKE 'x%';", "mysql",
			[]string{"t.amount|between||W", "t.name|like||W"}},
		{"PostgreSQL ::type 造型", "SELECT * FROM t o WHERE o.amount::text = '5';", "postgres",
			[]string{"t.amount|=||W"}},
		{"CASE 表达式里只有真正参与比较的列", "SELECT * FROM t o WHERE (CASE WHEN o.flag = 1 THEN o.status ELSE o.name END) = 'x';", "mysql",
			[]string{"t.flag|=||W"}},
		{"类型化字面量 DATE '…' 不是列", "SELECT * FROM t o WHERE o.created_at > DATE '2024-01-01';", "mysql",
			[]string{"t.created_at|>||W"}},
		{"INSERT … SELECT 的来源表条件", "INSERT INTO u (tid) SELECT id FROM t WHERE t.flag = 1;", "mysql",
			[]string{"t.flag|=||W"}},
		{"UPDATE … FROM（PostgreSQL）", "UPDATE t SET status = 1 FROM u WHERE u.tid = t.id AND u.kind = 'x';", "postgres",
			[]string{"t.id|=||W", "u.kind|=||W", "u.tid|=||W"}},
	}
	for _, c := range cases {
		got := schemaPredicates(c.sql, Dialect(c.dialect))
		if strings.Join(got, "\n") != strings.Join(c.want, "\n") {
			t.Errorf("%s：\n got  %v\n want %v", c.name, got, c.want)
		}
	}
}

// ---------------- v0.3.1 回归：最左前缀与 ARCH021/022 ----------------

// runDML 评审「建表 + 若干条 DML」，返回命中的规则计数。
func runDML(ddl, dml string, d Dialect) map[string]int {
	_, report := schemaRun(ddl+"\n"+dml, d, SchemaConfig{Enabled: true})
	return schemaRuleIDs(report)
}

// 回归：覆盖判定曾只看「列是否出现在某个索引里」，(a,b) 索引让单独过滤的 b 被当成已覆盖。
func TestSchemaLeftmostPrefixCoverage(t *testing.T) {
	ddl := "CREATE TABLE t (id BIGINT PRIMARY KEY, a INT, b INT, KEY idx_ab (a, b));"
	both := "SELECT * FROM t o WHERE o.a = 1 AND o.b = 2;\nSELECT * FROM t o WHERE o.a = 3 AND o.b = 4;"
	if ids := runDML(ddl, both, DialectMySQL); ids["ARCH023"] > 0 {
		t.Errorf("a=? AND b=? 能用上 (a,b)，不应报 ARCH023，实际 %v", ids)
	}
	onlyB := "SELECT * FROM t o WHERE o.b = 2;\nSELECT * FROM t o WHERE o.b = 4;"
	if ids := runDML(ddl, onlyB, DialectMySQL); ids["ARCH023"] != 1 {
		t.Errorf("单独过滤 b 用不上 (a,b)，应报 ARCH023，实际 %v", ids)
	}
	// 同一列既有能用上索引的语句、也有用不上的语句：以用不上的为准。
	mixed := "SELECT * FROM t o WHERE o.a = 1 AND o.b = 2;\nSELECT * FROM t o WHERE o.b = 3;\nSELECT * FROM t o WHERE o.b = 4;"
	if ids := runDML(ddl, mixed, DialectMySQL); ids["ARCH023"] != 1 {
		t.Errorf("b 在后两条语句里用不上索引，应报 ARCH023，实际 %v", ids)
	}
	// 函数包裹让索引失效：列是索引首列时归 ARCH021，不再重复报「缺索引」。
	fnDDL := "CREATE TABLE t (id BIGINT PRIMARY KEY, created_at DATETIME, KEY idx_ct (created_at));"
	fn := "SELECT * FROM t o WHERE DATE(o.created_at) = '2024-01-01';\nSELECT * FROM t o WHERE DATE(o.created_at) = '2024-01-02';"
	ids := runDML(fnDDL, fn, DialectMySQL)
	if ids["ARCH021"] != 1 || ids["ARCH023"] != 0 {
		t.Errorf("索引首列被函数包裹应只报 ARCH021，实际 %v", ids)
	}
	// 列上根本没有索引：仍然报覆盖缺口，不再因为函数包裹而漏掉。
	noIdxDDL := "CREATE TABLE t (id BIGINT PRIMARY KEY, created_at DATETIME);"
	if ids := runDML(noIdxDDL, fn, DialectMySQL); ids["ARCH023"] != 1 || ids["ARCH021"] != 0 {
		t.Errorf("无索引列被函数包裹应报 ARCH023，实际 %v", ids)
	}
	// 主键本身就是索引：按主键过滤不应被当成「用不上索引」。
	_, pkOnly := schemaRun("CREATE TABLE t (id BIGINT PRIMARY KEY, a INT);\nSELECT * FROM t WHERE id = 1;\nUPDATE t SET a = 1 WHERE id = 2;\n",
		DialectMySQL, SchemaConfig{Enabled: true})
	if ids := schemaRuleIDs(pkOnly); ids["ARCH023"] != 0 || ids["ARCH021"] != 0 {
		t.Errorf("主键列上的等值过滤用得上主键，不应报 ARCH023/021，实际 %v", ids)
	}

	// 隐式关联列不在复合索引首列：JOIN 用不上。
	impDDL := "CREATE TABLE t (id BIGINT PRIMARY KEY, region INT, user_id BIGINT, KEY idx_region_user (region, user_id));"
	if ids := runDML(impDDL, "", DialectMySQL); ids["ARCH026"] != 1 {
		t.Errorf("user_id 不是索引首列应报 ARCH026，实际 %v", ids)
	}
	leadDDL := "CREATE TABLE t (id BIGINT PRIMARY KEY, region INT, user_id BIGINT, KEY idx_user_region (user_id, region));"
	if ids := runDML(leadDDL, "", DialectMySQL); ids["ARCH026"] != 0 {
		t.Errorf("user_id 是索引首列不应报 ARCH026，实际 %v", ids)
	}
}

// 回归：ARCH021/022 曾只存在于规则目录、从未触发。
func TestSchemaFunctionWrappedAndCompositeOrder(t *testing.T) {
	_, report := schemaRun(`
CREATE TABLE t (id BIGINT PRIMARY KEY, status INT, created_at DATETIME, remark VARCHAR(64),
  KEY idx_ct_status (created_at, status));
SELECT * FROM t o WHERE o.status = 1 AND o.created_at > '2024-01-01';
`, DialectMySQL, SchemaConfig{Enabled: true})
	if len(schemaMessages(report, "ARCH022")) != 1 {
		t.Fatalf("(created_at, status) 遇到 status=? AND created_at>? 应报 ARCH022，实际 %v", report.Findings)
	}
	// 等值列在左、范围列在右：顺序正确，不报。
	_, ok := schemaRun(`
CREATE TABLE t (id BIGINT PRIMARY KEY, status INT, created_at DATETIME, KEY idx_status_ct (status, created_at));
SELECT * FROM t o WHERE o.status = 1 AND o.created_at > '2024-01-01';
`, DialectMySQL, SchemaConfig{Enabled: true})
	if len(schemaMessages(ok, "ARCH022")) != 0 {
		t.Errorf("(status, created_at) 顺序正确不应报 ARCH022")
	}
}

// 回归：ARCH030（在线建索引汇总）与 ARCH031（单文件跨多表变更）曾从未触发。
func TestSchemaIndexBuildAndMultiTableAlter(t *testing.T) {
	init := "CREATE TABLE t (id BIGINT PRIMARY KEY, a INT, b INT);\nCREATE INDEX idx_init ON t (a);\n"
	// want 是汇总后的 finding 条数；wantCount 是 finding 里应出现的处数。
	cases := []struct {
		name      string
		dialect   Dialect
		sql       string
		want      int
		wantCount string
	}{
		{"MySQL 未声明 ALGORITHM/LOCK", DialectMySQL, "CREATE INDEX idx_a ON t (a);\nALTER TABLE t ADD INDEX idx_b (b);", 1, "2 处"},
		{"MySQL 声明在线方式", DialectMySQL, "CREATE INDEX idx_a ON t (a) ALGORITHM=INPLACE, LOCK=NONE;\nALTER TABLE t ADD INDEX idx_b (b), ALGORITHM=INPLACE, LOCK=NONE;", 0, ""},
		{"PostgreSQL 未用 CONCURRENTLY", DialectPostgreSQL, "CREATE INDEX idx_a ON t (a);", 1, "1 处"},
		{"PostgreSQL 用 CONCURRENTLY", DialectPostgreSQL, "CREATE INDEX CONCURRENTLY idx_a ON t (a);", 0, ""},
		{"SQLite 没有可声明的在线选项", DialectSQLite, "CREATE INDEX idx_a ON t (a);", 0, ""},
	}
	for _, c := range cases {
		files := []batchInput{{Path: "V1__init.sql", Content: init}, {Path: "V2__idx.sql", Content: c.sql}}
		model := BuildSchemaModel(files, c.dialect)
		report := RunSchemaReview(model, defaultConfig().Rules, SchemaConfig{Enabled: true})
		msgs := schemaMessages(report, "ARCH030")
		if len(msgs) != c.want || (c.wantCount != "" && !strings.Contains(strings.Join(msgs, " "), c.wantCount)) {
			t.Errorf("%s：ARCH030 期望 %d 条且含 %q，实际 %v", c.name, c.want, c.wantCount, msgs)
		}
	}
	// 初始化脚本里「建表后马上建索引」作用在空表上，不算风险。
	_, fresh := schemaRun(init, DialectMySQL, SchemaConfig{Enabled: true})
	if got := schemaRuleIDs(fresh)["ARCH030"]; got != 0 {
		t.Errorf("新建表上的索引不应计入 ARCH030，实际 %d", got)
	}

	alter := "CREATE TABLE a (id BIGINT PRIMARY KEY);\nCREATE TABLE b (id BIGINT PRIMARY KEY);\nCREATE TABLE c (id BIGINT PRIMARY KEY);\n" +
		"ALTER TABLE a ADD COLUMN x INT;\nALTER TABLE b ADD COLUMN y INT;\nALTER TABLE c ADD COLUMN z INT;"
	_, report := schemaRun(alter, DialectMySQL, SchemaConfig{Enabled: true})
	if len(schemaMessages(report, "ARCH031")) != 1 {
		t.Errorf("单文件 ALTER 3 张表应报 ARCH031，实际 %v", report.Findings)
	}
	two := "CREATE TABLE a (id BIGINT PRIMARY KEY);\nCREATE TABLE b (id BIGINT PRIMARY KEY);\nALTER TABLE a ADD COLUMN x INT;\nALTER TABLE b ADD COLUMN y INT;"
	_, report2 := schemaRun(two, DialectMySQL, SchemaConfig{Enabled: true})
	if len(schemaMessages(report2, "ARCH031")) != 0 {
		t.Error("只 ALTER 2 张表不应报 ARCH031")
	}
}

// 规则目录里的每条 ARCH 规则都必须有能触发它的用例，避免再次出现「只在目录里、从未触发」的死规则。
type schemaFixture struct {
	dialect Dialect
	sql     string
}

func TestSchemaCatalogRulesAreReachable(t *testing.T) {
	reachable := map[string]schemaFixture{
		"ARCH001": {DialectMySQL, "CREATE TABLE t (id BIGINT);"},
		"ARCH002": {DialectMySQL, "CREATE TABLE t (id VARCHAR(36) PRIMARY KEY);"},
		"ARCH003": {DialectMySQL, "CREATE TABLE a (id BIGINT PRIMARY KEY);\nCREATE TABLE b (id VARCHAR(36) PRIMARY KEY);"},
		"ARCH004": {DialectMySQL, "CREATE TABLE t (id BIGINT PRIMARY KEY);"},
		"ARCH005": {DialectMySQL, "CREATE TABLE t (id BIGINT PRIMARY KEY) DEFAULT CHARSET=latin1;"},
		"ARCH006": {DialectMySQL, "CREATE TABLE t (id BIGINT PRIMARY KEY) ENGINE=MyISAM;"},
		"ARCH008": {DialectMySQL, "CREATE TABLE OrderInfo (id BIGINT PRIMARY KEY);"},
		"ARCH009": {DialectSQLServer, "CREATE TABLE [order] (id INT PRIMARY KEY);"},
		"ARCH010": {DialectMySQL, "CREATE TABLE a (user_id BIGINT);\nCREATE TABLE b (user_id VARCHAR(32));"},
		"ARCH011": {DialectMySQL, "CREATE TABLE t (id BIGINT PRIMARY KEY, amount DOUBLE);"},
		"ARCH012": {DialectMySQL, "CREATE TABLE t (id BIGINT PRIMARY KEY, remark TEXT);"},
		"ARCH013": {DialectMySQL, "CREATE TABLE t (id BIGINT PRIMARY KEY, remark VARCHAR(8));"},
		"ARCH014": {DialectPostgreSQL, "CREATE TABLE t (id BIGINT PRIMARY KEY, created_at TIMESTAMP);"},
		"ARCH015": {DialectPostgreSQL, "CREATE TABLE t (id BIGINT PRIMARY KEY, payload JSON);"},
		"ARCH016": {DialectMySQL, "CREATE TABLE t (id BIGINT PRIMARY KEY, a INT, KEY idx_a (a), KEY idx_a (a));"},
		"ARCH017": {DialectMySQL, "CREATE TABLE t (id BIGINT PRIMARY KEY, a INT, b INT, KEY idx_a (a), KEY idx_ab (a, b));"},
		"ARCH018": {DialectMySQL, "CREATE TABLE t (id BIGINT PRIMARY KEY, status INT, KEY idx_status (status));"},
		"ARCH019": {DialectMySQL, "CREATE TABLE t (id BIGINT PRIMARY KEY, a INT, b INT, c INT, d INT, e INT, f INT, g INT, KEY k1 (a), KEY k2 (b), KEY k3 (c), KEY k4 (d), KEY k5 (e), KEY k6 (f), KEY k7 (g));"},
		"ARCH020": {DialectMySQL, "CREATE TABLE p (id BIGINT PRIMARY KEY);\nCREATE TABLE c (id BIGINT PRIMARY KEY, p_id BIGINT, CONSTRAINT fk_c_p FOREIGN KEY (p_id) REFERENCES p(id));"},
		"ARCH021": {DialectMySQL, "CREATE TABLE t (id BIGINT PRIMARY KEY, created_at DATETIME, KEY idx_ct (created_at));\nSELECT * FROM t o WHERE DATE(o.created_at) = '2024-01-01';"},
		"ARCH022": {DialectMySQL, "CREATE TABLE t (id BIGINT PRIMARY KEY, status INT, created_at DATETIME, KEY idx_ct_status (created_at, status));\nSELECT * FROM t o WHERE o.status = 1 AND o.created_at > '2024-01-01';"},
		"ARCH023": {DialectMySQL, "CREATE TABLE t (id BIGINT PRIMARY KEY, buyer_id BIGINT);\nUPDATE t SET x = 1 WHERE buyer_id = 1;\nUPDATE t SET x = 2 WHERE buyer_id = 2;"},
		"ARCH024": {DialectMySQL, "CREATE TABLE orders (id BIGINT PRIMARY KEY, a INT, KEY order_status_a (a));"},
		"ARCH025": {DialectMySQL, "CREATE TABLE c (id BIGINT PRIMARY KEY, p_id BIGINT, CONSTRAINT fk_c_p FOREIGN KEY (p_id) REFERENCES p(id));"},
		"ARCH026": {DialectMySQL, "CREATE TABLE t (id BIGINT PRIMARY KEY, user_id BIGINT);"},
		"ARCH027": {DialectMySQL, "CREATE TABLE a (id BIGINT PRIMARY KEY, b_id BIGINT);\nCREATE TABLE b (id BIGINT PRIMARY KEY, a_id BIGINT);\nALTER TABLE a ADD CONSTRAINT fk_ab FOREIGN KEY (b_id) REFERENCES b(id);\nALTER TABLE b ADD CONSTRAINT fk_ba FOREIGN KEY (a_id) REFERENCES a(id);"},
		"ARCH028": {DialectMySQL, "CREATE TABLE p (id BIGINT PRIMARY KEY);\nCREATE TABLE c (id BIGINT PRIMARY KEY, p_id BIGINT, CONSTRAINT fk_c_p FOREIGN KEY (p_id) REFERENCES p(id) ON DELETE CASCADE);"},
		"ARCH029": {DialectMySQL, "CREATE TABLE t (id BIGINT PRIMARY KEY);\nALTER TABLE t ADD COLUMN nickname VARCHAR(32) NOT NULL;"},
		"ARCH030": {DialectMySQL, "ALTER TABLE t ADD COLUMN b INT;\nCREATE INDEX idx_a ON t (a);"},
		"ARCH031": {DialectMySQL, "CREATE TABLE a (id BIGINT PRIMARY KEY);\nCREATE TABLE b (id BIGINT PRIMARY KEY);\nCREATE TABLE c (id BIGINT PRIMARY KEY);\nALTER TABLE a ADD COLUMN x INT;\nALTER TABLE b ADD COLUMN y INT;\nALTER TABLE c ADD COLUMN z INT;"},
		"ARCH032": {DialectMySQL, "CREATE TABLE t (id BIGINT PRIMARY KEY);\nCREATE TABLE t (id BIGINT PRIMARY KEY);"},
	}
	wide := []string{}
	for i := 0; i < 50; i++ { // 50 列 + 主键 = 51 列，超过默认阈值 50
		wide = append(wide, fmt.Sprintf("c%d INT", i))
	}
	reachable["ARCH007"] = schemaFixture{DialectMySQL, "CREATE TABLE t (id BIGINT PRIMARY KEY, " + strings.Join(wide, ", ") + ");"}

	for _, rule := range schemaRuleCatalog {
		fx, ok := reachable[rule.ID]
		if !ok {
			t.Errorf("规则 %s 没有可达性用例", rule.ID)
			continue
		}
		model := BuildSchemaModel([]batchInput{{Path: "V1.sql", Content: fx.sql}}, fx.dialect)
		report := RunSchemaReview(model, defaultConfig().Rules, SchemaConfig{Enabled: true})
		if schemaRuleIDs(report)[rule.ID] == 0 {
			t.Errorf("规则 %s 应可被触发，实际命中 %v", rule.ID, schemaRuleIDs(report))
		}
	}
}

// ---------------- 0.3.1 遗留项修复回归

func TestSchemaSerialAndIdentityPK(t *testing.T) {
	cases := []struct {
		name string
		d    Dialect
		sql  string
	}{
		{"PG BIGSERIAL", DialectPostgreSQL, "CREATE TABLE t (id BIGSERIAL PRIMARY KEY);"},
		{"PG SERIAL", DialectPostgreSQL, "CREATE TABLE t (id SERIAL PRIMARY KEY);"},
		{"PG bigint + sequence 默认值", DialectPostgreSQL, "CREATE TABLE t (id BIGINT PRIMARY KEY DEFAULT nextval('s'));"},
		{"SQL Server IDENTITY", DialectSQLServer, "CREATE TABLE t (id INT IDENTITY(1,1) PRIMARY KEY);"},
		{"MySQL AUTO_INCREMENT", DialectMySQL, "CREATE TABLE t (id BIGINT AUTO_INCREMENT PRIMARY KEY);"},
	}
	for _, c := range cases {
		_, rep := schemaRun(c.sql, c.d, SchemaConfig{Enabled: true})
		if schemaRuleIDs(rep)["ARCH002"] != 0 {
			t.Errorf("%s：有序自增主键不应报 ARCH002，实际 %v", c.name, schemaMessages(rep, "ARCH002"))
		}
	}
	_, rep := schemaRun("CREATE TABLE t (id VARCHAR(36) PRIMARY KEY);", DialectPostgreSQL, SchemaConfig{Enabled: true})
	if schemaRuleIDs(rep)["ARCH002"] == 0 {
		t.Errorf("UUID 主键仍应报 ARCH002")
	}
}

func TestSchemaPKNotNullAndDefaultKeepsNullable(t *testing.T) {
	for _, sql := range []string{
		"CREATE TABLE t (id BIGINT PRIMARY KEY);",
		"CREATE TABLE t (id BIGINT, name VARCHAR(32), PRIMARY KEY (id));",
		"CREATE TABLE t (id BIGINT, name VARCHAR(32));\nALTER TABLE t ADD PRIMARY KEY (id);",
	} {
		model, rep := schemaRun(sql, DialectMySQL, SchemaConfig{Enabled: true})
		for _, tbl := range model.Tables {
			for _, pk := range tbl.PrimaryKey {
				if c := tbl.Column(pk); c != nil && c.Nullable {
					t.Errorf("%s：主键列 %s 应标记 NOT NULL", sql, pk)
				}
			}
		}
		for _, m := range schemaMessages(rep, "ARCH013") {
			if strings.Contains(m, ".id") {
				t.Errorf("%s：主键列不应出现在 ARCH013：%s", sql, m)
			}
		}
	}

	model, _ := schemaRun("CREATE TABLE t (id BIGINT PRIMARY KEY, status INT DEFAULT 0);",
		DialectMySQL, SchemaConfig{Enabled: true})
	c := model.Tables["t"].Column("status")
	if c == nil {
		t.Fatalf("status 列未建模")
	}
	if !c.Nullable {
		t.Errorf("带 DEFAULT 的列仍是可空列，DEFAULT 不等于 NOT NULL")
	}
	if c.Default == "" {
		t.Errorf("DEFAULT 取值未记录：%+v", c)
	}

	_, rep := schemaRun("CREATE TABLE t (id BIGINT PRIMARY KEY, remark VARCHAR(8));",
		DialectMySQL, SchemaConfig{Enabled: true})
	if schemaRuleIDs(rep)["ARCH013"] == 0 {
		t.Errorf("可空且无默认值的列仍应命中 ARCH013")
	}
}

func TestSchemaSQLServerClusteredIndexParsed(t *testing.T) {
	sql := "CREATE TABLE p (id INT PRIMARY KEY);\n" +
		"CREATE TABLE c (id INT PRIMARY KEY, p_id INT);\n" +
		"ALTER TABLE c ADD CONSTRAINT fk_c_p FOREIGN KEY (p_id) REFERENCES p(id);\n" +
		"CREATE NONCLUSTERED INDEX idx_c_p ON c (p_id);\n" +
		"CREATE CLUSTERED INDEX idx_c_id ON c (id);"
	model, rep := schemaRun(sql, DialectSQLServer, SchemaConfig{Enabled: true})
	got := map[string]bool{}
	for _, n := range schemaIndexNames(model) {
		got[n] = true
	}
	for _, want := range []string{"idx_c_p", "idx_c_id"} {
		if !got[want] {
			t.Errorf("%s 未进入 VDD，实际 %v", want, schemaIndexNames(model))
		}
	}
	if schemaRuleIDs(rep)["ARCH020"] != 0 {
		t.Errorf("外键列已有索引，不应报 ARCH020：%v", schemaMessages(rep, "ARCH020"))
	}
}

func TestSchemaARCH010FKPairTypeAndCollation(t *testing.T) {
	_, rep := schemaRun("CREATE TABLE customers (id BIGINT PRIMARY KEY);\n"+
		"CREATE TABLE orders (id BIGINT PRIMARY KEY, customer_id INT, "+
		"CONSTRAINT fk_o_c FOREIGN KEY (customer_id) REFERENCES customers(id));",
		DialectMySQL, SchemaConfig{Enabled: true})
	if schemaRuleIDs(rep)["ARCH010"] == 0 {
		t.Errorf("外键两端类型不一致应命中 ARCH010，实际 %v", schemaRuleIDs(rep))
	} else if !strings.Contains(strings.Join(schemaMessages(rep, "ARCH010"), "|"), "customer_id") {
		t.Errorf("ARCH010 应指向外键列：%v", schemaMessages(rep, "ARCH010"))
	}

	_, rep = schemaRun("CREATE TABLE a (id BIGINT PRIMARY KEY, code VARCHAR(32) COLLATE utf8mb4_general_ci, KEY idx_a_code (code));\n"+
		"CREATE TABLE b (id BIGINT PRIMARY KEY, ref_code VARCHAR(32) COLLATE utf8mb4_unicode_ci, "+
		"CONSTRAINT fk_b_a FOREIGN KEY (ref_code) REFERENCES a(code));",
		DialectMySQL, SchemaConfig{Enabled: true})
	if schemaRuleIDs(rep)["ARCH010"] == 0 {
		t.Errorf("排序规则不一致应命中 ARCH010，实际 %v", schemaRuleIDs(rep))
	}

	_, rep = schemaRun("CREATE TABLE a (id BIGINT PRIMARY KEY);\n"+
		"CREATE TABLE b (id BIGINT PRIMARY KEY, a_id BIGINT, CONSTRAINT fk_b_a FOREIGN KEY (a_id) REFERENCES a(id));",
		DialectMySQL, SchemaConfig{Enabled: true})
	for _, m := range schemaMessages(rep, "ARCH010") {
		if strings.Contains(m, "fk_b_a") {
			t.Errorf("两端一致的外键不应被报：%s", m)
		}
	}
}

func TestSchemaARCH023AdviceAndNoDuplicateARCH026(t *testing.T) {
	_, rep := schemaRun("CREATE TABLE t (id BIGINT PRIMARY KEY, user_id BIGINT, status INT);\n"+
		"UPDATE t SET a = 1 WHERE user_id = 1;\n"+
		"UPDATE t SET a = 2 WHERE user_id = 2;\n"+
		"UPDATE t SET a = 3 WHERE status = 3;\n"+
		"UPDATE t SET a = 4 WHERE status = 4;",
		DialectMySQL, SchemaConfig{Enabled: true})
	ids := schemaRuleIDs(rep)
	if ids["ARCH023"] == 0 {
		t.Fatalf("热点过滤列应命中 ARCH023，实际 %v", ids)
	}
	for _, m := range schemaMessages(rep, "ARCH026") {
		if strings.Contains(m, "user_id") {
			t.Errorf("ARCH023 已建议给 user_id 建索引，ARCH026 不应重复扣分：%s", m)
		}
	}
	var advice string
	for _, f := range rep.Findings {
		if f.RuleID == "ARCH023" && strings.Contains(f.Message, "status") {
			advice = f.Advice
		}
	}
	if advice == "" {
		t.Fatalf("低区分度列 status 应命中 ARCH023")
	}
	if !strings.Contains(advice, "复合索引") {
		t.Errorf("低区分度列不应被建议单独建索引（与 ARCH018 矛盾）：%s", advice)
	}
}

func TestSchemaFindingsDeterministicAndTruncated(t *testing.T) {
	var sb strings.Builder
	for i := 0; i < 60; i++ {
		fmt.Fprintf(&sb, "CREATE TABLE t%02d (id BIGINT);\n", i)
	}
	sql := sb.String()
	var prev string
	for run := 0; run < 5; run++ {
		_, rep := schemaRun(sql, DialectMySQL, SchemaConfig{Enabled: true})
		blob, err := json.Marshal(rep.Findings)
		if err != nil {
			t.Fatalf("序列化失败：%v", err)
		}
		if run > 0 && string(blob) != prev {
			t.Fatalf("同一份模型的输出在多次运行间不稳定")
		}
		prev = string(blob)
		if run == 0 {
			n := 0
			for _, f := range rep.Findings {
				if f.RuleID == "ARCH001" {
					n++
				}
			}
			if n != 50 {
				t.Errorf("单规则应截断到 50 条，实际 %d", n)
			}
			if rep.Truncated["ARCH001"] != 10 {
				t.Errorf("应记录另有 10 条被截断，实际 %v", rep.Truncated)
			}
		}
	}
}

func TestSchemaReviewHTTPEndpointAudits(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DBX_PLUGIN_DATA_DIR", dir)
	p := &plugin{reviews: newReviewStore(), batches: newBatchStore()}
	if _, err := p.Handle(dbxpluginsdk.RequestContext{}, "schema/review",
		json.RawMessage(`{"sql":"CREATE TABLE t (id BIGINT);"}`), nil); err != nil {
		t.Fatalf("schema/review: %v", err)
	}
	entries := readAudit()
	if len(entries) == 0 {
		t.Fatalf("schema/review 应写审计记录")
	}
	last := entries[len(entries)-1]
	if last.Kind != "schema-review" || last.Findings == 0 {
		t.Errorf("审计记录内容异常：%+v", last)
	}
	// 两条入口都要留痕：MCP 路径此前已经在写。
	if _, err := p.dispatchTool("sql_schema_review",
		map[string]any{"sql": "CREATE TABLE t (id BIGINT);"}); err != nil {
		t.Fatalf("sql_schema_review: %v", err)
	}
	entries = readAudit()
	if len(entries) < 2 || entries[len(entries)-1].Actor != "ai_tool" {
		t.Errorf("MCP 路径也应写审计，实际 %+v", entries)
	}
}

func TestSchemaFKTargetColumnsRecorded(t *testing.T) {
	model, _ := schemaRun("CREATE TABLE customers (id BIGINT PRIMARY KEY);\n"+
		"CREATE TABLE orders (id BIGINT PRIMARY KEY, customer_id BIGINT, "+
		"CONSTRAINT fk_o_c FOREIGN KEY (customer_id) REFERENCES customers(id));",
		DialectMySQL, SchemaConfig{Enabled: true})
	if len(model.Refs) != 1 {
		t.Fatalf("外键未登记：%+v", model.Refs)
	}
	r := model.Refs[0]
	if r.FromColumns != "customer_id" || r.ToColumns != "id" {
		t.Errorf("外键两端列应完整记录，实际 from=%q to=%q", r.FromColumns, r.ToColumns)
	}

	// REFERENCES t 不带列清单 = 指向主键。
	model, _ = schemaRun("CREATE TABLE customers (id BIGINT PRIMARY KEY);\n"+
		"CREATE TABLE orders (id BIGINT PRIMARY KEY, customer_id BIGINT, "+
		"CONSTRAINT fk_o_c FOREIGN KEY (customer_id) REFERENCES customers);",
		DialectMySQL, SchemaConfig{Enabled: true})
	if len(model.Refs) != 1 || model.Refs[0].ToColumns != "id" {
		t.Errorf("缺省目标列应回落主键，实际 %+v", model.Refs)
	}

	// 多列外键两端都要完整。
	model, _ = schemaRun("CREATE TABLE p (a BIGINT, b BIGINT, PRIMARY KEY (a, b));\n"+
		"CREATE TABLE c (id BIGINT PRIMARY KEY, pa BIGINT, pb BIGINT, "+
		"CONSTRAINT fk_c FOREIGN KEY (pa, pb) REFERENCES p(a, b));",
		DialectMySQL, SchemaConfig{Enabled: true})
	if len(model.Refs) != 1 || model.Refs[0].FromColumns != "pa,pb" || model.Refs[0].ToColumns != "a,b" {
		t.Errorf("多列外键解析异常：%+v", model.Refs)
	}
}
