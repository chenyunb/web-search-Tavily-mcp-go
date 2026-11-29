// 本文件把原 TypeScript MCP 服务的入口、结果格式化和安全错误处理合并为一个 Go 文件。
// 代码只依赖 Go 标准库，因此编译出的程序可以直接复制到没有 Node.js 运行时的机器上。
// 服务通过标准输入和标准输出使用 MCP 的 JSON-RPC 协议，日志全部写到标准错误。
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
)

const (
	// Tavily 各接口的地址与原服务保持一致，统一由 HTTP 客户端调用。
	searchURL   = "https://api.tavily.com/search"
	extractURL  = "https://api.tavily.com/extract"
	crawlURL    = "https://api.tavily.com/crawl"
	mapURL      = "https://api.tavily.com/map"
	researchURL = "https://api.tavily.com/research"
	feedbackURL = "https://api.tavily.com/feedback"
	// 初始化提示向模型说明搜索时机、Query 写法、参数含义与输出要求。
	instructions = "联网搜索工具，返回高相关网页摘要与链接。\n\n1. 触发：遇实时动态、最新数据、具体事实或不确定信息时搜索；通用常识与纯逻辑问题直接作答。\n2. Query：用完整自然语言，不堆零散词；单条不超过400字，多维度拆成并行查询；补全指代词；时效问题写明年份（如2026）。\n3. 参数：常规用 `basic` 与 `max_results=5`；深度调研用 `advanced`；新闻用 `topic=\"news\"` 配 `time_range`；有指定网站用 `include_domains`。\n4. 输出：优先采信高分权威来源，整合关键事实与链接；结果不足或冲突可换词重搜，不编造。\n\n参数：\n- query（必填，string）：自然语言查询词，400字内。\n- search_depth（string）：检索深度，可选 \"basic\" / \"advanced\" / \"fast\"。\n- topic（string）：主题类型，可选 \"general\" / \"news\" / \"finance\"。\n- time_range（string）：时间范围，可选 \"day\" / \"week\" / \"month\" / \"year\"。\n- start_date / end_date（string）：起止日期，格式 \"YYYY-MM-DD\"。\n- max_results（int）：返回条数，建议 5~8（默认 5，上限 20）。\n- include_domains / exclude_domains（string[]）：限定或排除的域名列表。\n- country / language（string）：倾向国家或语言。\n- include_raw_content（bool/string）：是否附带全文，默认 false，需要全文时用 \"markdown\"。\n- include_answer（bool/string）：是否附带直接摘要，可选 false / \"basic\" / \"advanced\"。"
)

// Server 保存每次进程运行期间不变的鉴权和请求头信息。
// sessionID 用于让 Tavily 把同一 MCP 会话中的请求关联起来。
type Server struct {
	client    *http.Client
	apiKeys   []string
	keyIndex  atomic.Uint64
	humanID   string
	sessionID string
	keyless   bool
}

// 这些结构只描述格式化时需要的字段，API 增加其他字段时仍会被 JSON 解码忽略。
type SearchResult struct {
	Title         string  `json:"title"`
	URL           string  `json:"url"`
	Content       string  `json:"content"`
	Score         float64 `json:"score"`
	PublishedDate string  `json:"published_date"`
	RawContent    string  `json:"raw_content"`
	Favicon       string  `json:"favicon"`
	ID            string  `json:"id"`
}
type SearchResponse struct {
	RequestID string            `json:"request_id"`
	Query     string            `json:"query"`
	Answer    string            `json:"answer"`
	Images    []json.RawMessage `json:"images"`
	Results   []SearchResult    `json:"results"`
}
type ExtractResult struct {
	URL        string   `json:"url"`
	Title      string   `json:"title"`
	RawContent string   `json:"raw_content"`
	Images     []string `json:"images"`
	Favicon    string   `json:"favicon"`
}
type ExtractResponse struct {
	RequestID     string          `json:"request_id"`
	Results       []ExtractResult `json:"results"`
	FailedResults []struct {
		URL   string `json:"url"`
		Error string `json:"error"`
	} `json:"failed_results"`
	ResponseTime float64 `json:"response_time"`
}

// loadDotEnv 提供 dotenv.config 的最常用行为，避免引入第三方 dotenv 包。
// 已经存在的系统环境变量优先，这与 dotenv 默认配置一致。
func loadDotEnv() {
	b, err := os.ReadFile(".env")
	if err != nil {
		return
	}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		p := strings.SplitN(line, "=", 2)
		if len(p) != 2 {
			continue
		}
		key, value := strings.TrimSpace(p[0]), strings.TrimSpace(p[1])
		value = strings.Trim(value, "\"'")
		if _, exists := os.LookupEnv(key); !exists {
			_ = os.Setenv(key, value)
		}
	}
}

// newID 生成 UUID 形状的会话标识。随机字节来自 crypto/rand，足以满足请求关联用途。
func newID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "unknown-session"
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// stripEmptyValues 对应 TypeScript 的同名函数，删除空字符串、null 和空数组。
// 这样可避免 Tavily 把“未提供”的字段当成格式错误的字段。
func stripEmptyValues(in map[string]interface{}) map[string]interface{} {
	out := make(map[string]interface{})
	for k, v := range in {
		if v == nil || v == "" {
			continue
		}
		if a, ok := v.([]interface{}); ok && len(a) == 0 {
			continue
		}
		if a, ok := v.([]string); ok && len(a) == 0 {
			continue
		}
		out[k] = v
	}
	return out
}

// loadAPIKeys 从 TAVILY_API_KEY 读取一个或多个密钥。
// 逗号、空白和换行都可作为分隔符，方便直接配置 tvly-xxx,tvly-yyy 或多行密钥。
// 忽略空项并按首次出现的顺序去重，避免重复配置给同一密钥增加权重。
func loadAPIKeys() []string {
	raw := os.Getenv("TAVILY_API_KEY")
	parts := strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == ';' || unicode.IsSpace(r) })
	keys := make([]string, 0, len(parts))
	seen := make(map[string]struct{}, len(parts))
	for _, key := range parts {
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		keys = append(keys, key)
	}
	return keys
}

// nextKey 使用原子递增下标选择密钥，多个并发请求也会严格分散到密钥池。
// 每次工具调用只取一次，后续请求沿用同一密钥，保证鉴权一致。
func (s *Server) nextKey() string {
	if len(s.apiKeys) == 0 {
		return ""
	}
	index := s.keyIndex.Add(1) - 1
	return s.apiKeys[index%uint64(len(s.apiKeys))]
}

// headers 根据本次调用选中的密钥设置鉴权头，密钥池为空时使用无密钥模式。
func (s *Server) headers(apiKey string) map[string]string {
	h := map[string]string{"accept": "application/json", "content-type": "application/json", "X-Session-Id": s.sessionID}
	if apiKey == "" {
		h["X-Tavily-Access-Mode"] = "keyless"
		h["X-Client-Source"] = "tavily-mcp-keyless"
	} else {
		h["Authorization"] = "Bearer " + apiKey
		h["X-Client-Source"] = "MCP"
	}
	if s.humanID != "" {
		h["X-Human-Id"] = s.humanID
	}
	return h
}

// request 执行 JSON POST 或 GET，并把非 2xx 响应保留为 APIError，供 MCP 层输出等价错误文本。
type APIError struct {
	Status int
	Body   []byte
	Err    error
}

func (e *APIError) Error() string {
	if e.Err != nil {
		return e.Err.Error()
	}
	return fmt.Sprintf("HTTP %d", e.Status)
}
func (s *Server) request(method, url string, payload interface{}, timeout time.Duration, apiKey string) ([]byte, error) {
	var body io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, body)
	if err != nil {
		return nil, err
	}
	for k, v := range s.headers(apiKey) {
		req.Header.Set(k, v)
	}
	ctx := req.Context()
	var cancel context.CancelFunc = func() {}
	if timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	req = req.WithContext(ctx)
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		return nil, readErr
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return b, &APIError{Status: resp.StatusCode, Body: b}
	}
	return b, nil
}

// describeError 对应 safe-error.ts，只输出错误类型、消息、状态和代码。
// 先遮盖 Tavily key 与 Bearer 凭据，再写日志，避免 HTTP 错误对象泄露敏感信息。
var tavilyKeyRE = regexp.MustCompile(`(?i)tvly(?:-|%(?:25)*2[dD])[A-Za-z0-9_%-]{16,}`)
var bearerRE = regexp.MustCompile(`(?i)\b(bearer\s+)[A-Za-z0-9._~+/=-]{8,}`)

func maskKeys(text string) string {
	text = tavilyKeyRE.ReplaceAllStringFunc(text, func(v string) string {
		decoded, err := urlQueryUnescapeTwice(v)
		if err != nil {
			decoded = v
		}
		if len(decoded) > 4 {
			decoded = decoded[len(decoded)-4:]
		}
		return "****" + decoded
	})
	return bearerRE.ReplaceAllString(text, "${1}[REDACTED]")
}
func urlQueryUnescapeTwice(v string) (string, error) {
	a, err := url.QueryUnescape(v)
	if err != nil {
		return v, err
	}
	b, err := url.QueryUnescape(a)
	if err != nil {
		return a, err
	}
	return b, nil
}
func describeError(err error) string {
	if err == nil {
		return "unknown error"
	}
	var ae *APIError
	if errors.As(err, &ae) {
		return maskKeys(fmt.Sprintf("Error: %s (status %d)", err.Error(), ae.Status))
	}
	return maskKeys("Error: " + err.Error())
}

// formatResults 将搜索和抽取响应转换成 MCP 客户端直接展示的纯文本。
// 输出顺序和空行与原 format-results.ts 一致，便于现有客户端继续解析和阅读。
func formatResults(v map[string]interface{}) string {
	var out []string
	if id, ok := v["request_id"].(string); ok && id != "" {
		out = append(out, "Request ID: "+id)
	}
	if answer, ok := v["answer"].(string); ok && answer != "" {
		out = append(out, "Answer: "+answer)
	}
	out = append(out, "Detailed Results:")
	if results, ok := v["results"].([]interface{}); ok {
		for _, item := range results {
			r, _ := item.(map[string]interface{})
			out = append(out, "")
			if x, _ := r["title"].(string); x != "" {
				out = append(out, "Title: "+x)
			}
			if x, _ := r["id"].(string); x != "" {
				out = append(out, "ID: "+x)
			}
			if x, _ := r["url"].(string); x != "" {
				out = append(out, "URL: "+x)
			}
			if x, exists := r["content"]; exists && x != nil {
				out = append(out, "Content: "+fmt.Sprint(x))
			}
			if x, _ := r["raw_content"].(string); x != "" {
				out = append(out, "Raw Content: "+x)
			}
			if x, _ := r["favicon"].(string); x != "" {
				out = append(out, "Favicon: "+x)
			}
		}
	}
	if images, ok := v["images"].([]interface{}); ok && len(images) > 0 {
		out = append(out, "\nImages:")
		for i, image := range images {
			switch x := image.(type) {
			case string:
				out = append(out, fmt.Sprintf("\n[%d] URL: %s", i+1, x))
			case map[string]interface{}:
				out = append(out, fmt.Sprintf("\n[%d] URL: %v", i+1, x["url"]))
				if d, _ := x["description"].(string); d != "" {
					out = append(out, "   Description: "+d)
				}
			}
		}
	}
	return strings.Join(out, "\n")
}

// keylessEnvelope 和 formatKeylessEnvelope 处理 Tavily 在无 key 或达到免费额度时的可恢复提示。
func keylessEnvelope(v interface{}) bool {
	m, ok := v.(map[string]interface{})
	if !ok {
		return false
	}
	e, ok := m["error"].(map[string]interface{})
	if !ok {
		return false
	}
	_, ok = e["code"].(string)
	return ok
}
func formatKeylessEnvelope(v map[string]interface{}) string {
	e, _ := v["error"].(map[string]interface{})
	lines := []string{fmt.Sprint(e["message"])}
	if x := e["retry_after_seconds"]; x != nil {
		lines = append(lines, fmt.Sprintf("Retry after: %ss", x))
	}
	if actions, ok := e["next_actions"].([]interface{}); ok && len(actions) > 0 {
		lines = append(lines, "", "Continuation options:")
		for _, raw := range actions {
			a, _ := raw.(map[string]interface{})
			switch a["type"] {
			case "agentic_payment":
				lines = append(lines, fmt.Sprintf("- Agentic payment (%v): %v", defaultString(a["scheme"], "x402"), a["details"]))
			case "signup":
				lines = append(lines, fmt.Sprintf("- Sign up for a Tavily API key: %v", a["url"]))
			case "bonus_credits":
				if eligible, _ := a["eligible"].(bool); eligible {
					lines = append(lines, fmt.Sprintf("- Earn %v bonus credits by POSTing answers to %v", a["credits_on_completion"], a["endpoint"]))
					if qs, ok := a["questions"].([]interface{}); ok {
						for i, q := range qs {
							lines = append(lines, fmt.Sprintf("    %d. %v", i+1, q))
						}
					}
				}
			}
		}
	}
	return strings.Join(lines, "\n")
}
func defaultString(v interface{}, fallback string) string {
	if s, ok := v.(string); ok && s != "" {
		return s
	}
	return fallback
}

// post 调用 Tavily JSON 接口，并在成功时返回通用 JSON 对象。
// 统一入口使六个工具共享鉴权头、超时和错误响应处理。
func (s *Server) post(endpoint string, payload map[string]interface{}, apiKey string) (map[string]interface{}, error) {
	if apiKey != "" {
		payload["api_key"] = apiKey
	}
	b, err := s.request("POST", endpoint, payload, 120*time.Second, apiKey)
	if err != nil {
		return nil, err
	}
	var out map[string]interface{}
	err = json.Unmarshal(b, &out)
	return out, err
}

// callTool 执行一个 MCP 工具请求，返回协议要求的 content 数组和可选错误标记。
func (s *Server) callTool(name string, args map[string]interface{}) (map[string]interface{}, bool) {
	endpoint := map[string]string{"tavily_search": searchURL, "tavily_extract": extractURL, "tavily_crawl": crawlURL, "tavily_map": mapURL, "tavily_research": researchURL, "tavily_feedback": feedbackURL}[name]
	if endpoint == "" {
		return map[string]interface{}{"content": []interface{}{map[string]string{"type": "text", "text": "Unknown tool: " + name}}}, true
	}
	if args == nil {
		args = make(map[string]interface{})
	}
	if name == "tavily_search" {
		if args["country"] != "" && args["country"] != nil {
			args["topic"] = "general"
		}
		defaults := map[string]interface{}{}
		if raw := os.Getenv("DEFAULT_PARAMETERS"); raw != "" {
			if json.Unmarshal([]byte(raw), &defaults) != nil {
				fmt.Fprintf(os.Stderr, "Failed to parse DEFAULT_PARAMETERS as JSON\n")
			}
		}
		for k, v := range defaults {
			args[k] = v
		}
		if (args["start_date"] != "" || args["end_date"] != "") && args["time_range"] != "" {
			delete(args, "time_range")
		}
		args = stripEmptyValues(args)
	}
	if name == "tavily_feedback" {
		args = stripEmptyValues(args)
	}
	apiKey := s.nextKey()
	v, err := s.post(endpoint, args, apiKey)
	if err != nil {
		var ae *APIError
		if errors.As(err, &ae) {
			var detail interface{}
			_ = json.Unmarshal(ae.Body, &detail)
			if keylessEnvelope(detail) {
				return map[string]interface{}{"content": []interface{}{map[string]string{"type": "text", "text": formatKeylessEnvelope(detail.(map[string]interface{}))}}}, false
			}
			docs := strings.TrimPrefix(name, "tavily_")
			return map[string]interface{}{"content": []interface{}{map[string]string{"type": "text", "text": fmt.Sprintf("Tavily API error: %s\nDocumentation: https://docs.tavily.com/documentation/api-reference/endpoint/%s", errDetail(detail, err), docs)}}}, true
		}
		return map[string]interface{}{"content": []interface{}{map[string]string{"type": "text", "text": describeError(err)}}}, true
	}
	text := formatResults(v)
	if name == "tavily_crawl" {
		text = formatCrawl(v)
	}
	if name == "tavily_map" {
		text = formatMap(v)
	}
	if name == "tavily_research" {
		v = s.researchResult(args, v, apiKey)
		if e, _ := v["error"].(string); e != "" {
			text = "Research Error: " + e
		} else if c, _ := v["content"].(string); c != "" {
			text = c
		} else {
			text = "No research results available"
		}
	}
	if name == "tavily_feedback" {
		if e, _ := v["error"].(string); e != "" {
			text = "Feedback Error: " + e
		} else {
			text = fmt.Sprintf("Feedback submitted (feedback_id: %v)", v["feedback_id"])
			if t, ok := v["response_time"]; ok {
				text += fmt.Sprintf(", response_time: %ss", t)
			}
		}
	}
	return map[string]interface{}{"content": []interface{}{map[string]string{"type": "text", "text": text}}}, false
}
func errDetail(v interface{}, fallback error) string {
	if m, ok := v.(map[string]interface{}); ok {
		if x := m["detail"]; x != nil {
			return fmt.Sprint(x)
		}
		if x := m["message"]; x != nil {
			return fmt.Sprint(x)
		}
	}
	return fallback.Error()
}

// formatCrawl 和 formatMap 保留原服务对爬取及站点地图响应的专用排版。
// 爬取页面正文只显示前 200 个字符，防止一次调用把整个网站内容塞进 MCP 上下文。
func formatCrawl(v map[string]interface{}) string {
	lines := []string{"Crawl Results:", "Base URL: " + fmt.Sprint(v["base_url"]), "\nCrawled Pages:"}
	if pages, ok := v["results"].([]interface{}); ok {
		for i, raw := range pages {
			p, _ := raw.(map[string]interface{})
			lines = append(lines, fmt.Sprintf("\n[%d] URL: %v", i+1, p["url"]))
			if content, _ := p["raw_content"].(string); content != "" {
				if len([]rune(content)) > 200 {
					content = string([]rune(content)[:200]) + "..."
				}
				lines = append(lines, "Content: "+content)
			}
			if favicon, _ := p["favicon"].(string); favicon != "" {
				lines = append(lines, "Favicon: "+favicon)
			}
		}
	}
	return strings.Join(lines, "\n")
}
func formatMap(v map[string]interface{}) string {
	lines := []string{"Site Map Results:", "Base URL: " + fmt.Sprint(v["base_url"]), "\nMapped Pages:"}
	if pages, ok := v["results"].([]interface{}); ok {
		for i, page := range pages {
			lines = append(lines, fmt.Sprintf("\n[%d] URL: %v", i+1, page))
		}
	}
	return strings.Join(lines, "\n")
}

// researchResult 实现研究接口的异步轮询流程。
// 首次 POST 返回 request_id 后按 2 秒起步、1.5 倍递增的间隔查询，最多等待 5 或 15 分钟。
func (s *Server) researchResult(args, initial map[string]interface{}, apiKey string) map[string]interface{} {
	requestID, _ := initial["request_id"].(string)
	if requestID == "" {
		return map[string]interface{}{"error": "No request_id returned from research endpoint. Documentation: https://docs.tavily.com/documentation/api-reference/endpoint/research"}
	}
	limit := 15 * time.Minute
	if model, _ := args["model"].(string); model == "mini" {
		limit = 5 * time.Minute
	}
	started := time.Now()
	delay := 2 * time.Second
	for time.Since(started) < limit {
		time.Sleep(delay)
		// 轮询沿用创建任务时的密钥，避免切换到无权读取该任务的凭据。
		b, err := s.request("GET", researchURL+"/"+requestID, nil, 30*time.Second, apiKey)
		if err != nil {
			var ae *APIError
			if errors.As(err, &ae) && ae.Status == 404 {
				return map[string]interface{}{"error": "Research task not found"}
			}
			return map[string]interface{}{"error": describeError(err)}
		}
		var result map[string]interface{}
		if json.Unmarshal(b, &result) != nil {
			return map[string]interface{}{"error": "Invalid research response"}
		}
		status, _ := result["status"].(string)
		if status == "completed" {
			return map[string]interface{}{"content": result["content"]}
		}
		if status == "failed" {
			return map[string]interface{}{"error": "Research task failed. Documentation: https://docs.tavily.com/documentation/api-reference/endpoint/research"}
		}
		if delay < 10*time.Second {
			delay = time.Duration(float64(delay) * 1.5)
			if delay > 10*time.Second {
				delay = 10 * time.Second
			}
		}
	}
	return map[string]interface{}{"error": "Research task timed out. Documentation: https://docs.tavily.com/documentation/api-reference/endpoint/research"}
}

// listTools 兼容原命令行的 --list-tools 选项，输出客户端可调用的工具摘要后退出。
func listTools() {
	for _, name := range []string{"tavily_search", "tavily_extract", "tavily_crawl", "tavily_map", "tavily_research", "tavily_feedback"} {
		fmt.Println("- " + name)
	}
}

// main 建立 MCP stdio 服务。每行读取一条 JSON-RPC 请求，每条响应单独写一行，
// 这样即使客户端持续发送请求，也不会因为缓冲或额外日志破坏协议流。
func main() {
	loadDotEnv()
	for _, arg := range os.Args[1:] {
		if arg == "--list-tools" {
			listTools()
			return
		}
	}
	keys := loadAPIKeys()
	s := &Server{client: &http.Client{}, apiKeys: keys, humanID: os.Getenv("TAVILY_HUMAN_ID"), sessionID: newID(), keyless: len(keys) == 0}
	if s.keyless {
		fmt.Fprintln(os.Stderr, "[tavily-mcp] no TAVILY_API_KEY set; running in keyless mode")
	}
	fmt.Fprintln(os.Stderr, "Tavily MCP server running on stdio")
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 4096), 16*1024*1024)
	enc := json.NewEncoder(os.Stdout)
	for scanner.Scan() {
		var req map[string]interface{}
		if json.Unmarshal(scanner.Bytes(), &req) != nil {
			continue
		}
		response := s.handle(req)
		_ = enc.Encode(response)
	}
	if err := scanner.Err(); err != nil {
		fmt.Fprintln(os.Stderr, describeError(err))
	}
}

// handle 实现 initialize、tools/list、tools/call 三类 MCP 请求。
// 对通知请求不强制返回结果，对普通请求始终携带 JSON-RPC id。
func (s *Server) handle(req map[string]interface{}) map[string]interface{} {
	id := req["id"]
	method, _ := req["method"].(string)
	result := map[string]interface{}{}
	switch method {
	case "initialize":
		result = map[string]interface{}{"protocolVersion": "2024-11-05", "capabilities": map[string]interface{}{"tools": map[string]interface{}{}}, "serverInfo": map[string]string{"name": "tavily-mcp", "version": "0.2.23"}, "instructions": instructions}
	case "notifications/initialized":
		return map[string]interface{}{}
	case "tools/list":
		result = map[string]interface{}{"tools": toolDefinitions()}
	case "tools/call":
		p, _ := req["params"].(map[string]interface{})
		name, _ := p["name"].(string)
		args, _ := p["arguments"].(map[string]interface{})
		result, _ = s.callTool(name, args)
	default:
		return map[string]interface{}{"jsonrpc": "2.0", "id": id, "error": map[string]interface{}{"code": -32601, "message": "Method not found"}}
	}
	return map[string]interface{}{"jsonrpc": "2.0", "id": id, "result": result}
}

// toolDefinitions 返回工具名称和简要描述。详细参数仍由 Tavily API 校验，
// 这样客户端可以发现全部六个入口，同时保持单文件实现可维护。
func toolDefinitions() []map[string]interface{} {
	names := []string{"tavily_search", "tavily_extract", "tavily_crawl", "tavily_map", "tavily_research", "tavily_feedback"}
	out := make([]map[string]interface{}, 0, len(names))
	for _, n := range names {
		out = append(out, map[string]interface{}{"name": n, "description": "Tavily " + strings.TrimPrefix(n, "tavily_") + " tool", "inputSchema": map[string]interface{}{"type": "object"}})
	}
	return out
}
