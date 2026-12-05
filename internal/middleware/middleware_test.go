// M-A6 中间件单测：AK/SK 验签（通过/拒绝/上限/空环 fail-closed）+ Operator 透传
// + AccessLog 出口。utils aksk 的窗口/重放语义由其自带测试盖，此处只验接线。
package middleware

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/tracerbiubiubiu/zhuzhao-utils/aksk"
)

const (
	testAK = "zhuzhao"
	testSK = "sk-it"
)

// newAuthEngine 验签链测试台：捕获 /ping 命中时的 operator 与 request_id。
func newAuthEngine(callers map[string][]byte, maxBody int64) (*gin.Engine, *string, *string) {
	gin.SetMode(gin.ReleaseMode)
	op, rid := "", ""
	r := gin.New()
	r.Use(RequestID(), AKSKAuth(callers, maxBody, nil))
	r.GET("/ping", func(c *gin.Context) {
		op = c.GetString(aksk.ContextKeyOperator)
		rid = c.GetString("request_id")
		c.String(http.StatusOK, "pong")
	})
	r.POST("/echo", func(c *gin.Context) { c.String(http.StatusOK, "ok") })
	return r, &op, &rid
}

func TestAKSKAuth_SignedRequestPasses(t *testing.T) {
	r, op, rid := newAuthEngine(map[string][]byte{testAK: []byte(testSK)}, 1<<20)
	req := httptest.NewRequest(http.MethodGet, "/ping", nil)
	req.Header.Set("X-Request-ID", "req-fixed")
	aksk.Sign(req, nil, aksk.SignOptions{AK: testAK, SK: []byte(testSK),
		RequestID: "req-fixed", Operator: "op-1"})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "op-1", *op)
	require.Equal(t, "req-fixed", *rid)
}

func TestAKSKAuth_MissingOperatorFallsBackToSystem(t *testing.T) {
	r, op, _ := newAuthEngine(map[string][]byte{testAK: []byte(testSK)}, 1<<20)
	req := httptest.NewRequest(http.MethodGet, "/ping", nil)
	aksk.Sign(req, nil, aksk.SignOptions{AK: testAK, SK: []byte(testSK)})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "system", *op)
}

func TestAKSKAuth_WrongSKRejected(t *testing.T) {
	r, _, _ := newAuthEngine(map[string][]byte{testAK: []byte(testSK)}, 1<<20)
	req := httptest.NewRequest(http.MethodGet, "/ping", nil)
	aksk.Sign(req, nil, aksk.SignOptions{AK: testAK, SK: []byte("sk-other")})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusUnauthorized, w.Code)
	require.Contains(t, w.Body.String(), `"code":10002`)
}

func TestAKSKAuth_MissingAuthorizationRejected(t *testing.T) {
	r, _, _ := newAuthEngine(map[string][]byte{testAK: []byte(testSK)}, 1<<20)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/ping", nil))
	require.Equal(t, http.StatusUnauthorized, w.Code)
	require.Contains(t, w.Body.String(), `"code":10002`)
}

func TestAKSKAuth_EmptyKeyRingFailsClosed(t *testing.T) {
	r, _, _ := newAuthEngine(map[string][]byte{}, 1<<20)
	req := httptest.NewRequest(http.MethodGet, "/ping", nil)
	aksk.Sign(req, nil, aksk.SignOptions{AK: testAK, SK: []byte(testSK)})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusUnauthorized, w.Code)
}

func TestAKSKAuth_BodyOverLimitRejected413(t *testing.T) {
	r, _, _ := newAuthEngine(map[string][]byte{testAK: []byte(testSK)}, 8) // 上限 8B
	body := strings.Repeat("x", 100)
	req := httptest.NewRequest(http.MethodPost, "/ping", strings.NewReader(body))
	aksk.Sign(req, []byte(body), aksk.SignOptions{AK: testAK, SK: []byte(testSK)})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusRequestEntityTooLarge, w.Code)
	require.Contains(t, w.Body.String(), `"code":10001`)
}

func TestAKSKAuth_SignedBodyRoundTripsToHandler(t *testing.T) {
	gin.SetMode(gin.ReleaseMode)
	got := ""
	r := gin.New()
	r.Use(RequestID(), AKSKAuth(map[string][]byte{testAK: []byte(testSK)}, 1<<20, nil))
	r.POST("/echo", func(c *gin.Context) {
		b := make([]byte, 64)
		n, _ := c.Request.Body.Read(b)
		got = string(b[:n])
		c.String(http.StatusOK, "ok")
	})
	payload := `{"data":{"name":"n1"}}`
	req := httptest.NewRequest(http.MethodPost, "/echo", strings.NewReader(payload))
	aksk.Sign(req, []byte(payload), aksk.SignOptions{AK: testAK, SK: []byte(testSK)})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, payload, got, "验签读体后须还原 body，handler 才能完整绑定")
}

// AccessLog 最小化契约（2026-12-06 安全整改）：默认不再读取/记录业务请求正文
// 与查询串（两者可含工单内部备注等敏感数据），仅记录路由模板、已验签调用方、
// 请求号、请求大小、状态码与耗时。
func TestAccessLog_EmitsOneLinePerRequest(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.Use(RequestID(), AccessLog(logger))
	r.GET("/ping", func(c *gin.Context) { c.String(http.StatusOK, "pong") })
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/ping?x=1", nil))

	var rec map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &rec))
	require.Equal(t, "access", rec["msg"])
	require.EqualValues(t, http.StatusOK, rec["status"])
	require.Equal(t, "GET", rec["method"])
	require.Equal(t, "/ping", rec["route"])
	require.Equal(t, "system", rec["operator"]) // 未挂 Operator 中间件时的零值口径
	require.NotEmpty(t, rec["request_id"])
	require.Contains(t, rec, "duration_ms") // 亚毫秒请求可为 0，只验字段在场
	require.Nil(t, rec["path"], "原始 path 退役（改路由模板）")
	require.Nil(t, rec["query"], "查询串退役")
	require.Nil(t, rec["params"], "正文快照退役")
}

func TestAccessLog_DoesNotReadBodyOrSensitiveQuery(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.Use(RequestID(), AccessLog(logger))
	seen := ""
	r.POST("/data/:typeName", func(c *gin.Context) {
		b, _ := io.ReadAll(c.Request.Body)
		seen = string(b)
		c.String(http.StatusOK, "ok")
	})
	payload := `{"note":"内部备注-secret-body","amount":1}`
	req := httptest.NewRequest(http.MethodPost, "/data/orders?token=sk-secret-query", strings.NewReader(payload))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	line := buf.String()
	require.Equal(t, payload, seen, "AccessLog 不得消费 body——handler 须见完整正文")
	require.NotContains(t, line, "内部备注-secret-body", "请求正文不得进日志")
	require.NotContains(t, line, "sk-secret-query", "查询串不得进日志")
	var rec map[string]any
	require.NoError(t, json.Unmarshal([]byte(line), &rec))
	require.Nil(t, rec["params"])
	require.Nil(t, rec["query"])
}

func TestAccessLog_RouteTemplateNotRawPath(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.Use(RequestID(), AccessLog(logger))
	r.GET("/data/:typeName", func(c *gin.Context) { c.String(http.StatusOK, "ok") })
	r.GET("/nope", func(c *gin.Context) { c.String(http.StatusOK, "ok") })

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/data/order-9f3e?x=1", nil))
	var rec map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &rec))
	require.Equal(t, "/data/:typeName", rec["route"], "应记录路由模板而非真实路径")
	require.NotContains(t, buf.String(), "order-9f3e", "路径中的真实 ID 不得进日志")

	buf.Reset()
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/never-registered", nil))
	rec = map[string]any{}
	require.NoError(t, json.Unmarshal(buf.Bytes(), &rec))
	require.Equal(t, "unmatched", rec["route"], "未匹配路由不得回退记录原始路径")
}

func TestAccessLog_RequestSize(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.Use(RequestID(), AccessLog(logger))
	r.POST("/echo", func(c *gin.Context) {
		_, _ = io.Copy(io.Discard, c.Request.Body) // handler 全量消费，计数应等于 body 长度
		c.String(http.StatusOK, "ok")
	})
	payload := strings.Repeat("x", 5432)
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/echo", strings.NewReader(payload)))
	var rec map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &rec))
	require.EqualValues(t, len(payload), rec["size_bytes"], "已读取时按实际读取量计")

	buf.Reset()
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/echo", nil))
	rec = map[string]any{}
	require.NoError(t, json.Unmarshal(buf.Bytes(), &rec))
	require.EqualValues(t, 0, rec["size_bytes"], "无 body 请求大小为 0")
}

func TestAccessLog_RecordsVerifiedCaller(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.Use(RequestID(), AccessLog(logger))
	// 模拟 AccessLog 之后的验签中间件写入 caller/operator（utils GinMiddleware 同位）
	r.Use(func(c *gin.Context) {
		c.Set(aksk.ContextKeyCaller, testAK)
		c.Set(aksk.ContextKeyOperator, "op-1")
		c.Next()
	})
	r.GET("/ping", func(c *gin.Context) { c.String(http.StatusOK, "pong") })
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/ping", nil))

	var rec map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &rec))
	require.Equal(t, testAK, rec["caller"])
	require.Equal(t, "op-1", rec["operator"])
}

func TestAccessLog_NilLoggerNoop(t *testing.T) {
	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.Use(AccessLog(nil))
	r.GET("/ping", func(c *gin.Context) { c.String(http.StatusOK, "pong") })
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/ping", nil))
	require.Equal(t, http.StatusOK, w.Code)
}

// A6 错误级出口：attach 到 c.Errors 的错误由 AccessLog 消费为 ERROR 行
// （request_id/operator 上下文齐全）——export 流中途截断不再服务端无日志。
func TestAccessLog_ErrorLineForAttachedError(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.Use(RequestID(), AccessLog(logger))
	r.GET("/boom", func(c *gin.Context) {
		_ = c.Error(errors.New("stream truncated")) // 头已发场景：状态仍是 2xx
		c.String(http.StatusOK, "partial")
	})
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/boom", nil))

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	require.Len(t, lines, 2, "access 行 + request error 行")
	var errLine map[string]any
	require.NoError(t, json.Unmarshal([]byte(lines[1]), &errLine))
	require.Equal(t, "request error", errLine["msg"])
	require.Equal(t, "stream truncated", errLine["err"])
	require.Equal(t, "ERROR", errLine["level"])
	require.NotEmpty(t, errLine["request_id"])
	require.Equal(t, "system", errLine["operator"])
	require.Equal(t, "/boom", errLine["route"], "错误行同样记路由模板")
	require.Nil(t, errLine["path"], "错误行不得记录原始路径")
}

// 时间窗语义抽验：签发时刻拨回 10 分钟（> 默认 ±5min 窗口）→ 401。
func TestAKSKAuth_ExpiredTimestampRejected(t *testing.T) {
	r, _, _ := newAuthEngine(map[string][]byte{testAK: []byte(testSK)}, 1<<20)
	old := time.Now().Add(-10 * time.Minute)
	req := httptest.NewRequest(http.MethodGet, "/ping", nil)
	aksk.Sign(req, nil, aksk.SignOptions{AK: testAK, SK: []byte(testSK), Now: func() time.Time { return old }})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusUnauthorized, w.Code)
}
