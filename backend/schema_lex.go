package main

import (
	"strings"
)

// DDL 提取器：把一批 SQL 脚本还原成虚拟数据字典（VDD）。
//
// 复用 lex.go 的 tokenizer 与语句切分，独立于 analyze.go 的规则判定，
// 避免把「为判定规则而临时 tokenize 的结构」与「需要持久化的模型」耦合。
// 全程静态词法分析，不连库、不执行 SQL。

// BuildSchemaModel 从多文件文本构建 VDD。files 为 (path, content) 对。
//
// 模型级方言取「显式指定；未指定时取首个文件的实际判定结果」并全程锁定：
// 不允许后续文件（如路径恰好带 sqlite 字样的脚本）把整批模型从 MySQL 翻成
// 其他方言——那会让 ARCH005/ARCH006 等 MySQL 规则整组静默失效。
// 单文件的逐文件方言仍按各自检测值传给 extractFile，不受影响。
func BuildSchemaModel(files []batchInput, explicit Dialect) *SchemaModel {
	model := newSchemaModel(explicit)
	for _, f := range files {
		d := resolveDialect(explicit, f.Content, f.Path)
		if model.Dialect == "" {
			model.Dialect = d
		}
		extractFile(model, f.Path, f.Content, d)
	}
	if model.Dialect == "" {
		model.Dialect = DialectMySQL
	}
	return model
}

func extractFile(model *SchemaModel, path, raw string, d Dialect) {
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	stmts := splitStatementsDialect(raw, d)
	for _, st := range stmts {
		toks := tokenizeDialect(st.Text, d)
		if len(toks) == 0 {
			continue
		}
		head := toks[0].Upper
		switch head {
		case "CREATE":
			extractCreate(model, path, st.Line, toks, d)
		case "ALTER":
			extractAlter(model, path, st.Line, toks, d)
		case "COMMENT":
			extractComment(model, path, st.Line, toks, d)
		case "RENAME":
			extractRename(model, path, st.Line, toks)
		case "DROP":
			extractDrop(model, st.Line, toks)
		case "SELECT", "WITH", "UPDATE", "DELETE", "INSERT", "REPLACE":
			extractPredicates(model, path, st.Line, toks)
		}
	}
}

// extractDrop 处理语句级 DROP TABLE / DROP INDEX。
// SQLite 与 PostgreSQL 的 DROP INDEX 是独立语句；DROP TABLE 后同名重建也是迁移脚本的常见写法。
// 不移除的话，已删对象会继续留在 VDD 里参与规则判定（误报冗余索引、缺主键等）。
func extractDrop(model *SchemaModel, line int, toks []Token) {
	if len(toks) < 3 || toks[1].Kind != "word" {
		return
	}
	kind := toks[1].Upper
	i := 2
	// 跳过对象类型之后的 IF EXISTS / CONCURRENTLY（DROP TABLE IF EXISTS t、DROP INDEX CONCURRENTLY IF EXISTS i）。
	for i < len(toks) && toks[i].Kind == "word" &&
		(toks[i].Upper == "IF" || toks[i].Upper == "EXISTS" || toks[i].Upper == "CONCURRENTLY") {
		i++
	}
	switch kind {
	case "TABLE":
		for {
			name, next := scanQualified(toks, i)
			if key, _ := normalizeTableName(name); key != "" {
				model.dropTable(key)
			}
			if name == "" || next >= len(toks) || toks[next].Kind != "op" || toks[next].Text != "," {
				return
			}
			i = next + 1 // DROP TABLE a, b
		}
	case "INDEX", "KEY":
		name, _ := scanQualified(toks, i)
		name, _ = normalizeTableName(name)
		if name == "" {
			return
		}
		// MySQL 写作 DROP INDEX idx ON t；SQLite / PostgreSQL 不带表名，按索引名在任意表上找。
		table := ""
		for j := i; j < len(toks); j++ {
			if toks[j].Kind == "word" && toks[j].Upper == "ON" {
				if key, _ := normalizeTableName(firstIdent(toks, j+1)); key != "" {
					table = key
				}
				break
			}
		}
		model.dropIndex(table, name)
	}
}

// scanQualified 从 i 起扫描一个可能带 schema/库前缀的标识符（db.t、[dbo].[t]、`t`），
// 返回拼接原文与下一个未消费下标。
func scanQualified(toks []Token, i int) (string, int) {
	var parts []string
	for i < len(toks) {
		t := toks[i]
		if (t.Kind == "word" || t.Kind == "ident") &&
			(len(parts) == 0 || (i > 0 && toks[i-1].Kind == "op" && toks[i-1].Text == ".")) {
			parts = append(parts, t.Text)
			i++
			continue
		}
		if t.Kind == "op" && t.Text == "." && len(parts) > 0 {
			i++
			continue
		}
		break
	}
	return strings.Join(parts, "."), i
}

// extractRename 处理 RENAME TABLE a TO b, c TO d（多对用逗号分隔）。
func extractRename(model *SchemaModel, path string, line int, toks []Token) {
	if len(toks) < 2 || toks[1].Upper != "TABLE" {
		return
	}
	i := 2
	for i < len(toks) {
		src, next := scanQualified(toks, i)
		i = next
		if src == "" {
			break
		}
		dst := ""
		if i < len(toks) && toks[i].Kind == "word" && (toks[i].Upper == "TO" || toks[i].Upper == "AS") {
			dst, i = scanQualified(toks, i+1)
		}
		if dst != "" {
			oldKey, _ := normalizeTableName(src)
			newKey, newQual := normalizeTableName(dst)
			if oldKey != "" && newKey != "" {
				model.renameTable(oldKey, newKey, newQual)
			}
		}
		if i < len(toks) && toks[i].Kind == "op" && toks[i].Text == "," {
			i++
			continue
		}
		break
	}
}

// stmtKind 取 CREATE/ALTER 之后的对象类型（TABLE/INDEX/UNIQUE INDEX…）。
func stmtKind(toks []Token) string {
	skip := map[string]bool{"OR": true, "REPLACE": true, "TEMPORARY": true, "TEMP": true,
		"UNIQUE": true, "FULLTEXT": true, "SPATIAL": true, "DEFINER": true,
		"IF": true, "NOT": true, "EXISTS": true, "CONCURRENTLY": true, "ONLINE": true,
		// SQL Server 的 CREATE [NON]CLUSTERED INDEX：不跳过的话 stmtKind 会返回
		// NONCLUSTERED，整条建索引语句被静默丢弃，随后误报「外键缺索引」。
		"CLUSTERED": true, "NONCLUSTERED": true}
	for i := 1; i < len(toks) && i < 9; i++ {
		t := toks[i]
		if t.Kind != "word" {
			continue
		}
		if skip[t.Upper] {
			continue
		}
		return t.Upper
	}
	return ""
}

// firstIdent 取从 from 起第一个标识符（支持 db.t / [dbo].[t] / `t`）；
// 跳过 IF/NOT/EXISTS/OR/REPLACE/TEMPORARY 等从句关键字。
func firstIdent(toks []Token, from int) string {
	skip := map[string]bool{"IF": true, "NOT": true, "EXISTS": true, "OR": true,
		"REPLACE": true, "TEMPORARY": true, "TEMP": true, "UNIQUE": true,
		"TABLE": true, "INDEX": true, "KEY": true, "VIEW": true}
	for i := from; i < len(toks) && i < from+6; i++ {
		t := toks[i]
		if t.Kind == "word" && skip[t.Upper] {
			continue
		}
		if t.Kind == "word" || t.Kind == "ident" {
			name := t.Text
			// 拼接 db.t
			if i+2 < len(toks) && toks[i+1].Kind == "op" && toks[i+1].Text == "." {
				name = name + "." + toks[i+2].Text
			}
			return name
		}
	}
	return ""
}

func extractCreate(model *SchemaModel, path string, line int, toks []Token, d Dialect) {
	kind := stmtKind(toks)
	switch kind {
	case "TABLE":
		extractCreateTable(model, path, line, toks, d)
	case "INDEX", "UNIQUE", "KEY":
		extractCreateIndex(model, path, line, toks, d)
	}
}

// splitParenSegs 按顶层逗号切分括号内的 token 段。
func splitParenSegs(toks []Token) [][]Token {
	start := -1
	for i, t := range toks {
		if t.Kind == "op" && t.Text == "(" {
			start = i
			break
		}
	}
	if start < 0 {
		return nil
	}
	var segs [][]Token
	var seg []Token
	depth := 0
	for i := start; i < len(toks); i++ {
		t := toks[i]
		if t.Kind == "op" {
			switch t.Text {
			case "(":
				depth++
				if depth == 1 {
					continue
				}
			case ")":
				depth--
				if depth == 0 {
					segs = append(segs, seg)
					return segs
				}
			case ",":
				if depth == 1 {
					segs = append(segs, seg)
					seg = nil
					continue
				}
			}
		}
		if depth >= 1 {
			seg = append(seg, t)
		}
	}
	return segs
}

func extractCreateTable(model *SchemaModel, path string, line int, toks []Token, d Dialect) {
	name := firstIdent(toks, 1)
	key, qual := normalizeTableName(name)
	if key == "" {
		model.ParseErrors = append(model.ParseErrors, ParseNote{File: path, Line: line, Note: "CREATE TABLE 表名无法解析"})
		return
	}
	if _, exists := model.Tables[key]; exists {
		// 同名重复定义（ARCH032）；仍补记一次 CREATE，并把第二份定义合并进既有表，
		// 避免第二次 CREATE 只因为同名就被整体丢弃。
		model.markCreate(key, path, line)
		tbl := model.Tables[key]
		segs := splitParenSegs(toks)
		for _, seg := range segs {
			if len(seg) == 0 {
				continue
			}
			col := parseColumnSeg(seg, path, line, d)
			if col.Name != "" {
				if hasWord(seg, "PRIMARY") && hasWord(seg, "KEY") {
					tbl.PrimaryKey = append(tbl.PrimaryKey, col.Name)
				}
				tbl.AddColumn(col)
				extractColumnRef(model, key, col.Name, seg, path, line)
			}
		}
		tbl.markPrimaryKeyColumns()
		return
	}
	tbl := model.AddTable(key, qual, path, line)
	model.markCreate(key, path, line)

	segs := splitParenSegs(toks)
	for _, seg := range segs {
		if len(seg) == 0 {
			continue
		}
		head := seg[0]
		hu := strings.ToUpper(head.Text)
		switch hu {
		case "PRIMARY":
			tbl.PrimaryKey = append(tbl.PrimaryKey, identList(seg)...)
		case "CONSTRAINT":
			if hasWord(seg, "PRIMARY") {
				tbl.PrimaryKey = append(tbl.PrimaryKey, identList(seg)...)
				tbl.PrimaryKeyName = constraintName(seg, "PRIMARY")
			}
			if hasWord(seg, "FOREIGN") {
				extractFKConstraint(model, tbl.Name, seg, path, line)
			}
		case "UNIQUE", "KEY", "INDEX", "FULLTEXT", "SPATIAL":
			cols := cleanIndexColumns(identList(seg))
			if len(cols) > 0 {
				idx := IndexDef{Name: "", Table: tbl.Name, Columns: cols,
					Unique: hu == "UNIQUE", Kind: kindToKind(hu), SourceFile: path, Line: line}
				// 索引名：KEY/INDEX 后紧跟的标识符
				for i, t := range seg {
					if t.Kind == "word" && (t.Upper == "KEY" || t.Upper == "INDEX") && i+1 < len(seg) {
						if seg[i+1].Kind == "word" || seg[i+1].Kind == "ident" {
							idx.Name = strings.ToLower(seg[i+1].Text)
						}
					}
				}
				model.AddIndex(idx)
			}
		case "FOREIGN":
			extractFKConstraint(model, tbl.Name, seg, path, line)
		default:
			col := parseColumnSeg(seg, path, line, d)
			if col.Name != "" {
				if hasWord(seg, "PRIMARY") && hasWord(seg, "KEY") {
					tbl.PrimaryKey = append(tbl.PrimaryKey, col.Name)
				}
				tbl.AddColumn(col)
				extractColumnRef(model, tbl.Name, col.Name, seg, path, line)
			}
		}
	}

	// 表级属性：ENGINE / CHARSET / COLLATE / COMMENT / PARTITION。
	// 只扫描主括号闭合之后的 token：列级 COMMENT '…'、CHARACTER SET 都出现在
	// 括号内，扫全文会把列注释/列字符集误挂到表上（如列注释覆盖表 COMMENT，
	// 造成 ARCH004 漏报）。
	attrFrom := 0
	{
		depth := 0
		opened := false
		for i, t := range toks {
			if t.Kind != "op" {
				continue
			}
			switch t.Text {
			case "(":
				depth++
				opened = true
			case ")":
				depth--
				if opened && depth == 0 {
					attrFrom = i + 1
				}
			}
		}
	}
	for i := attrFrom; i < len(toks); i++ {
		t := toks[i]
		if t.Kind != "word" {
			continue
		}
		switch t.Upper {
		case "ENGINE":
			if v := valueAfter(toks, i); v != "" {
				tbl.Engine = strings.ToLower(v)
			}
		case "CHARSET", "CHARACTER":
			if t.Upper == "CHARACTER" && i+1 < len(toks) && toks[i+1].Upper == "SET" {
				if v := valueAfter(toks, i+1); v != "" {
					tbl.Charset = strings.ToLower(v)
				}
			} else if v := valueAfter(toks, i); v != "" {
				tbl.Charset = strings.ToLower(v)
			}
		case "COLLATE", "COLLATION":
			if v := valueAfter(toks, i); v != "" {
				tbl.Collation = strings.ToLower(v)
			}
		case "COMMENT":
			j := i + 1
			// 兼容 COMMENT 'x' 与 COMMENT='x' 两种写法
			if j < len(toks) && toks[j].Kind == "op" && toks[j].Text == "=" {
				j++
			}
			if j < len(toks) && toks[j].Kind == "str" {
				tbl.Comment = toks[j].Text
			}
		case "PARTITION":
			tbl.Partitioned = true
		}
	}
	// 表级 PRIMARY KEY(a, b) 不写列属性，这里统一补上，否则每张表都会
	// 多出一条「主键列可空且无默认值」。
	tbl.markPrimaryKeyColumns()
}

func hasWord(seg []Token, up string) bool {
	for _, t := range seg {
		if t.Kind == "word" && t.Upper == up {
			return true
		}
	}
	return false
}

// constraintName 取 CONSTRAINT <name> PRIMARY KEY 的约束名；没有名字时返回空。
func constraintName(seg []Token, keyword string) string {
	if i := indexOfWord(seg, keyword); i >= 0 {
		return constraintNameOf(seg, i)
	}
	return ""
}

// constraintNameOf 取 kwIdx 处的 FOREIGN / PRIMARY KEY 所在约束的名字。两种写法里名字都紧挨 CONSTRAINT：
// CREATE TABLE 内是 CONSTRAINT <name> FOREIGN KEY，ALTER … ADD 内是 ADD CONSTRAINT <name> FOREIGN KEY。
func constraintNameOf(seg []Token, kwIdx int) string {
	isName := func(t Token) bool { return t.Kind == "word" || t.Kind == "ident" }
	for c := kwIdx - 1; c >= 0 && seg[c].Kind == "word"; c-- {
		if seg[c].Upper != "CONSTRAINT" {
			continue
		}
		if c+1 < kwIdx && isName(seg[c+1]) {
			return seg[c+1].Text
		}
		if c >= 1 && isName(seg[c-1]) {
			return seg[c-1].Text
		}
		return ""
	}
	return ""
}

// cleanIndexColumns 去掉被 identList 一并收进来的排序/排序规则修饰词
// （a DESC, b → a, b）。不去掉的话，列位置会错位，最左前缀判定全部失真。
func cleanIndexColumns(cols []string) []string {
	modifiers := map[string]bool{"ASC": true, "DESC": true, "COLLATE": true, "NULLS": true,
		"FIRST": true, "LAST": true, "USING": true, "BTREE": true, "HASH": true}
	out := make([]string, 0, len(cols))
	for _, c := range cols {
		if !modifiers[strings.ToUpper(c)] {
			out = append(out, c)
		}
	}
	return out
}

// indexBuildOnline 判断一条独立建索引语句是否声明了在线/非阻塞方式；按方言取对应写法。
// SQLite 没有可声明的在线选项，视为不适用。
func indexBuildOnline(toks []Token, d Dialect) bool {
	if d == DialectSQLite {
		return true
	}
	up := upperTokens(toks)
	switch d {
	case DialectPostgreSQL:
		return strings.Contains(up, " CONCURRENTLY ")
	case DialectSQLServer:
		return strings.Contains(up, " ONLINE ")
	default:
		return strings.Contains(up, " ALGORITHM ") || strings.Contains(up, " LOCK ")
	}
}

func kindToKind(hu string) string {
	switch hu {
	case "FULLTEXT":
		return "FULLTEXT"
	case "SPATIAL":
		return "SPATIAL"
	case "UNIQUE":
		return "BTREE"
	}
	return "BTREE"
}

// parseColumnSeg 解析列定义段。
func parseColumnSeg(seg []Token, path string, line int, d Dialect) ColumnDef {
	col := ColumnDef{SourceFile: path, Line: line, Nullable: true}
	if len(seg) == 0 {
		return col
	}
	col.Name = seg[0].Text
	// 找类型：跳过 NULL/NOT NULL/PRIMARY/KEY/DEFAULT 等关键字。
	typeStart := 1
	stopTypes := map[string]bool{"NOT": true, "NULL": true, "PRIMARY": true, "KEY": true,
		"DEFAULT": true, "AUTO_INCREMENT": true, "IDENTITY": true, "COMMENT": true,
		"UNIQUE": true, "REFERENCES": true, "ON": true, "CHECK": true, "CONSTRAINT": true}
	for typeStart < len(seg) && seg[typeStart].Kind != "word" {
		typeStart++
	}
	for typeStart < len(seg) && seg[typeStart].Kind == "word" && stopTypes[seg[typeStart].Upper] {
		typeStart++
	}
	if typeStart < len(seg) {
		col.RawType = typeWithArgs(seg, typeStart)
		col.Type = col.RawType
	}
	// 属性扫描从第 2 个 token 开始：seg[0] 是列名，列名撞上关键字
	// （例如叫 serial / comment 的列）不应被当成属性。
	for i := 1; i < len(seg); i++ {
		t := seg[i]
		switch t.Upper {
		case "NOT":
			col.Nullable = false
		case "NULL":
			// 紧跟 NOT 已处理；单独 NULL 保持可空
		case "PRIMARY":
			// 主键列不可能为空，不标的话每张表都会多一条 ARCH013。
			if i+1 < len(seg) && seg[i+1].Upper == "KEY" {
				col.Nullable = false
			}
		case "AUTO_INCREMENT":
			col.AutoIncrement = true
		case "IDENTITY":
			col.Identity = true
		case "SERIAL", "BIGSERIAL", "SMALLSERIAL":
			// PostgreSQL 的 *SERIAL 是「int + 序列 + NOT NULL」的语法糖。
			col.AutoIncrement = true
		case "DEFAULT":
			// 有默认值不等于 NOT NULL：置成非空会让 ARCH013 / ARCH029 误读可空性。
			if i+1 < len(seg) {
				col.Default = seg[i+1].Text
			}
		case "CHARACTER":
			if i+1 < len(seg) && seg[i+1].Upper == "SET" {
				if v := valueAfter(seg, i+1); v != "" {
					col.Charset = strings.ToLower(v)
				}
			}
		case "CHARSET":
			if v := valueAfter(seg, i); v != "" {
				col.Charset = strings.ToLower(v)
			}
		case "COLLATE", "COLLATION":
			if v := valueAfter(seg, i); v != "" {
				col.Collation = strings.ToLower(v)
			}
		case "COMMENT":
			if i+1 < len(seg) && seg[i+1].Kind == "str" {
				col.Comment = seg[i+1].Text
			}
		}
	}
	return col
}

func extractCreateIndex(model *SchemaModel, path string, line int, toks []Token, d Dialect) {
	// CREATE [UNIQUE] INDEX name ON table (cols)
	idx := IndexDef{SourceFile: path, Line: line}
	idx.Unique = hasWord(toks, "UNIQUE")
	name, tbl := "", ""
	onIdx := -1
	for i, t := range toks {
		if t.Kind == "word" && t.Upper == "ON" {
			onIdx = i
			break
		}
	}
	// 索引名：INDEX/KEY 后第一个标识符
	for i, t := range toks {
		if t.Kind == "word" && (t.Upper == "INDEX" || t.Upper == "KEY") && i+1 < len(toks) {
			if segName := nextIdent(toks, i+1); segName != "" {
				name = strings.ToLower(segName)
			}
		}
	}
	if onIdx >= 0 {
		tbl = firstIdent(toks, onIdx+1)
	}
	idx.Name = name
	if tbl != "" {
		key, _ := normalizeTableName(tbl)
		idx.Table = key
	}
	idx.Columns = cleanIndexColumns(identList(toks))
	if len(idx.Columns) > 0 {
		model.AddIndex(idx)
		model.IndexBuilds = append(model.IndexBuilds, IndexBuild{
			Table: idx.Table, Name: idx.Name, File: path, Line: line, Online: indexBuildOnline(toks, d),
		})
	}
}

func nextIdent(toks []Token, from int) string {
	for i := from; i < len(toks) && i < from+4; i++ {
		t := toks[i]
		if t.Kind == "word" || t.Kind == "ident" {
			return t.Text
		}
	}
	return ""
}

func indexOfWord(toks []Token, up string) int {
	for i, t := range toks {
		if t.Kind == "word" && t.Upper == up {
			return i
		}
	}
	return -1
}

func extractFKConstraint(model *SchemaModel, fromTable string, seg []Token, path string, line int) {
	// CONSTRAINT fk FOREIGN KEY (cols) REFERENCES other_table (cols) [ON DELETE ...]
	ref := Reference{FromTable: fromTable, Kind: "FK", SourceFile: path, Line: line}
	inCols := false
	inRefs := false
	collectRefs := false // REFERENCES 之后进入引用列括号才收集，跳过表名本身
	colBuf := []string{}
	refColBuf := []string{}
	onDelete := ""
	for i, t := range seg {
		// 括号是 op 词元，Upper 为空，必须按 Kind/Text 判定；早先写在 t.Upper 的
		// switch 里等于没有分支，REFERENCES 后的目标列一直没被记录。
		if t.Kind == "op" {
			switch t.Text {
			case "(":
				if inRefs {
					collectRefs = true
				}
			case ")":
				collectRefs = false
			}
			continue
		}
		switch t.Upper {
		case "FOREIGN":
			inCols = true
			// CONSTRAINT <name> FOREIGN KEY …：记下约束名，DROP CONSTRAINT / DROP FOREIGN KEY 按名移除。
			ref.Name = constraintNameOf(seg, i)
		case "REFERENCES":
			inCols = false
			inRefs = true
			if i+1 < len(seg) {
				ref.ToTable, _ = normalizeTableName(seg[i+1].Text)
			}
		case "ON":
			if i+2 < len(seg) && seg[i+1].Upper == "DELETE" {
				onDelete = strings.ToLower(seg[i+2].Text)
			}
		}
		if t.Kind == "word" || t.Kind == "ident" {
			switch t.Upper {
			case "KEY", "CONSTRAINT", "FOREIGN", "REFERENCES", "ON", "DELETE", "CASCADE", "RESTRICT", "SET", "NULL", "UPDATE":
				continue
			}
			if inCols {
				colBuf = append(colBuf, strings.ToLower(t.Text))
			} else if inRefs && collectRefs {
				refColBuf = append(refColBuf, strings.ToLower(t.Text))
			}
		}
	}
	// 多列外键保留完整列清单（逗号分隔）；单列时与旧行为一致。
	if len(colBuf) > 0 {
		ref.FromColumns = strings.Join(colBuf, ",")
	}
	if len(refColBuf) > 0 {
		ref.ToColumns = strings.Join(refColBuf, ",")
	} else if ref.ToTable != "" {
		// REFERENCES t 不带列清单时指向主键（MySQL/PG 同义）。
		if tt := model.Tables[ref.ToTable]; tt != nil && len(tt.PrimaryKey) > 0 {
			ref.ToColumns = strings.Join(tt.PrimaryKey, ",")
		}
	}
	ref.OnDelete = onDelete
	if ref.ToTable != "" {
		model.AddReference(ref)
	}
}

// extractColumnRef 解析列级 REFERENCES target [(col)]（SQLite / 标准 SQL 外键写法），
// 让 ARCH020/025/027/028 不再对这类脚本全盲。
func extractColumnRef(model *SchemaModel, fromTable, colName string, seg []Token, path string, line int) {
	for i, t := range seg {
		if t.Kind == "word" && t.Upper == "REFERENCES" && i+1 < len(seg) {
			ref := Reference{FromTable: fromTable, Kind: "FK", SourceFile: path, Line: line}
			ref.FromColumns = strings.ToLower(colName)
			ref.ToTable, _ = normalizeTableName(seg[i+1].Text)
			if i+2 < len(seg) && seg[i+2].Kind == "op" && seg[i+2].Text == "(" && i+3 < len(seg) {
				ref.ToColumns = strings.ToLower(seg[i+3].Text)
			}
			if ref.ToTable != "" {
				model.AddReference(ref)
			}
			return
		}
	}
}

func extractAlter(model *SchemaModel, path string, line int, toks []Token, d Dialect) {
	if len(toks) < 3 || toks[1].Upper != "TABLE" {
		return
	}
	name := firstIdent(toks, 2)
	key, qual := normalizeTableName(name)
	if key == "" {
		return
	}
	tbl, ok := model.Tables[key]
	if !ok {
		// ALTER 一张脚本内尚未 CREATE 的表：先占位，后续 CREATE 再补列。
		tbl = model.AddTable(key, qual, path, line)
	}
	model.noteAlterTable(path, key)

	u := " " + strings.ToUpper(joinText(toks)) + " "
	segs := splitAlterActions(toks)
	for _, seg := range segs {
		if len(seg) == 0 {
			continue
		}
		head := seg[0].Upper
		switch head {
		case "ADD":
			sub := nextWord(seg, 1)
			switch sub {
			case "COLUMN":
				col := parseColumnSeg(restAfter(seg, 2), path, line, d)
				if col.Name != "" {
					col.AddedByAlter = true
					tbl.AddColumn(col)
					extractColumnRef(model, tbl.Name, col.Name, seg, path, line)
				}
			case "PRIMARY", "CONSTRAINT", "FOREIGN", "UNIQUE", "INDEX", "KEY":
				if sub == "FOREIGN" || (sub == "CONSTRAINT" && hasWord(seg, "FOREIGN")) {
					extractFKConstraint(model, tbl.Name, seg, path, line)
				}
				if sub == "PRIMARY" {
					tbl.PrimaryKey = append(tbl.PrimaryKey, identList(seg)...)
					tbl.PrimaryKeyName = constraintName(seg, "PRIMARY")
					tbl.markPrimaryKeyColumns()
				}
				if sub == "INDEX" || sub == "KEY" || sub == "UNIQUE" {
					// 索引名必须记下：没有名字，后续 DROP INDEX 就无法在 VDD 里定位到它。
					idx := IndexDef{Name: strings.ToLower(alterIndexName(seg, 2)), Table: tbl.Name,
						Columns: cleanIndexColumns(identList(seg)), Unique: sub == "UNIQUE", SourceFile: path, Line: line}
					model.AddIndex(idx)
					// 在线方式（ALGORITHM/LOCK）是 ALTER 的独立选项，不在本动作片段里，按整条语句判断。
					model.IndexBuilds = append(model.IndexBuilds, IndexBuild{
						Table: idx.Table, Name: idx.Name, File: path, Line: line, Online: indexBuildOnline(toks, d),
					})
				}
			default:
				// ADD <col_def>（省略 COLUMN 关键字）；排除 ADD CHECK 等非列动作
				if len(seg) > 1 && seg[1].Kind == "word" && nonColumnAddTargets[seg[1].Upper] {
					break
				}
				col := parseColumnSeg(restAfter(seg, 1), path, line, d)
				if col.Name != "" {
					col.AddedByAlter = true
					tbl.AddColumn(col)
				}
			}
		case "MODIFY":
			if sub := nextWord(seg, 1); sub == "COLUMN" {
				col := parseColumnSeg(restAfter(seg, 2), path, line, d)
				if col.Name != "" {
					col.AddedByAlter = true
					tbl.AddColumn(col)
					extractColumnRef(model, tbl.Name, col.Name, seg, path, line)
				}
			} else {
				col := parseColumnSeg(restAfter(seg, 1), path, line, d)
				if col.Name != "" {
					col.AddedByAlter = true
					tbl.AddColumn(col)
					extractColumnRef(model, tbl.Name, col.Name, seg, path, line)
				}
			}
		case "CHANGE":
			// CHANGE [COLUMN] old new <type>…：重命名 + 重定义。
			// 旧实现把「新列名」当类型解析（name=旧名、type=新名片段），
			// 现按 old/new 显式拆分。
			idx := 1
			if nextWord(seg, 1) == "COLUMN" {
				idx = 2
			}
			if len(seg) > idx+1 && (seg[idx].Kind == "word" || seg[idx].Kind == "ident") {
				oldName := seg[idx].Text
				col := parseColumnSeg(restAfter(seg, idx+1), path, line, d)
				if col.Name != "" {
					col.AddedByAlter = true
					model.renameColumnOf(tbl.Name, oldName, col.Name)
					tbl.AddColumn(col)
				}
			}
		case "RENAME":
			// RENAME TO x / RENAME AS x / RENAME x 才是改表名；
			// RENAME [COLUMN] a TO b 改列名，RENAME [INDEX|KEY] a TO b 改索引名。
			// 旧实现把后两种也当成改表名：RENAME COLUMN status TO state 会让表 orders 消失、凭空多出表 state。
			from, obj := 1, "table"
			switch nextWord(seg, 1) {
			case "COLUMN":
				from, obj = 2, "column"
			case "INDEX", "KEY":
				from, obj = 2, "index"
			default:
				// Oracle 写法：RENAME old_col TO new_col（省略 COLUMN）。
				if len(seg) > 2 && (seg[1].Kind == "word" || seg[1].Kind == "ident") && seg[2].Kind == "word" && seg[2].Upper == "TO" {
					obj = "column"
				}
			}
			if obj != "table" {
				if len(seg) <= from {
					break
				}
				oldName := seg[from].Text
				if newName, ok := renameTarget(seg, from+1); ok {
					if obj == "column" {
						// 旧列不在 VDD（比如由未能解析的语句加入）时不做任何事，不能退回成改表名。
						model.renameColumnOf(tbl.Name, oldName, newName)
					} else {
						model.renameIndexOf(tbl.Name, oldName, newName)
					}
				}
				break
			}
			if newName, ok := renameTarget(seg, 1); ok {
				newKey, newQual := normalizeTableName(newName)
				if newKey != "" && newKey != key {
					model.renameTable(key, newKey, newQual)
				}
			} else if len(seg) == 2 && (seg[1].Kind == "word" || seg[1].Kind == "ident") {
				// PostgreSQL：ALTER TABLE a RENAME b
				if newKey, newQual := normalizeTableName(seg[1].Text); newKey != "" && newKey != key {
					model.renameTable(key, newKey, newQual)
				}
			}
		case "ALTER":
			// ALTER COLUMN x {SET DEFAULT v | DROP DEFAULT | SET NOT NULL | DROP NOT NULL}：
			// 只做有限字段合并。整段重解析会把 SET/DROP 当成列类型污染 VDD
			//（如 code 的 RawType 变成 "SET"，进而触发假的类型不一致）。
			if nextWord(seg, 1) == "COLUMN" {
				colName := ""
				if len(seg) > 2 && (seg[2].Kind == "word" || seg[2].Kind == "ident") {
					colName = seg[2].Text
				}
				if c := tbl.Column(colName); c != nil {
					c.AddedByAlter = true
					if hasWord(seg, "DEFAULT") {
						if hasWord(seg, "DROP") {
							c.Default = ""
						} else {
							for k, tk := range seg {
								if tk.Upper == "DEFAULT" && k+1 < len(seg) {
									c.Default = seg[k+1].Text
									break
								}
							}
						}
					}
					if hasWord(seg, "SET") && hasWord(seg, "NOT") && hasWord(seg, "NULL") {
						c.Nullable = false
					}
					if hasWord(seg, "DROP") && hasWord(seg, "NOT") && hasWord(seg, "NULL") {
						c.Nullable = true
					}
				}
			}
		case "DROP":
			// DROP COLUMN / DROP INDEX|KEY / DROP FOREIGN KEY / DROP CONSTRAINT / DROP PRIMARY KEY：
			// 从 VDD 移除被删对象。不移除的话，已删索引会继续触发 ARCH017/019，已删外键继续触发 ARCH020/025。
			sub := nextWord(seg, 1)
			// PostgreSQL 支持 DROP CONSTRAINT IF EXISTS，定位名字时跳过 IF EXISTS。
			nameAt := func(from int) int {
				if from+1 < len(seg) && seg[from].Kind == "word" && seg[from].Upper == "IF" && seg[from+1].Upper == "EXISTS" {
					return from + 2
				}
				return from
			}
			switch {
			case sub == "COLUMN":
				if i := nameAt(2); i < len(seg) {
					model.dropColumn(tbl.Name, seg[i].Text)
				}
			case sub == "INDEX" || sub == "KEY":
				if i := nameAt(2); i < len(seg) {
					model.dropIndex(tbl.Name, seg[i].Text)
				}
			case sub == "FOREIGN" && nextWord(seg, 2) == "KEY": // DROP FOREIGN KEY <name>
				if i := nameAt(3); i < len(seg) {
					model.dropConstraint(tbl.Name, seg[i].Text)
				}
			case sub == "CONSTRAINT":
				if i := nameAt(2); i < len(seg) {
					model.dropConstraint(tbl.Name, seg[i].Text)
				}
			case sub == "PRIMARY" && nextWord(seg, 2) == "KEY":
				tbl.PrimaryKey, tbl.PrimaryKeyName = nil, ""
			}
		}
	}
	_ = u
}

// renameTarget 取 from 之后第一个 TO/AS 后面的标识符（RENAME … TO <new>）。
func renameTarget(seg []Token, from int) (string, bool) {
	for i := from; i+1 < len(seg); i++ {
		if seg[i].Kind == "word" && (seg[i].Upper == "TO" || seg[i].Upper == "AS") &&
			(seg[i+1].Kind == "word" || seg[i+1].Kind == "ident") {
			return seg[i+1].Text, true
		}
	}
	return "", false
}

// alterIndexName 取 ADD [UNIQUE] INDEX|KEY <name> (…) 的索引名；没写名字时返回空。
func alterIndexName(seg []Token, from int) string {
	paren := len(seg)
	for i, t := range seg {
		if t.Kind == "op" && t.Text == "(" {
			paren = i
			break
		}
	}
	for j := paren - 1; j >= from; j-- {
		t := seg[j]
		if (t.Kind != "word" && t.Kind != "ident") || t.Upper == "ADD" || t.Upper == "CONSTRAINT" {
			break
		}
		switch t.Upper {
		case "INDEX", "KEY", "UNIQUE", "USING", "BTREE", "HASH", "VISIBLE", "INVISIBLE":
			continue
		}
		return t.Text
	}
	return ""
}

// splitAlterActions 按顶层逗号切分 ALTER 的多个动作。
func splitAlterActions(toks []Token) [][]Token {
	// 跳过 ALTER TABLE <name>，从第一个动作开始
	start := 2
	for start < len(toks) && toks[start].Kind != "word" {
		start++
	}
	// 表名之后可能跟 AS/ON/COMMENT 等，动作以 ADD/MODIFY/CHANGE/ALTER/DROP/RENAME 开头。
	actionStart := -1
	for i := start; i < len(toks); i++ {
		if toks[i].Kind == "word" && actionHeads[toks[i].Upper] {
			actionStart = i
			break
		}
	}
	if actionStart >= 0 {
		start = actionStart
	}
	var segs [][]Token
	var seg []Token
	depth := 0
	for i := start; i < len(toks); i++ {
		t := toks[i]
		if t.Kind == "op" {
			switch t.Text {
			case "(":
				depth++
			case ")":
				if depth > 0 {
					depth--
				}
			case ",":
				if depth == 0 {
					segs = append(segs, seg)
					seg = nil
					continue
				}
			}
		}
		seg = append(seg, t)
	}
	if len(seg) > 0 {
		segs = append(segs, seg)
	}
	return segs
}

var actionHeads = map[string]bool{
	"ADD": true, "MODIFY": true, "CHANGE": true, "ALTER": true,
	"DROP": true, "RENAME": true, "RENAME COLUMN": true, "SET": true, "RENAME INDEX": true,
}

// nonColumnAddTargets：ALTER … ADD 后面跟的不是列定义的关键字。
var nonColumnAddTargets = map[string]bool{
	"CHECK": true, "PARTITION": true, "PERIOD": true,
}

func nextWord(seg []Token, from int) string {
	for i := from; i < len(seg) && i < from+3; i++ {
		if seg[i].Kind == "word" {
			return seg[i].Upper
		}
	}
	return ""
}

func restAfter(seg []Token, n int) []Token {
	if n >= len(seg) {
		return nil
	}
	return seg[n:]
}

func joinText(toks []Token) string {
	parts := make([]string, 0, len(toks))
	for _, t := range toks {
		parts = append(parts, t.Text)
	}
	return strings.Join(parts, " ")
}

func extractComment(model *SchemaModel, path string, line int, toks []Token, d Dialect) {
	// COMMENT ON TABLE t IS '...' / COMMENT ON COLUMN t.c IS '...'
	// 只把注释挂到表/列上，注释内容不影响规则判定。
	target := ""
	for i, t := range toks {
		if t.Kind == "word" && (t.Upper == "TABLE" || t.Upper == "COLUMN") {
			if i+1 < len(toks) {
				target = toks[i+1].Text
			}
		}
	}
	if target == "" {
		return
	}
	comment := ""
	for _, t := range toks {
		if t.Kind == "str" {
			comment = t.Text
		}
	}
	key, _ := normalizeTableName(target)
	if tbl, ok := model.Tables[key]; ok {
		if strings.Contains(target, ".") {
			colName := strings.ToLower(strings.TrimSpace(strings.Split(target, ".")[1]))
			if c := tbl.Column(colName); c != nil {
				c.Comment = comment
			}
		} else {
			tbl.Comment = comment
		}
	}
}

// aliasStopWords：FROM/JOIN 后面跟的不是别名的关键字。
var aliasStopWords = map[string]bool{
	"WHERE": true, "GROUP": true, "ORDER": true, "ON": true, "JOIN": true,
	"LEFT": true, "RIGHT": true, "INNER": true, "OUTER": true, "CROSS": true,
	"FULL": true, "SET": true, "LIMIT": true, "HAVING": true, "UNION": true,
	"USING": true, "SELECT": true, "WHEN": true, "AS": true,
	"NATURAL": true, "STRAIGHT_JOIN": true, "LATERAL": true, "PARTITION": true,
	"TABLESAMPLE": true, "USE": true, "IGNORE": true, "FORCE": true, "WITH": true,
	"WINDOW": true, "OFFSET": true, "FETCH": true, "FOR": true, "RETURNING": true,
	"EXCEPT": true, "INTERSECT": true, "INDEXED": true, "NOT": true,
}

// predParenKeywords：<keyword> ( … 中的左括号不是函数调用。
var predParenKeywords = map[string]bool{
	"IN": true, "EXISTS": true, "VALUES": true, "USING": true, "ON": true, "AND": true,
	"OR": true, "NOT": true, "WHERE": true, "AS": true, "SELECT": true, "FROM": true,
	"JOIN": true, "ALL": true, "ANY": true, "SOME": true, "THEN": true, "ELSE": true,
	"WHEN": true, "BY": true, "UNION": true, "INTERSECT": true, "EXCEPT": true, "ROW": true,
	"RETURNING": true, "OVER": true, "WINDOW": true, "LATERAL": true, "TABLE": true, "DISTINCT": true,
	"AT": true, "CASE": true, "BETWEEN": true, "LIKE": true, "ILIKE": true,
}

// predNonColumnWords：即使紧挨比较运算符也不是列的词（字面量、伪列、运算符关键字）。
var predNonColumnWords = map[string]bool{
	"NULL": true, "TRUE": true, "FALSE": true, "UNKNOWN": true, "DEFAULT": true,
	"AND": true, "OR": true, "NOT": true, "IS": true, "IN": true, "LIKE": true, "ILIKE": true,
	"RLIKE": true, "REGEXP": true, "BETWEEN": true, "EXISTS": true, "THEN": true, "ELSE": true,
	"END": true, "WHEN": true, "ASC": true, "DESC": true, "COLLATE": true, "ESCAPE": true,
	"UNION": true, "INTERSECT": true, "EXCEPT": true, "ALL": true, "ANY": true, "SOME": true,
	"DISTINCT": true, "XOR": true, "SELECT": true, "FROM": true, "WHERE": true, "ON": true,
	"BY": true, "USING": true, "JOIN": true,
	"CURRENT_TIMESTAMP": true, "CURRENT_DATE": true, "CURRENT_TIME": true, "CURRENT_USER": true,
	"LOCALTIME": true, "LOCALTIMESTAMP": true, "NOW": true, "SYSDATE": true, "TODAY": true,
	"CURDATE": true, "CURTIME": true,
}

// predParen 是一个未闭合括号的归类：分组括号 / 函数调用 / 子查询。
type predParen struct {
	kind  string // group / func / sub
	fn    string // kind == func 时的函数名
	scope bool   // 关闭时需要弹出作用域（括号内是 SELECT 子查询）
}

// predScope 是一层查询作用域（语句本身或一个子查询）的表、别名与当前子句。
type predScope struct {
	tables  []string          // 本层 FROM/JOIN/UPDATE 引用的表 key
	aliases map[string]string // 别名(小写) -> 表 key
	region  string            // where / join / order / ""；子查询结束后随作用域恢复
}

// extractPredicates 从 SELECT/DML 收集 WHERE/JOIN/ORDER BY 引用的列，供 ARCH021/022/023 判定索引能否用于定位。
//
// 列的归属：alias.col / table.col 经本层及外层的别名映射归还到真实表；未限定列在能唯一确定
// 所属表（该表在 VDD 中且确有此列）时才归属，避免把表名、关键字、字面量误当列。
//
// 旧实现跳过括号内的全部 token，并丢弃未限定列，导致三类最常见的谓词完全不可见：
// 函数包裹列 DATE(o.created_at) = …、括号分组 (o.status = 1)、子查询内条件；
// 以及迁移脚本里最常见的 UPDATE/DELETE … WHERE status = 1。
func extractPredicates(model *SchemaModel, path string, line int, toks []Token) {
	model.stmtSeq++
	seq := model.stmtSeq

	scopes := []*predScope{{aliases: map[string]string{}}}
	parens := []predParen{}
	cur := func() *predScope { return scopes[len(scopes)-1] }
	innerParen := func() *predParen {
		if len(parens) == 0 {
			return nil
		}
		return &parens[len(parens)-1]
	}
	knownTable := func(table string) bool {
		_, ok := model.Tables[table]
		return ok
	}
	resolveTable := func(q string) string {
		k := strings.ToLower(q)
		for s := len(scopes) - 1; s >= 0; s-- {
			if tk, ok := scopes[s].aliases[k]; ok {
				return tk
			}
		}
		return k
	}
	// 未限定列由内向外找唯一拥有该列的表：子查询里引用外层列（相关子查询）也能归还到外层表。
	unqualifiedTable := func(col string) string {
		for s := len(scopes) - 1; s >= 0; s-- {
			found := ""
			for _, tk := range scopes[s].tables {
				if t := model.Tables[tk]; t != nil && t.Column(col) != nil {
					if found != "" {
						return "" // 多张表都有该列，词法上无法判定
					}
					found = tk
				}
			}
			if found != "" {
				return found
			}
		}
		return ""
	}
	// register 在 i 处登记 FROM/JOIN/UPDATE 的表及其别名。
	register := func(i int) {
		name, j := scanQualified(toks, i)
		key, _ := normalizeTableName(name)
		if key == "" {
			return
		}
		s := cur()
		if !columnInList(s.tables, key) {
			s.tables = append(s.tables, key)
		}
		if j < len(toks) && toks[j].Kind == "word" && toks[j].Upper == "AS" {
			j++
		}
		if j < len(toks) && (toks[j].Kind == "word" || toks[j].Kind == "ident") && !aliasStopWords[toks[j].Upper] {
			s.aliases[strings.ToLower(toks[j].Text)] = key
		}
	}

	for i := range toks {
		t := toks[i]
		if t.Kind == "op" {
			switch t.Text {
			case "(":
				kind, fn := "group", ""
				if i > 0 && (toks[i-1].Kind == "word" || toks[i-1].Kind == "ident") && !predParenKeywords[toks[i-1].Upper] {
					kind, fn = "func", toks[i-1].Upper
				}
				parens = append(parens, predParen{kind: kind, fn: fn})
			case ")":
				if len(parens) > 0 {
					top := parens[len(parens)-1]
					parens = parens[:len(parens)-1]
					if top.scope && len(scopes) > 1 {
						scopes = scopes[:len(scopes)-1]
					}
				}
			}
			continue
		}
		if t.Kind != "word" && t.Kind != "ident" {
			continue
		}
		up := t.Upper
		// 括号内出现 SELECT：这个括号是子查询，另起一层作用域（UNION 的后续 SELECT 复用同一层）。
		if up == "SELECT" && t.Kind == "word" && len(parens) > 0 {
			top := &parens[len(parens)-1]
			if top.kind != "sub" {
				top.kind, top.scope = "sub", true
				scopes = append(scopes, &predScope{aliases: map[string]string{}})
			}
			continue
		}
		if in := innerParen(); in != nil && in.kind == "func" {
			// 函数实参里的列：只有 WHERE/JOIN 里才记录，并标上函数名（普通索引无法用于定位）。
			s := cur()
			if s.region != "where" && s.region != "join" {
				continue
			}
			if nextIs(toks, i, "(") || nextIs(toks, i, "str") || nextIs(toks, i, ".") ||
				(t.Kind == "word" && predNonColumnWords[up]) || precededByParam(toks, i) {
				continue
			}
			table := ""
			if i >= 2 && toks[i-1].Kind == "op" && toks[i-1].Text == "." {
				table = resolveTable(toks[i-2].Text)
				if !knownTable(table) {
					continue
				}
			} else if table = unqualifiedTable(t.Text); table == "" {
				continue
			}
			model.Predicates = append(model.Predicates, PredicateUsage{
				Table: table, Column: strings.ToLower(t.Text),
				Where: s.region == "where", Join: s.region == "join",
				Func: in.fn, Stmt: seq,
			})
			continue
		}
		if t.Kind == "word" {
			switch up {
			case "WHERE":
				cur().region = "where"
				continue
			case "ORDER":
				cur().region = "order"
				continue
			case "GROUP", "HAVING", "LIMIT", "OFFSET", "UNION", "EXCEPT", "INTERSECT", "SET", "VALUES",
				"RETURNING", "QUALIFY", "FETCH", "INTO":
				cur().region = ""
				continue
			case "UPDATE":
				if i == 0 {
					j := 1
					for j < len(toks) && toks[j].Kind == "word" &&
						(toks[j].Upper == "LOW_PRIORITY" || toks[j].Upper == "IGNORE" || toks[j].Upper == "ONLY") {
						j++
					}
					register(j)
				}
				cur().region = "" // FOR UPDATE / ON DUPLICATE KEY UPDATE 之后不再是过滤条件
				continue
			case "FROM":
				cur().region = ""
				register(i + 1)
				continue
			case "JOIN", "STRAIGHT_JOIN":
				cur().region = "join"
				register(i + 1)
				continue
			case "ON":
				if cur().region == "" {
					cur().region = "join"
				}
				continue
			}
		}
		s := cur()
		if s.region == "" {
			continue
		}
		// 限定符（alias. / table. 的前半段）不是列。
		if nextIs(toks, i, ".") {
			continue
		}
		if t.Kind == "word" && predNonColumnWords[up] {
			continue
		}
		col := strings.ToLower(t.Text)
		table := ""
		if i >= 2 && toks[i-1].Kind == "op" && toks[i-1].Text == "." {
			table = resolveTable(toks[i-2].Text)
			if !knownTable(table) {
				continue // 别名没登记或表不在批次内：无法判定归属，不冒充
			}
		} else {
			table = unqualifiedTable(col)
			if table == "" {
				continue
			}
		}
		op := "order"
		if s.region != "order" {
			// 过滤/连接条件：列必须紧挨比较运算符或 LIKE/IN/IS/BETWEEN，否则多半是表名、别名或表达式碎片。
			op = predOperator(toks, i)
			if op == "" {
				continue
			}
		}
		model.Predicates = append(model.Predicates, PredicateUsage{
			Table: table, Column: col,
			Where: s.region == "where", Join: s.region == "join", Order: s.region == "order",
			Op: op, Stmt: seq,
		})
	}
}

func nextIs(toks []Token, i int, kindOrText string) bool {
	if i+1 >= len(toks) {
		return false
	}
	return toks[i+1].Kind == kindOrText || (toks[i+1].Kind == "op" && toks[i+1].Text == kindOrText)
}

// precededByParam：:name / @name / $1 这类参数占位符后面的名字不是列。
func precededByParam(toks []Token, i int) bool {
	return i > 0 && toks[i-1].Kind == "op" && (toks[i-1].Text == ":" || toks[i-1].Text == "@")
}

// nextMeaningful 返回 i 之后第一个参与比较的 token 下标，跳过 PostgreSQL 的 ::type 造型。
func nextMeaningful(toks []Token, i int) int {
	j := i + 1
	if j+1 < len(toks) && toks[j].Kind == "op" && toks[j].Text == ":" && toks[j+1].Kind == "op" && toks[j+1].Text == ":" {
		j += 2
		if j < len(toks) && (toks[j].Kind == "word" || toks[j].Kind == "ident") {
			j++
		}
		if j < len(toks) && toks[j].Kind == "op" && toks[j].Text == "(" {
			depth := 0
			for ; j < len(toks); j++ {
				if toks[j].Kind != "op" {
					continue
				}
				switch toks[j].Text {
				case "(":
					depth++
				case ")":
					depth--
					if depth == 0 {
						return j + 1
					}
				}
			}
		}
	}
	return j
}

func predCompareOp(tk Token) (string, bool) {
	if tk.Kind != "op" {
		return "", false
	}
	switch tk.Text {
	case "=":
		return "=", true
	case "<>", "!=":
		return "<>", true
	case "<", ">", "<=", ">=":
		return tk.Text, true
	}
	return "", false
}

// predOperator 判断 toks[i] 处的列是否处在谓词位置，并返回谓词形态；不是谓词返回空。
// 先看列右侧的运算符，再看左侧（常量在左的写法：5 <= col、a.id = o.id）。
func predOperator(toks []Token, i int) string {
	if j := nextMeaningful(toks, i); j < len(toks) {
		if op, ok := predCompareOp(toks[j]); ok {
			return op
		}
		if toks[j].Kind == "word" {
			switch toks[j].Upper {
			case "LIKE", "ILIKE", "RLIKE", "REGEXP", "SIMILAR":
				return "like"
			case "IN":
				return "in"
			case "BETWEEN":
				return "between"
			case "IS":
				return "is"
			case "NOT":
				if j+1 < len(toks) && toks[j+1].Kind == "word" {
					switch toks[j+1].Upper {
					case "LIKE", "ILIKE", "RLIKE", "REGEXP":
						return "like"
					case "IN":
						return "in"
					case "BETWEEN":
						return "between"
					}
				}
			}
		}
	}
	if i > 0 {
		if op, ok := predCompareOp(toks[prevMeaningful(toks, i)]); ok {
			return op
		}
	}
	return ""
}

// prevMeaningful 返回 i 之前第一个参与比较的 token 下标，跳过列名前的限定符（alias.col）。
func prevMeaningful(toks []Token, i int) int {
	j := i - 1
	if j >= 0 && toks[j].Kind == "op" && toks[j].Text == "." {
		j -= 2
	}
	return j
}
