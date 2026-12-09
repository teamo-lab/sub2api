package service

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// GeminiFirstAnswerTimeoutReason：开了预读保活后，从上游回响应头起超过 gateway.gemini_peek_max_wait
// 仍没有第一段回答。和首字超时一样，此时还没有任何回答交给客户端，换下一个账号。
const GeminiFirstAnswerTimeoutReason GatewayFailureReason = "first_answer_timeout"

// geminiPeekWriterKey 存放本次请求的预读保活 writer（整个请求共用一个，换号时不重建）。
const geminiPeekWriterKey = "gemini_peek_keepalive_writer"

// geminiPeekKeepaliveFrame 是保活写出的 SSE 注释行；SSE 解析器按规范直接忽略注释行。
var geminiPeekKeepaliveFrame = []byte(": keepalive\n\n")

// geminiPeekWriter 解决「空回复预读」和长思考请求的冲突。
//
// peekGeminiResponseForEmpty 在第一段真正的回答出现之前不把任何字节交给客户端，这样判空时还能换号。
// 但高思考强度的请求要想好几分钟，这段时间下游一个字节都收不到：router 的首包超时（240 秒）会先掐断，
// 再把请求转去原价兜底渠道（12-08 一笔 neon 请求在 g85/g82/g84 三跳都这样超时，hoyo 其实 4 秒就开始思考）。
//
// 做法：预读期间按间隔往下游写 SSE 注释行。首拍延后一个间隔，之前很快就判空或出错的请求仍走原来的
// HTTP 状态码；首拍之后响应头固化为 200：
//   - 保活字节不算「已经给客户端写了回答」：handler 用 GeminiPeekAdjustedWrittenSize 判断能否换号，
//     预读期间判空照样换下一个账号；
//   - 之后请求侧再写的 JSON 文档（换号耗尽的错误、下一个账号的 4xx 映射等）自动改成 SSE 错误帧，
//     不会把一段 JSON 混进已经开始的事件流；router 在提交前看到错误帧会按可重试失败换渠道。
//
// writer 装上之后整个请求都留在 c.Writer 上（换号时复用），保活只在 startBeats/stopBeats 之间跑。
type geminiPeekWriter struct {
	gin.ResponseWriter
	c *gin.Context

	mu sync.Mutex
	// committed：保活已经把响应头写成 200。
	committed bool
	// keepaliveBytes：保活已写出的注释字节（整个请求累计）。
	keepaliveBytes int
	// status：提交之后请求侧想写的状态码（只用于把错误记进 ops，不再写到线上）。
	status int
	beat   *geminiPeekBeat
}

type geminiPeekBeat struct {
	stop    chan struct{}
	stopped bool
}

// geminiPeekWriterFor 返回本次请求的预读保活 writer，没有就装上。
func geminiPeekWriterFor(c *gin.Context) *geminiPeekWriter {
	if c == nil || c.Writer == nil {
		return nil
	}
	if v, ok := c.Get(geminiPeekWriterKey); ok {
		if w, ok := v.(*geminiPeekWriter); ok && w != nil {
			return w
		}
	}
	w := &geminiPeekWriter{ResponseWriter: c.Writer, c: c}
	c.Set(geminiPeekWriterKey, w)
	c.Writer = w
	return w
}

func geminiPeekWriterOf(c *gin.Context) *geminiPeekWriter {
	if c == nil {
		return nil
	}
	v, ok := c.Get(geminiPeekWriterKey)
	if !ok {
		return nil
	}
	w, _ := v.(*geminiPeekWriter)
	return w
}

// GeminiPeekKeepaliveCommitted 报告保活是否已把本次请求的响应头提交为 200。
func GeminiPeekKeepaliveCommitted(c *gin.Context) bool {
	w := geminiPeekWriterOf(c)
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.committed
}

// GeminiPeekAdjustedWrittenSize 返回扣掉预读保活字节后的已写字节数；没有保活时等于 c.Writer.Size()。
// 只有保活字节时归一化为 -1（gin 的「未写出」哨兵值），和 Forward 之前的快照可比。
// handler 用「Forward 前后是否变化」判断是否已向客户端写出回答、还能不能换号，保活字节不能算进去。
func GeminiPeekAdjustedWrittenSize(c *gin.Context) int {
	if c == nil || c.Writer == nil {
		return -1
	}
	w := geminiPeekWriterOf(c)
	if w == nil {
		return c.Writer.Size()
	}
	w.mu.Lock()
	size := w.ResponseWriter.Size()
	keepalive := w.keepaliveBytes
	w.mu.Unlock()
	if size < 0 || keepalive <= 0 {
		return size
	}
	if real := size - keepalive; real > 0 {
		return real
	}
	return -1
}

// startBeats 开始保活：每 interval 写一条注释行，第一条延后一个 interval。已经在跑时不重复启动。
func (w *geminiPeekWriter) startBeats(interval time.Duration) {
	if w == nil || interval <= 0 {
		return
	}
	w.mu.Lock()
	if w.beat != nil {
		w.mu.Unlock()
		return
	}
	b := &geminiPeekBeat{stop: make(chan struct{})}
	w.beat = b
	w.mu.Unlock()

	var reqDone <-chan struct{}
	if w.c != nil && w.c.Request != nil {
		reqDone = w.c.Request.Context().Done()
	}
	go func() {
		timer := time.NewTimer(interval)
		defer timer.Stop()
		for {
			select {
			case <-b.stop:
				return
			case <-reqDone:
				return
			case <-timer.C:
			}
			if !w.beatOnce(b) {
				return
			}
			timer.Reset(interval)
		}
	}()
}

// beatOnce 在锁内写一条保活；b 已经停掉（或写失败）时返回 false。
func (w *geminiPeekWriter) beatOnce(b *geminiPeekBeat) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if b.stopped || w.beat != b {
		return false
	}
	if !w.committed {
		h := w.ResponseWriter.Header()
		h.Set("Content-Type", "text/event-stream")
		h.Set("Cache-Control", "no-cache")
		h.Set("Connection", "keep-alive")
		h.Set("X-Accel-Buffering", "no")
		w.ResponseWriter.WriteHeader(http.StatusOK)
		w.committed = true
	}
	n, err := w.ResponseWriter.Write(geminiPeekKeepaliveFrame)
	w.keepaliveBytes += n
	if err != nil {
		w.stopBeatLocked()
		return false
	}
	w.ResponseWriter.Flush()
	return true
}

// stopBeats 停止保活；幂等。返回后不会再有保活字节写出。
func (w *geminiPeekWriter) stopBeats() {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.stopBeatLocked()
	w.mu.Unlock()
}

func (w *geminiPeekWriter) stopBeatLocked() {
	if w.beat == nil {
		return
	}
	if !w.beat.stopped {
		w.beat.stopped = true
		close(w.beat.stop)
	}
	w.beat = nil
}

// ---- 请求侧写方法：先停保活（锁内建立 happens-before），提交后把 JSON 文档改成 SSE 错误帧 ----

func (w *geminiPeekWriter) Header() http.Header {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.ResponseWriter.Header()
}

func (w *geminiPeekWriter) WriteHeader(code int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.stopBeatLocked()
	if w.committed {
		// 线上已经是 200，只记下来，转换错误帧时用。
		w.status = code
		return
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *geminiPeekWriter) WriteHeaderNow() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.stopBeatLocked()
	if w.committed {
		return
	}
	w.ResponseWriter.WriteHeaderNow()
}

func (w *geminiPeekWriter) Write(data []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.stopBeatLocked()
	if w.committed && geminiLooksLikeJSONDocument(data) {
		if _, err := w.ResponseWriter.Write(w.jsonAsSSEErrorFrameLocked(data)); err != nil {
			return 0, err
		}
		w.ResponseWriter.Flush()
		// 对调用方报告原长度：它写的是这段 JSON。
		return len(data), nil
	}
	return w.ResponseWriter.Write(data)
}

func (w *geminiPeekWriter) WriteString(s string) (int, error) {
	return w.Write([]byte(s))
}

func (w *geminiPeekWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.ResponseWriter.Flush()
}

func (w *geminiPeekWriter) Status() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.ResponseWriter.Status()
}

func (w *geminiPeekWriter) Size() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.ResponseWriter.Size()
}

func (w *geminiPeekWriter) Written() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.ResponseWriter.Written()
}

func (w *geminiPeekWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if w.ResponseWriter == nil {
		return nil, nil, errors.New("response writer released")
	}
	return w.ResponseWriter.Hijack()
}

func (w *geminiPeekWriter) CloseNotify() <-chan bool {
	return w.ResponseWriter.CloseNotify()
}

func (w *geminiPeekWriter) Pusher() http.Pusher {
	return w.ResponseWriter.Pusher()
}

// geminiLooksLikeJSONDocument：一段写入是不是完整的 JSON 文档（错误体），而不是 SSE 帧。
// SSE 帧以 data:/event:/id:/retry:/注释或空行开头，不会以 { 或 [ 开头。
func geminiLooksLikeJSONDocument(data []byte) bool {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || (trimmed[0] != '{' && trimmed[0] != '[') {
		return false
	}
	return json.Valid(trimmed)
}

// jsonAsSSEErrorFrameLocked 把提交之后写的 JSON 文档包成一个 SSE 帧，并把它记成流内失败（ops 按错误计）。
// Anthropic 格式（type=error）带上 event: error；其它协议（OpenAI {"error":…}、Gemini {"error":…}）
// 直接作为 data 帧。router 在提交前看到这类帧会按可重试失败换渠道。
func (w *geminiPeekWriter) jsonAsSSEErrorFrameLocked(data []byte) []byte {
	var compact bytes.Buffer
	if err := json.Compact(&compact, bytes.TrimSpace(data)); err != nil {
		compact.Reset()
		compact.Write(bytes.TrimSpace(data))
	}
	payload := compact.Bytes()
	root := gjson.ParseBytes(payload)

	status := w.status
	if status == 0 {
		status = http.StatusBadGateway
	}
	errType := strings.TrimSpace(root.Get("error.type").String())
	if errType == "" {
		errType = strings.TrimSpace(root.Get("error.status").String())
	}
	if errType == "" {
		errType = "upstream_error"
	}
	message := strings.TrimSpace(root.Get("error.message").String())
	if message == "" {
		message = "Upstream request failed"
	}
	if status >= http.StatusBadRequest || root.Get("error").Exists() {
		MarkOpsStreamFailure(w.c, errType, "", message, status)
	}

	var frame bytes.Buffer
	if root.Get("type").String() == "error" {
		frame.WriteString("event: error\n")
	}
	frame.WriteString("data: ")
	frame.Write(payload)
	frame.WriteString("\n\n")
	return frame.Bytes()
}

// ---- 配置 ----

// geminiPeekKeepaliveInterval 返回预读保活间隔；客户端不是流式、上游不是流式或配置关闭时为 0。
func (s *GeminiMessagesCompatService) geminiPeekKeepaliveInterval(clientStream, upstreamStream bool) time.Duration {
	if !clientStream || !upstreamStream || s == nil || s.cfg == nil || s.cfg.Gateway.GeminiPeekKeepaliveInterval <= 0 {
		return 0
	}
	return time.Duration(s.cfg.Gateway.GeminiPeekKeepaliveInterval) * time.Second
}

// geminiPeekMaxWait 返回开了保活时等第一段回答的上限；没开保活或配置为 0 时不限。
func (s *GeminiMessagesCompatService) geminiPeekMaxWait(keepalive time.Duration) time.Duration {
	if keepalive <= 0 || s == nil || s.cfg == nil || s.cfg.Gateway.GeminiPeekMaxWait <= 0 {
		return 0
	}
	return time.Duration(s.cfg.Gateway.GeminiPeekMaxWait) * time.Second
}
