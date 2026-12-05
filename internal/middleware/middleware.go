// middleware 中间件：RequestID / AccessLog（M-A6 统一访问日志出口）/
// AKSKAuth（M-A6 服务间验签，16 号 §9 服务鉴权基线）。
package middleware

import (
	"crypto/rand"
	"encoding/hex"
	"io"
	"log/slog"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/tracerbiubiubiu/zhuzhao-utils/aksk"
	"github.com/tracerbiubiubiu/zhuzhao-utils/response"
)

// RequestID 读入站 X-Request-ID（zhuzhao 网关转发必带），缺省自生成并回显
// 响应头；zhuzhao 审计行与 activelist 访问日志以此跨查（ADR-003 审计落点机制）。
func RequestID() gin.HandlerFunc {
	return func(c *gin.Context) {
		rid := c.GetHeader("X-Request-ID")
		if rid == "" {
			rid = "req-" + randomHex(16)
		}
		c.Set("request_id", rid)
		c.Header("X-Request-ID", rid)
		c.Next()
	}
}

// AKSKAuth 服务间 AK/SK HMAC 验签（M-A6；utils aksk canonical 覆盖
// X-Request-ID / X-Operator——「明文 X-Operator 入签名覆盖」2026-09-03 基线）。
// callers = 验签密钥环（AK→SK，当前唯一调用方 zhuzhao）；maxBodyBytes = 读体上限
// （普通路由由装配传16MiB；import独立走utils GinStreamingMiddleware，
// 不经过本内存中间件，避免前置截断或把整个大文件载入内存）。
// 失败响应与归因由 utils 统一承接（2026-09-16 服务间验签统一批）：onFail=
// response.AKSKFail()（信封 + 分档中文文案）；验签通过后 caller/operator 由
// GinMiddleware 写入 ctx（原独立 Operator 中间件退役）。
// 空密钥环 = 全部请求 401（请求级 fail-closed；启动级在 app.InitializeApp）。
func AKSKAuth(callers map[string][]byte, maxBodyBytes int64, logger *slog.Logger) gin.HandlerFunc {
	keys := callers
	if keys == nil {
		keys = map[string][]byte{}
	}
	v := &aksk.Verifier{Keys: keys, MaxBodyBytes: maxBodyBytes, Logger: logger}
	return aksk.GinMiddleware(v, response.AKSKFail())
}

// AccessLog 统一访问日志出口（16 号 §9：每请求一行）。2026-12-06 安全整改：
// 默认不再读取/记录业务请求正文（原 query+body 前 4KB 快照）与查询串——两者
// 可含工单内部备注、凭据等业务敏感数据，访问日志不是脱敏层，宁可少记。现仅
// 记录路由模板（不落真实路径参数）、已验签调用方、请求号、请求大小、状态码
// 与耗时；X-Request-ID 由 RequestID 回显响应头。挂载于全局（探针也留痕）。
func AccessLog(logger *slog.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		if logger == nil {
			c.Next()
			return
		}
		start := time.Now()
		// 请求大小：包一层旁路计数 Reader 统计下游实际读取量，只累加字节计数，
		// 不缓冲不截断；未被读取（如验签前置 401）时回退 ContentLength 声明值。
		var counter *countingBody
		if c.Request.Body != nil {
			counter = &countingBody{rc: c.Request.Body}
			c.Request.Body = counter
		}
		c.Next()
		op := c.GetString(aksk.ContextKeyOperator)
		if op == "" {
			op = "system" // §9：X-Operator 缺失兜底口径
		}
		// 路由模板替代原始 path：真实路径含工单/实体 ID，模板即可定位到 handler；
		// 未匹配路由（404）回退固定占位，不回记原始路径。
		route := c.FullPath()
		if route == "" {
			route = "unmatched"
		}
		var size int64
		if counter != nil {
			size = counter.n
		}
		if size == 0 && c.Request.ContentLength > 0 {
			size = c.Request.ContentLength
		}
		logger.Info("access",
			"method", c.Request.Method,
			"route", route,
			"status", c.Writer.Status(),
			"operator", op,
			"request_id", c.GetString("request_id"),
			"size_bytes", size,
			"duration_ms", time.Since(start).Milliseconds(),
			// caller 归因（standards §6：服务间验签场景应含）——utils GinMiddleware
			// 验签通过后写入 ctx；未挂验签（直连开发态）时为空串，照样出字段保持
			// 行结构稳定
			"caller", c.GetString(aksk.ContextKeyCaller),
		)

		// 错误级出口（A6）：消费 c.Errors——当前唯一来源是 export 流中途截断
		//（响应头已发无法改状态码，handler 只能 attach），此前无人消费 = 服务端
		// 无日志的静默失败。带请求上下文单列一行；无错误不产生额外日志。
		if ge := c.Errors.Last(); ge != nil {
			logger.Error("request error",
				"method", c.Request.Method,
				"route", route,
				"status", c.Writer.Status(),
				"operator", op,
				"request_id", c.GetString("request_id"),
				"err", ge.Err.Error(),
			)
		}
	}
}

// countingBody 旁路计数 Reader：原样透传字节流（不缓冲、不截断、不改序），
// 仅累计已读字节数供访问日志记请求大小——后续验签与 handler 所见流与未包装
// 时逐字节一致。
type countingBody struct {
	rc io.ReadCloser
	n  int64
}

func (b *countingBody) Read(p []byte) (int, error) {
	n, err := b.rc.Read(p)
	b.n += int64(n)
	return n, err
}

func (b *countingBody) Close() error { return b.rc.Close() }

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
