package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	dbxpluginsdk "github.com/t8y2/dbx/plugins/sdk/go/dbx-plugin-sdk"
)

func reqCtx() dbxpluginsdk.RequestContext { return dbxpluginsdk.RequestContext{} }

func TestAIEndpoint(t *testing.T) {
	cases := map[string]string{
		"https://api.deepseek.com/v1":                  "https://api.deepseek.com/v1/chat/completions",
		"https://api.deepseek.com/v1/":                 "https://api.deepseek.com/v1/chat/completions",
		"https://api.deepseek.com/v1/chat/completions": "https://api.deepseek.com/v1/chat/completions",
		"http://127.0.0.1:8000/v1?x=1#frag":            "http://127.0.0.1:8000/v1/chat/completions",
	}
	for in, want := range cases {
		got, err := aiEndpoint(in)
		if err != nil {
			t.Fatalf("aiEndpoint(%q) error: %v", in, err)
		}
		if got != want {
			t.Fatalf("aiEndpoint(%q) = %q, want %q", in, got, want)
		}
	}
	for _, bad := range []string{"ftp://x/y", "https://user:pass@x/v1", "not-a-url", "javascript:alert(1)"} {
		if got, err := aiEndpoint(bad); err == nil {
			t.Fatalf("aiEndpoint(%q) should fail, got %q", bad, got)
		}
	}
}

func TestAIConfigSaveLoadAndEnvFallback(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DBX_PLUGIN_DATA_DIR", dir)
	t.Setenv("DEEPSEEK_API_KEY", "")
	t.Setenv("SQL_REVIEW_AI_API_KEY", "")
	t.Setenv("DEEPSEEK_BASE_URL", "")
	t.Setenv("SQL_REVIEW_AI_BASE_URL", "")
	t.Setenv("DEEPSEEK_MODEL", "")
	t.Setenv("SQL_REVIEW_AI_MODEL", "")

	cfg := defaultAIConfig()
	cfg.APIKey = "sk-test-secret-123456"
	if err := saveAIConfig(cfg); err != nil {
		t.Fatalf("saveAIConfig: %v", err)
	}
	loaded := loadAIConfig()
	if loaded.APIKey != "sk-test-secret-123456" || loaded.BaseURL != defaultAIBaseURL {
		t.Fatalf("unexpected loaded config: %+v", loaded)
	}
	pub := aiPublicConfig()
	if pub["hasKey"] != true || pub["keySource"] != "config" || pub["hasSavedKey"] != true {
		t.Fatalf("unexpected public config: %+v", pub)
	}
	if _, leaked := pub["apiKey"]; leaked {
		t.Fatalf("public config must never include apiKey")
	}
	// 请求内的会话 key 优先于已保存 key，且不落盘。
	runtime, source := aiRuntimeConfig("https://example.test/v1", "m1", "sk-session-key")
	if runtime.APIKey != "sk-session-key" || source != "session" || runtime.Model != "m1" {
		t.Fatalf("unexpected runtime config: %+v source=%s", runtime, source)
	}
	// 清空保存的 key 后回退环境变量。
	if err := saveAIConfig(AIConfig{}); err != nil {
		t.Fatalf("save clear: %v", err)
	}
	t.Setenv("DEEPSEEK_API_KEY", "sk-env-key")
	runtime, source = aiRuntimeConfig("", "", "")
	if runtime.APIKey != "sk-env-key" || source != "env" {
		t.Fatalf("expected env fallback, got source=%s", source)
	}
	pub = aiPublicConfig()
	if pub["keySource"] != "env" || pub["hasSavedKey"] != false {
		t.Fatalf("unexpected env public config: %+v", pub)
	}
}

func TestBuildAIMessagesContainsFactsNotKey(t *testing.T) {
	cfg := defaultConfig()
	sqlText := "UPDATE users SET status = 1;"
	res := AnalyzeSQL(sqlText, "demo.sql", cfg.Rules, AnalyzeOptions{Dialect: DialectMySQL, NoUseRequired: true})
	res.withPractices()
	msgs := buildAIMessages(aiPromptInput{SQL: sqlText, File: "demo.sql", Dialect: "mysql", Result: res, Mode: "optimize"})
	if len(msgs) != 2 || msgs[0].Role != "system" {
		t.Fatalf("unexpected messages: %+v", msgs)
	}
	user := msgs[1].Content
	for _, want := range []string{"demo.sql", "SQL003", "UPDATE users SET status = 1;"} {
		if !strings.Contains(user, want) {
			t.Fatalf("prompt missing %q:\n%s", want, user)
		}
	}
	if !strings.Contains(msgs[0].Content, "改写") {
		t.Fatalf("optimize system prompt should ask for rewrite advice: %s", msgs[0].Content)
	}
	// 超长 SQL 必须截断，避免把巨量文本发给模型。
	long := strings.Repeat("SELECT 1;\n", 5000)
	msgs = buildAIMessages(aiPromptInput{SQL: long, File: "big.sql", Result: res, Mode: "interpret"})
	if !strings.Contains(msgs[1].Content, "已截断") {
		t.Fatalf("long SQL should be truncated")
	}
}

func TestAITestAndReviewAgainstMockOpenAI(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DBX_PLUGIN_DATA_DIR", dir)
	t.Setenv("DEEPSEEK_API_KEY", "")
	t.Setenv("SQL_REVIEW_AI_API_KEY", "")
	t.Setenv("DEEPSEEK_BASE_URL", "")
	t.Setenv("SQL_REVIEW_AI_BASE_URL", "")
	t.Setenv("DEEPSEEK_MODEL", "")
	t.Setenv("SQL_REVIEW_AI_MODEL", "")
	_ = saveAIConfig(AIConfig{})

	var gotAuth, gotPath string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"model":"deepseek-chat","choices":[{"message":{"content":"## 结论\nOK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`)
	}))
	defer srv.Close()

	params := map[string]json.RawMessage{
		"baseUrl": json.RawMessage(`"` + srv.URL + `/v1"`),
		"model":   json.RawMessage(`"deepseek-chat"`),
		"apiKey":  json.RawMessage(`"sk-session-value"`),
	}
	out, perr := handleAITest(params)
	if perr != nil {
		t.Fatalf("handleAITest: %v", perr.Message)
	}
	if m, _ := out.(map[string]any); m["ok"] != true {
		t.Fatalf("unexpected test result: %+v", out)
	}
	if gotPath != "/v1/chat/completions" || gotAuth != "Bearer sk-session-value" {
		t.Fatalf("unexpected request path=%s auth=%s", gotPath, gotAuth)
	}

	p := newPlugin()
	reviewParams := map[string]json.RawMessage{
		"sql":       json.RawMessage(`"DELETE FROM orders;"`),
		"file":      json.RawMessage(`"orders.sql"`),
		"migration": json.RawMessage(`true`),
		"dialect":   json.RawMessage(`"mysql"`),
		"mode":      json.RawMessage(`"interpret"`),
		"baseUrl":   json.RawMessage(`"` + srv.URL + `/v1"`),
		"apiKey":    json.RawMessage(`"sk-session-value"`),
	}
	raw, perr := handleAIReview(p, reviewParams)
	if perr != nil {
		t.Fatalf("handleAIReview: %v", perr.Message)
	}
	m, ok := raw.(map[string]any)
	if !ok {
		t.Fatalf("unexpected review result type %T", raw)
	}
	if !strings.Contains(m["text"].(string), "结论") || m["reviewId"] == "" {
		t.Fatalf("unexpected review result: %+v", m)
	}
	payload, _ := json.Marshal(m)
	if strings.Contains(string(payload), "sk-session-value") {
		t.Fatalf("response leaked api key")
	}
	if gotBody["stream"] != false || gotBody["model"] != "deepseek-chat" {
		t.Fatalf("unexpected upstream request body: %+v", gotBody)
	}
	// 审计应记一条 ai-review，且不含 Key。
	entries := readAudit()
	if len(entries) != 1 || entries[0].Kind != "ai-review" || entries[0].Subject != "orders.sql" {
		t.Fatalf("unexpected audit entries: %+v", entries)
	}
}

func TestAIChatErrorMessagesDoNotLeakSecrets(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":{"message":"invalid key sk-should-not-leak","type":"auth"}}`)
	}))
	defer srv.Close()
	_, err := callAIChat(context.Background(), AIConfig{BaseURL: srv.URL, Model: "m", APIKey: "sk-secret"}, []aiChatMessage{{Role: "user", Content: "hi"}}, 10)
	if err == nil {
		t.Fatal("expected error")
	}
	msg := err.Error()
	if strings.Contains(msg, "sk-secret") || strings.Contains(msg, "sk-should-not-leak") {
		t.Fatalf("error leaked secret: %s", msg)
	}
	if !strings.Contains(msg, "鉴权失败") {
		t.Fatalf("unexpected error message: %s", msg)
	}

	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"choices":[]}`)
	}))
	defer bad.Close()
	_, err = callAIChat(context.Background(), AIConfig{BaseURL: bad.URL, Model: "m", APIKey: "sk-secret"}, []aiChatMessage{{Role: "user", Content: "hi"}}, 10)
	if err == nil || !strings.Contains(err.Error(), "空内容") {
		t.Fatalf("expected empty content error, got %v", err)
	}
}

func TestConnectionLifecycle(t *testing.T) {
	p := newPlugin()
	// 生命周期 payload：connection.id + connection.external_config
	connectParams := `{"connection":{"id":"conn-1","external_config":{"display_name":"SQL Review 工作区"}}}`
	res, perr := p.Handle(reqCtx(), "connection/connect", json.RawMessage(connectParams), nil)
	if perr != nil {
		t.Fatalf("connect: %v", perr.Message)
	}
	m := res.(map[string]any)
	if m["success"] != true || m["connectionId"] != "conn-1" {
		t.Fatalf("unexpected connect result: %+v", m)
	}
	pingRes, perr := p.Handle(reqCtx(), "ping", json.RawMessage(`{"connectionId":"conn-1"}`), nil)
	if perr != nil {
		t.Fatalf("ping: %v", perr.Message)
	}
	pm := pingRes.(map[string]any)
	if pm["connectionBound"] != true || pm["connectionActive"] != true {
		t.Fatalf("unexpected ping result: %+v", pm)
	}
	if _, perr := p.Handle(reqCtx(), "connection/test", json.RawMessage(`{"connection":{"id":"conn-2"}}`), nil); perr != nil {
		t.Fatalf("test: %v", perr.Message)
	}
	if _, perr := p.Handle(reqCtx(), "connection/disconnect", json.RawMessage(connectParams), nil); perr != nil {
		t.Fatalf("disconnect: %v", perr.Message)
	}
	pingRes, _ = p.Handle(reqCtx(), "ping", json.RawMessage(`{"connectionId":"conn-1"}`), nil)
	if pingRes.(map[string]any)["connectionActive"] != false {
		t.Fatalf("connection should be inactive after disconnect")
	}
}
