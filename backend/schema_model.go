package main

import "strings"

// 虚拟数据字典（VDD, Virtual Data Dictionary）。
//
// 设计依据 docs/v0.2.0-design.md §2：把整个批次的 DDL 汇总成一份逻辑模型，
// 作为架构评审的唯一事实源。全程静态词法分析——不连库、不执行被评审 SQL、
// 不发起网络请求。

// TableDef 是一张表在 VDD 中的最终状态（已合并跨文件 ALTER）。
type TableDef struct {
	Name          string      `json:"name"`
	QualifiedName string      `json:"qualifiedName"`
	Columns       []ColumnDef `json:"columns"`
	PrimaryKey    []string    `json:"primaryKey"`
	Charset       string      `json:"charset,omitempty"`
	Collation     string      `json:"collation,omitempty"`
	Engine        string      `json:"engine,omitempty"`
	Comment       string      `json:"comment,omitempty"`
	Partitioned   bool        `json:"partitioned,omitempty"`
	SourceFile    string      `json:"sourceFile"`
	Line          int         `json:"line"`
	// PrimaryKeyName 是 CONSTRAINT <name> PRIMARY KEY 的约束名，DROP CONSTRAINT 按名移除主键时用。不序列化。
	PrimaryKeyName string `json:"-"`
}

// ColumnDef 是一列的定义。
type ColumnDef struct {
	Name          string `json:"name"`
	Type          string `json:"type"`
	RawType       string `json:"rawType"`
	Nullable      bool   `json:"nullable"`
	AutoIncrement bool   `json:"autoIncrement,omitempty"`
	Identity      bool   `json:"identity,omitempty"`
	Default       string `json:"default,omitempty"`
	Comment       string `json:"comment,omitempty"`
	Charset       string `json:"charset,omitempty"`
	Collation     string `json:"collation,omitempty"`
	Length        int    `json:"length,omitempty"`
	Precision     int    `json:"precision,omitempty"`
	Scale         int    `json:"scale,omitempty"`
	SourceFile    string `json:"sourceFile,omitempty"`
	Line          int    `json:"line,omitempty"`
	// AddedByAlter 标记该列由 ALTER ADD/MODIFY/CHANGE 引入（ARCH029 只对这类列生效，
	// CREATE TABLE 的 NOT NULL 列本就没有存量数据，不参与判定）。不序列化到报告。
	AddedByAlter bool `json:"-"`
}

// IndexDef 是一个索引/唯一约束。
type IndexDef struct {
	Name       string   `json:"name"`
	Table      string   `json:"table"`
	Columns    []string `json:"columns"`
	Unique     bool     `json:"unique,omitempty"`
	Kind       string   `json:"kind,omitempty"` // BTREE / HASH / GIN / FULLTEXT / SPATIAL…
	SourceFile string   `json:"sourceFile"`
	Line       int      `json:"line"`
}

// Reference 是表间关系：显式外键或命名推断出的隐式引用。
type Reference struct {
	FromTable   string `json:"fromTable"`
	FromColumns string `json:"fromColumns"`
	ToTable     string `json:"toTable"`
	ToColumns   string `json:"toColumns"`
	Kind        string `json:"kind"`           // FK / IMPLICIT
	Name        string `json:"name,omitempty"` // CONSTRAINT <name> FOREIGN KEY 的约束名
	OnDelete    string `json:"onDelete,omitempty"`
	SourceFile  string `json:"sourceFile"`
	Line        int    `json:"line"`
}

// ObjectSource 记录对象首次出现的源文件与行号，供报告下钻。
type ObjectSource struct {
	Kind string `json:"kind"` // table / index
	Name string `json:"name"`
	File string `json:"file"`
	Line int    `json:"line"`
}

// ParseNote 记录一条未能完整解析的语句（不阻断评审）。
type ParseNote struct {
	File string `json:"file"`
	Line int    `json:"line"`
	Note string `json:"note"`
}

// PredicateUsage 记录一条 DML/SELECT 语句里出现在 WHERE/JOIN/ORDER BY 的列，
// 供 ARCH021/022/023 判定索引能否用于定位。
type PredicateUsage struct {
	Table  string
	Column string
	Where  bool
	Join   bool
	Order  bool
	// Op 是该列上的谓词形态：= / <> / < / > / <= / >= / in / like / between / is / order，空=未能判定。
	Op string
	// Func 是 WHERE/JOIN 中包裹该列的函数名（如 DATE、UPPER）；空=未被函数包裹。
	Func string
	// Stmt 是所属语句在批次内的序号：复合索引能否用上只取决于同一条语句里的等值条件。
	Stmt int
}

// IndexBuild 是一条独立的建索引语句（CREATE INDEX / ALTER … ADD INDEX），供 ARCH030 汇总在线方式。
type IndexBuild struct {
	Table  string
	Name   string
	File   string
	Line   int
	Online bool
}

// SchemaModel 是整批文件汇总出的逻辑模型。
type SchemaModel struct {
	Dialect     Dialect              `json:"dialect"`
	Tables      map[string]*TableDef `json:"tables"`
	Indexes     []IndexDef           `json:"indexes"`
	Refs        []Reference          `json:"refs"`
	ObjectSrc   []ObjectSource       `json:"objectSrc"`
	ParseErrors []ParseNote          `json:"parseErrors,omitempty"`
	Predicates  []PredicateUsage     `json:"-"`

	// seenCreate 记录表是否已被 CREATE 过，用于 ARCH032 重复定义检测。
	seenCreate map[string][]ObjectSource `json:"-"`
	// IndexBuilds / AlterTables 供 ARCH030 / ARCH031 使用；不序列化。
	IndexBuilds []IndexBuild               `json:"-"`
	AlterTables map[string]map[string]bool `json:"-"`
	// stmtSeq 是语句序号发生器，写进 PredicateUsage.Stmt。
	stmtSeq int
}

// SchemaFinding 是架构评审的一条命中。
type SchemaFinding struct {
	RuleID      string         `json:"ruleId"`
	Severity    string         `json:"severity"`
	Category    string         `json:"category"`
	Title       string         `json:"title"`
	Message     string         `json:"message"`
	Advice      string         `json:"advice"`
	Tables      []string       `json:"tables,omitempty"`
	Files       []string       `json:"files,omitempty"`
	Evidence    map[string]any `json:"evidence,omitempty"`
	PracticeIDs []string       `json:"practiceIds,omitempty"`
}

// newSchemaModel 初始化模型内部集合。
func newSchemaModel(d Dialect) *SchemaModel {
	return &SchemaModel{
		Dialect:     d,
		Tables:      map[string]*TableDef{},
		seenCreate:  map[string][]ObjectSource{},
		AlterTables: map[string]map[string]bool{},
	}
}

// normalizeIdent 把各种方言的表/列标识符收敛成小写 key，同时保留原文。
// 兼容：`t`、[dbo].[t]、"schema"."t"、db.t、"t"。
// 返回 (规范化 key, 原文)。
func normalizeIdent(name string, dialect Dialect) (string, string) {
	trimmed := strings.TrimSpace(name)
	trimmed = strings.Trim(trimmed, "`\"'[] ")
	// 去掉 schema/库前缀，只保留对象名作为 key；QualifiedName 保留原文。
	if i := strings.LastIndex(trimmed, "."); i >= 0 {
		schema := strings.Trim(trimmed[:i], "`\"'[] ")
		obj := strings.Trim(trimmed[i+1:], "`\"'[] ")
		return strings.ToLower(obj), schema + "." + obj
	}
	return strings.ToLower(trimmed), trimmed
}

// normalizeTableName 规范化表名；返回 key 与展示用原文。
func normalizeTableName(raw string) (string, string) {
	return normalizeIdent(raw, "")
}

// AddTable 登记一张表；已存在时返回既有定义（ALTER 合并走 MergeAlter）。
// returns whether the table was newly created.
func (m *SchemaModel) AddTable(key, qualified, file string, line int) *TableDef {
	if t, ok := m.Tables[key]; ok {
		return t
	}
	t := &TableDef{Name: key, QualifiedName: qualified, SourceFile: file, Line: line}
	m.Tables[key] = t
	m.ObjectSrc = append(m.ObjectSrc, ObjectSource{Kind: "table", Name: key, File: file, Line: line})
	// seenCreate 只由 extractCreateTable 的 markCreate 登记；ALTER 占位建表不算 CREATE，
	// 否则每张正常建表都会被双重计数成 ARCH032「重复定义」。
	return t
}

// markCreate 记录一次 CREATE TABLE（用于 ARCH032 重复定义检测）。
func (m *SchemaModel) markCreate(key, file string, line int) {
	m.seenCreate[key] = append(m.seenCreate[key], ObjectSource{Kind: "table", Name: key, File: file, Line: line})
}

// AddColumn 向表追加一列；同名列已存在时更新其定义（按文件顺序合并）。
func (t *TableDef) AddColumn(c ColumnDef) {
	key := strings.ToLower(c.Name)
	for i := range t.Columns {
		if strings.ToLower(t.Columns[i].Name) == key {
			t.Columns[i] = c
			return
		}
	}
	t.Columns = append(t.Columns, c)
}

// Column 按规范化名取列定义。
func (t *TableDef) Column(name string) *ColumnDef {
	for i := range t.Columns {
		if strings.EqualFold(t.Columns[i].Name, name) {
			return &t.Columns[i]
		}
	}
	return nil
}

// RenameColumn 处理 CHANGE COLUMN 的重命名语义：把旧列（含主键清单里的引用）
// 改成新名，随后 AddColumn 按新名合并新定义。
func (t *TableDef) RenameColumn(old, new string) {
	for i := range t.Columns {
		if strings.EqualFold(t.Columns[i].Name, old) {
			t.Columns[i].Name = new
			break
		}
	}
	for i, pk := range t.PrimaryKey {
		if strings.EqualFold(pk, old) {
			t.PrimaryKey[i] = new
		}
	}
}

// markPrimaryKeyColumns 把主键清单里的列标成 NOT NULL。表级 PRIMARY KEY(a, b)
// 与 ALTER … ADD PRIMARY KEY 都不会写列属性，不补这一步，每张表都会多出一条
// 「主键可空且无默认值」（ARCH013）。
func (t *TableDef) markPrimaryKeyColumns() {
	for _, pk := range t.PrimaryKey {
		if c := t.Column(pk); c != nil {
			c.Nullable = false
		}
	}
}

// effectiveCharset 取列的字符集：列级优先，其次表级默认。
func (t *TableDef) effectiveCharset(c *ColumnDef) string {
	if c != nil && c.Charset != "" {
		return strings.ToLower(c.Charset)
	}
	return strings.ToLower(t.Charset)
}

// effectiveCollation 取列的排序规则：列级优先，其次表级默认。
func (t *TableDef) effectiveCollation(c *ColumnDef) string {
	if c != nil && c.Collation != "" {
		return strings.ToLower(c.Collation)
	}
	return strings.ToLower(t.Collation)
}

// AddIndex 登记索引。
func (m *SchemaModel) AddIndex(idx IndexDef) {
	m.Indexes = append(m.Indexes, idx)
	m.ObjectSrc = append(m.ObjectSrc, ObjectSource{Kind: "index", Name: idx.Name, File: idx.SourceFile, Line: idx.Line})
}

// AddReference 登记外键/隐式引用。
func (m *SchemaModel) AddReference(r Reference) {
	m.Refs = append(m.Refs, r)
}

// renameTable 把表迁移到新键名（RENAME TO / RENAME TABLE a TO b），
// 并同步索引与外键引用里的旧表名；目标键已被占用时跳过，避免覆盖既有定义。
func (m *SchemaModel) renameTable(oldKey, newKey, qualified string) {
	t, ok := m.Tables[oldKey]
	if !ok || oldKey == newKey {
		return
	}
	if _, clash := m.Tables[newKey]; clash {
		return
	}
	delete(m.Tables, oldKey)
	t.Name = newKey
	if qualified != "" {
		t.QualifiedName = qualified
	}
	m.Tables[newKey] = t
	for i := range m.Indexes {
		if strings.EqualFold(m.Indexes[i].Table, oldKey) {
			m.Indexes[i].Table = newKey
		}
	}
	for i := range m.Refs {
		if strings.EqualFold(m.Refs[i].FromTable, oldKey) {
			m.Refs[i].FromTable = newKey
		}
		if strings.EqualFold(m.Refs[i].ToTable, oldKey) {
			m.Refs[i].ToTable = newKey
		}
	}
}

// renameColumnOf 处理 RENAME COLUMN old TO new：同步列、主键、索引列与外键列。
// 旧列不存在时不做任何事（返回 false），调用方不得退回成「改表名」。
func (m *SchemaModel) renameColumnOf(table, oldName, newName string) bool {
	t, ok := m.Tables[table]
	if !ok || t.Column(oldName) == nil {
		return false
	}
	t.RenameColumn(oldName, newName)
	for i := range m.Indexes {
		if !strings.EqualFold(m.Indexes[i].Table, table) {
			continue
		}
		for j, c := range m.Indexes[i].Columns {
			if strings.EqualFold(c, oldName) {
				m.Indexes[i].Columns[j] = newName
			}
		}
	}
	for i := range m.Refs {
		if strings.EqualFold(m.Refs[i].FromTable, table) {
			m.Refs[i].FromColumns = replaceNamedColumn(m.Refs[i].FromColumns, oldName, newName)
		}
	}
	return true
}

// renameIndexOf 处理 RENAME INDEX a TO b（按表 + 旧名定位）。
func (m *SchemaModel) renameIndexOf(table, oldName, newName string) bool {
	renamed := false
	for i := range m.Indexes {
		if !strings.EqualFold(m.Indexes[i].Table, table) || !strings.EqualFold(m.Indexes[i].Name, oldName) {
			continue
		}
		m.Indexes[i].Name = strings.ToLower(newName)
		renamed = true
		for j := range m.ObjectSrc {
			if m.ObjectSrc[j].Kind == "index" && strings.EqualFold(m.ObjectSrc[j].Name, oldName) &&
				m.ObjectSrc[j].File == m.Indexes[i].SourceFile && m.ObjectSrc[j].Line == m.Indexes[i].Line {
				m.ObjectSrc[j].Name = m.Indexes[i].Name
			}
		}
	}
	return renamed
}

// dropIndex 按表（空=任意表）与索引名移除索引。调用方保证 name 非空。
func (m *SchemaModel) dropIndex(table, name string) {
	out := m.Indexes[:0]
	for _, idx := range m.Indexes {
		if (table == "" || strings.EqualFold(idx.Table, table)) && strings.EqualFold(idx.Name, name) {
			continue
		}
		out = append(out, idx)
	}
	m.Indexes = out
}

// dropConstraint 按约束名移除外键、同名唯一索引与主键（PG / SQL Server 的 DROP CONSTRAINT）。
func (m *SchemaModel) dropConstraint(table, name string) {
	refs := m.Refs[:0]
	for _, r := range m.Refs {
		if strings.EqualFold(r.FromTable, table) && strings.EqualFold(r.Name, name) {
			continue
		}
		refs = append(refs, r)
	}
	m.Refs = refs
	m.dropIndex(table, name)
	if t := m.Tables[table]; t != nil && strings.EqualFold(t.PrimaryKeyName, name) {
		t.PrimaryKey, t.PrimaryKeyName = nil, ""
	}
}

// dropColumn 移除列，并同步主键、包含该列的索引与以该列为外键列的关系
// （MySQL 删列时会一并删除只含该列的索引）。
func (m *SchemaModel) dropColumn(table, name string) {
	t, ok := m.Tables[table]
	if !ok {
		return
	}
	cols := t.Columns[:0]
	for _, c := range t.Columns {
		if !strings.EqualFold(c.Name, name) {
			cols = append(cols, c)
		}
	}
	t.Columns = cols
	if pkMember(t, name) {
		pk := []string{}
		for _, p := range t.PrimaryKey {
			if !strings.EqualFold(p, name) {
				pk = append(pk, p)
			}
		}
		t.PrimaryKey = pk
	}
	idx := m.Indexes[:0]
	for _, ix := range m.Indexes {
		if strings.EqualFold(ix.Table, table) && columnInList(ix.Columns, name) {
			rest := []string{}
			for _, c := range ix.Columns {
				if !strings.EqualFold(c, name) {
					rest = append(rest, c)
				}
			}
			if len(rest) == 0 {
				continue
			}
			ix.Columns = rest
		}
		idx = append(idx, ix)
	}
	m.Indexes = idx
	refs := m.Refs[:0]
	for _, r := range m.Refs {
		if strings.EqualFold(r.FromTable, table) && columnInList(strings.Split(r.FromColumns, ","), name) {
			continue
		}
		refs = append(refs, r)
	}
	m.Refs = refs
}

// dropTable 移除表及其索引、外键；同名表之后再建不算 ARCH032 重复定义。
func (m *SchemaModel) dropTable(table string) {
	delete(m.Tables, table)
	idx := m.Indexes[:0]
	for _, ix := range m.Indexes {
		if !strings.EqualFold(ix.Table, table) {
			idx = append(idx, ix)
		}
	}
	m.Indexes = idx
	refs := m.Refs[:0]
	for _, r := range m.Refs {
		if !strings.EqualFold(r.FromTable, table) && !strings.EqualFold(r.ToTable, table) {
			refs = append(refs, r)
		}
	}
	m.Refs = refs
	m.seenCreate[table] = nil
}

// noteAlterTable 记录「某文件对某表做了 ALTER」，供 ARCH031 判断单文件的回滚粒度。
func (m *SchemaModel) noteAlterTable(file, table string) {
	if m.AlterTables[file] == nil {
		m.AlterTables[file] = map[string]bool{}
	}
	m.AlterTables[file][table] = true
}

func replaceNamedColumn(colsCSV, oldName, newName string) string {
	parts := strings.Split(colsCSV, ",")
	for i, p := range parts {
		if strings.EqualFold(strings.TrimSpace(p), oldName) {
			parts[i] = newName
		}
	}
	return strings.Join(parts, ",")
}

func columnInList(cols []string, name string) bool {
	for _, c := range cols {
		if strings.EqualFold(strings.TrimSpace(c), name) {
			return true
		}
	}
	return false
}

// servingIndexes 返回某张表可用于定位的索引：显式索引，外加主键。
// 主键本身就是索引，但不在 Indexes 里；不补上的话，按主键过滤会被误判成「用不上索引」。
func (m *SchemaModel) servingIndexes(table string) []IndexDef {
	out := m.indexesOf(table)
	if t, ok := m.Tables[table]; ok && len(t.PrimaryKey) > 0 {
		out = append(out, IndexDef{Name: "PRIMARY", Table: table, Columns: t.PrimaryKey,
			Unique: true, Kind: "BTREE", SourceFile: t.SourceFile, Line: t.Line})
	}
	return out
}

// TablesOf 收集某表在模型里的索引。
func (m *SchemaModel) indexesOf(table string) []IndexDef {
	out := []IndexDef{}
	for _, idx := range m.Indexes {
		if strings.EqualFold(idx.Table, table) {
			out = append(out, idx)
		}
	}
	return out
}

// columnTypeNormalize 把类型名归一化以便跨表比较：去括号参数、小写、去空格。
func columnTypeNormalize(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if i := strings.Index(s, "("); i >= 0 {
		s = s[:i]
	}
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, " ", "")
	// 同义类型归一，避免 int/integer、bigint 之类被误判为不一致。
	switch s {
	case "integer", "int4":
		return "int"
	case "bigint", "int8":
		return "bigint"
	case "smallint", "int2":
		return "smallint"
	case "varchar", "charactervarying":
		return "varchar"
	case "char":
		return "char"
	case "numeric", "decimal":
		return "decimal"
	case "float4", "real":
		return "float"
	case "float8", "doubleprecision", "double":
		return "double"
	case "bool", "boolean":
		return "bool"
	case "timestamp", "timestampwithouttimezone":
		return "timestamp"
	case "timestamptz", "timestampwithtimezone":
		return "timestamptz"
	}
	return s
}
