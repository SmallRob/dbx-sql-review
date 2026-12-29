# SQL Review for DBX

A static SQL review workbench: hand it a statement or an entire migration
directory, and get back **per-finding evidence** (line number, snippet,
suggested fix) plus a **quality profile**.

**It never connects to a database and never executes the SQL you review.**

[中文](README.zh-CN.md) · English

## Why

There is usually a manual step between writing SQL and approving it: a reviewer
reads the script and points out "this locks the table", "this scans everything",
"this breaks on replay". That step has three problems:

- **It is not reproducible** — change the reviewer and the verdict changes;
- **It happens too late** — problems surface when the test environment fails;
- **It does not scale** — nobody reads all 181 migration scripts every time.

This plugin turns that step into a set of toggleable rules: the same input
always yields the same verdict, and directory-wide batch review means nobody
has to read every script by hand.

## Core guarantees

| Guarantee | How |
|---|---|
| Never connects to a database | The backend has no `database/sql` import, no driver, and no connection fields anywhere |
| Never executes reviewed SQL | Lexical analysis only (tokenize + rule matching); there is no code path that executes a statement |
| No network by default | The sidecar makes no outbound request unless you click AI interpret / optimize / ask / test; only then it calls the OpenAI-compatible endpoint configured in AI settings. No telemetry |
| No database credentials | No host, account, or password is stored — the config holds rule switches and thresholds only. An optional AI API key lives in page memory or the `DEEPSEEK_API_KEY` environment variable by default; it is written to the plugin data directory (0600) only when explicitly requested |
| Reproducible builds | The SDK ships inside the repository, so the same binary builds with `GOPROXY=off` |

## Rule set (72 rules)

| Category | Count | Examples |
|---|--:|---|
| Destructive | 12 | `SQL001` DROP table/database · `SQL003` UPDATE/DELETE without WHERE · `SQL073` dynamic EXEC · `SQL087` CASCADE |
| Migration hygiene | 17 | `SQL010` bad file naming · `SQL014` too many statements per file · `SQL070` unguarded SQL Server DDL · `SQL080` unguarded PostgreSQL DDL |
| Performance | 23 | `SQL022` `SELECT *` · `SQL023` unfiltered full scan · `SQL028` deep pagination (large OFFSET) · `SQL029` oversized IN list · `SQL039` multi-table join fan-out · `SQL045` oversized plan scan · `SQL048` dominant operator cost · `SQL057` wide join fan-out · `SQL071` NOLOCK · `SQL081` index without CONCURRENTLY |
| Schema quality | 16 | `SQL030` table without primary key · `SQL032` float for money · `SQL075` non-Unicode types · `SQL084` SERIAL · `SQL085` JSON instead of JSONB |
| Sensitive data | 1 | `SQL040` sensitive column names (password/token/id card/phone/bank card…) |
| Directory consistency | 3 | `SQL050` duplicate version · `SQL051` version gap · `SQL052` identical content under different versions |

### Convention rules are off by default

`SQL012` (idempotent DDL guard), `SQL018` (requires `USE`), `SQL033` (requires
column `COMMENT`), `SQL034` (requires explicit `ENGINE`), `SQL070` (SQL Server
idempotent DDL guard) and `SQL080` (PostgreSQL idempotent DDL guard) are **team
conventions**, not general SQL quality problems. A general-purpose plugin should not
impose one repository's house rules on another, so they ship disabled — enable the
ones your repository actually follows on the Rules tab.

### Dialects

MySQL, SQLite, SQL Server/T-SQL and PostgreSQL are supported, with rules routed per
dialect. SQL Server support recognizes `GO`, bracketed identifiers, temporary tables,
`TOP`, `IDENTITY` and named constraints (`SQL070`–`SQL077`). PostgreSQL support
recognizes dollar-quoted function bodies, `::` casts, `ON CONFLICT`, `RETURNING`,
`JSONB`, identity columns and timezone-aware types (`SQL080`–`SQL087`), covering DDL
replay guards, `CONCURRENTLY`, column type rewrites, `SET NOT NULL`, `SERIAL`, `JSON`,
timezone-less timestamps and `CASCADE`. All four dialects remain purely static.

### Execution plan analysis (optional)

The Review tab accepts a **captured** execution-plan artifact and adds eight
plan-shape rules (`SQL045`–`SQL049` for artifacts, `SQL055`–`SQL057` for
structure inference), scored together with the static rules:

- Supported artifacts: SQL Server ShowPlan XML, MySQL `EXPLAIN FORMAT=JSON`, MySQL tabular `EXPLAIN` (bordered, tab-separated or `EXPLAIN ANALYZE`), PostgreSQL `EXPLAIN` text (including `ANALYZE` row counts and `loops`) and SQLite `EXPLAIN QUERY PLAN`;
- the artifact is **parsed in memory only** — no database connection, no SQL execution, no disk write, no audit entry;
- SQL text inside the artifact is matched back to the reviewed statement; when nothing matches, findings are marked as unbound instead of being pinned to a guessed line;
- with an artifact the review uses it; without one, choosing "infer from SQL structure" only flags unbounded scans/sorts/join fan-out, with no row counts or cost;
- a parse failure sets `planNote` and falls back to static rules instead of blocking the review;
- guard rails: 10 MiB artifact, 5,000 operators per statement, 150,000 XML elements, DTD/ENTITY rejected;
- thresholds are editable on the Rules tab: 100k scanned rows, 50% operator cost share, 10× estimated/actual row skew, 5 joined tables.

## Interface

Six tabs:

- **Review** — open a `.sql` file, paste SQL, or drop a single file. A quality gauge
  summarizes score/grade/risk, six dimensions show hit counts, and findings can be
  filtered, expanded, copied or located back in the editor. Matched rules also pull
  in **related best practices** at the bottom of the result, with copyable examples.
  An optional execution-plan artifact renders as a read-only plan tree, and Markdown
  export includes the plan.
- **Batch** — drop many scripts at once. The selected-file list shows line counts,
  sizes, deduplication, per-file removal and clear; after review, a compact gauge
  and grade distribution summarize the directory, ready for Markdown export.
- **Rules** — browse all rules by category; toggle and re-level each one.
- **Best practices** — a rule-like catalog of 62 optimization entries organized by
  dialect and category (index, query, schema, transaction, memory, config,
  architecture, diagnosis). Each entry carries rationale, recommended practice,
  anti-pattern, before/after SQL and linked rule IDs. Filter by dialect, category
  or free-text search; jump here from a review suggestion.
- **Records** — review history and hash-chain verification.

### Best-practice catalog

Sourced from ASDM's
[MySQL Database Performance Best Practices](https://asdm-platform.leansoftx.com/portal/practices/29)
and rewritten for each engine's own mechanics. All 16 general entries apply to every
dialect; engine-specific entries are routed per dialect (MySQL 34, PostgreSQL 26,
SQL Server 26, SQLite 24 entries when including the general ones). Nothing here
connects to a database or executes SQL — it is a static, readable knowledge base
that is cross-linked to the review rules via `ruleIds`. During a single review,
`suggestedPractices` is populated from the hit rules and attached to the result.

## Built-in AI / MCP tools

`external_tools` and `ai_tools` are enabled, exposing six read-only tools to DBX's
built-in agent and MCP clients:

- `sql_review` — review SQL and return findings plus a `reviewId` and related best
  practices (`result.suggestedPractices`);
- `sql_review_result` — retrieve the latest or selected review, with severity/rule
  filters and pagination;
- `sql_optimize` — return structured optimization actions for Agent-generated,
  reviewable patches (`changed=false`; no unproven automatic rewrite);
- `sql_rules` — list the rule catalog, optionally filtered by dialect;
- `sql_best_practices` — list the best-practice catalog by dialect/category, or pass
  `sql` to get only the practices relevant to that SQL's hits;
- `sql_schema_review` — cross-file architecture review over a virtual data dictionary
  and the ARCH rule set.

### Why built-in AI could not call the tools before

DBX only exposes plugin tools for a plugin connection that is **open and attached to
the current conversation**. Before v0.3.2 the plugin only had a workbench and no
connection provider, so there was no connection to open or attach — even with the
Plugin Center AI toggle on and a restart, the model never saw `sql_review`.

v0.3.2 adds a credential-free **"SQL Review 工作区" connection**:

1. Create a connection in DBX with type "SQL Review 工作区";
2. Open it and keep it open;
3. Switch the DBX AI assistant to **Agent mode** (Ask mode does not load plugin tools), and attach that open connection in its plugin tools control (or target the conversation at that connection);
4. The agent can now call the six read-only tools.

### Calling AI directly inside the plugin

Without configuring DBX's global AI, use **AI 解读 / 优化建议 / 追问** on the review
result card:

- Configure an OpenAI-compatible Base URL (default `https://api.deepseek.com/v1`),
  model (default `deepseek-chat`) and API key in AI settings;
- Key sources: memory-only for the current page session (default, not persisted),
  explicitly saved to the plugin data directory (0600), or read from the sidecar
  environment variable `DEEPSEEK_API_KEY` (not persisted);
- The current SQL and deterministic review summary are sent to the configured
  endpoint only when a button is clicked; successful calls append an `ai-review`
  audit entry (file, level, risk score, finding count — no SQL, no key);
- With no key configured the plugin stays fully offline. Neither in-plugin AI nor
  the MCP tools connect to a database or execute the reviewed SQL.

The last 32 single reviews are kept in sidecar memory only. The original SQL never
enters the review-result response and is not written to disk. MCP tools themselves
keep the no-database, no-network, no-SQL-execution guarantee.

## How the report reads

Alongside the individual findings you get a **quality profile**:

- `quality` = 100 − risk score. Bigger is better; this is the human-facing verdict.
- `score` (risk) = Σ weights (critical 40 / high 20 / medium 8 / low 3 / info 0), used for ranking.
- Six dimension health scores use a saturation curve (`100·e^(−penalty/55)`) so that
  twenty "missing comment" hits cannot flatten a dimension to zero.
- The **grade is capped by the worst finding**: any critical forces E, any high caps
  at C. Otherwise a pile of low-severity notes would inflate the score and hide a
  single `DROP TABLE`.

Batch aggregation uses a statement-count-weighted average rather than summing
penalties — otherwise one bad file would zero out the whole batch and hide the fact
that every other file passed.

## Install

Install the published version from the DBX Plugin Center, or a local unsigned
development package:

```bash
# package (needs Node 22+)
npx @dbx-app/plugin-cli package .

# installing an unsigned package locally requires enabling
# "Allow unsigned development packages" in the Plugin Center
```

Development:

```bash
cd backend && go build ./... && go test ./...
```

## Publishing to DBX Store

See [docs/store-submission.md](docs/store-submission.md).

## Known limits

- **A review bench, not a gate.** DBX has no pre-execution hook, so nothing here can
  stop a statement from running. It surfaces problems *before* commit instead of
  blocking them at execution time.
- **Lexical, not a syntax tree.** Dynamically built identifiers
  (`CONCAT('t_', @suffix)`) cannot be reconstructed; such statements are marked
  dynamic and only their literal branches are analyzed. PostgreSQL `DO` and
  `CREATE FUNCTION` bodies inside dollar quotes are kept opaque: the outer script
  is reviewed, but PL/pgSQL statements inside the body are not audited.
- **No real row counts.** Because nothing is connected, the plugin cannot know how
  large a table is. `SQL020`/`SQL021` therefore flag every structural ALTER rather
  than only "large table" ones — a deliberate trade: an extra prompt beats a
  conclusion based on a guess.
- **AI text is not a rule verdict.** In-plugin AI receives the deterministic finding
  summary and current SQL; model output is advisory and may be wrong. Treat `SQLxxx`
  findings and server-side static analysis as authoritative.
- **The audit trail is not authentication.** Records are kept in an append-only hash
  chain, which proves a record was not edited after the fact, but **not** who wrote
  it — the reviewer name is self-declared and unverified.
- **Consistency checks cover the directory only.** True drift ("the database has a
  version the repository does not") requires comparing against the target database.
  This plugin does not connect, so it only reports what is visible inside the
  directory: duplicate versions, version gaps, and identical content under
  different versions.

## License

Apache-2.0. See [LICENSE](LICENSE).
