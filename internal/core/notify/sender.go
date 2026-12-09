package notify

// 渠道实现：飞书群机器人（IM）+ SMTP（邮件）。
//
// 两条设计原则：
//
//  1. **发送失败要能区分"重试有用"与"重试没用"**。网络抖动该重试，
//     4xx（URL 错了、被限流拉黑）重试只是白打日志。所以错误带上永久标记。
//  2. **模板与发送分开**。渲染是纯函数（好测、能给人看预览），
//     发送只管把渲染结果推出去。飞书卡片 JSON 与邮件 HTML 都在 render_*.go。

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/smtp"
	"strings"
	"time"

	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// PermanentError 表示"重试也不会成功"（地址错、参数错、被拉黑）。
// 分发器据此决定是记一条错误就跳过，还是向上抛。
type PermanentError struct{ Err error }

func (e PermanentError) Error() string { return e.Err.Error() }
func (e PermanentError) Unwrap() error { return e.Err }

// Permanent 把错误标成不可重试。nil 原样返回。
func Permanent(err error) error {
	if err == nil {
		return nil
	}
	return PermanentError{Err: err}
}

// IsPermanent 判断是否不可重试。
func IsPermanent(err error) bool {
	var pe PermanentError
	return errors.As(err, &pe)
}

// ---------- 飞书群机器人 ----------

// FeishuSender 往群机器人 webhook 发消息卡片。
//
// 用 interactive 卡片而不是纯文本：告警通知需要"一眼看清严重度"，
// 卡片头部的颜色是唯一能做到这点的东西 —— 纯文本里 S1 和 S3 长得一样。
type FeishuSender struct {
	// Webhook 是群机器人地址；为空时整条渠道降级为"只记日志"。
	Webhook string
	// Secret 是机器人开启"签名校验"后的密钥。为空则不签名。
	Secret string
	// SignAt 便于测试注入固定时间；为空用 time.Now。
	SignAt func() time.Time
	Client *http.Client
}

func (s *FeishuSender) client() *http.Client {
	if s.Client != nil {
		return s.Client
	}
	// 机器人后端慢是常事，5 秒足够；再长会拖住通知循环
	return &http.Client{Timeout: 5 * time.Second}
}

func (s *FeishuSender) now() time.Time {
	if s.SignAt != nil {
		return s.SignAt()
	}
	return time.Now()
}

// Sign 生成飞书要求的签名：base64(HMAC-SHA256(key=timestamp+"\n"+secret, data=""))。
//
// 这个算法反直觉（消息体为空、secret 拼进 key 而不是 data），
// 且 secret 一旦开启校验就必须每次都签名，否则报 19021。单独抽出来测。
func FeishuSign(secret string, ts int64) string {
	mac := hmac.New(sha256.New, []byte(fmt.Sprintf("%d\n%s", ts, secret)))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func (s *FeishuSender) Send(ctx context.Context, ch Channel, to Recipient, msg Message) error {
	url := strings.TrimSpace(to.Address)
	if url == "" {
		url = strings.TrimSpace(s.Webhook)
	}
	if url == "" {
		// 没配地址：不报错，记一条 —— 否则本地开发/未接 IM 的环境里
		// 每条告警都产生一条 Error，反而盖住真问题。
		logx.Ctx(ctx).Info("未配置飞书 webhook，跳过发送（消息仍会落到日志）",
			"kind", msg.Kind, "title", msg.Title, "to", to.ID)
		return nil
	}

	body := feishuPayload(msg, s.Secret, s.now().Unix())
	raw, err := json.Marshal(body)
	if err != nil {
		return Permanent(fmt.Errorf("渲染飞书卡片失败: %w", err))
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return Permanent(fmt.Errorf("飞书请求构造失败: %w", err))
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := s.client().Do(req)
	if err != nil {
		// 网络类错误：可以重试
		return fmt.Errorf("飞书发送失败: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	payload, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))

	if resp.StatusCode >= 400 && resp.StatusCode < 500 {
		// 4xx：URL 错 / 被限流 / 签名不对。重试无用，标永久。
		return Permanent(fmt.Errorf("飞书返回 %d: %s", resp.StatusCode, strings.TrimSpace(string(payload))))
	}
	if resp.StatusCode >= 500 {
		return fmt.Errorf("飞书返回 %d: %s", resp.StatusCode, strings.TrimSpace(string(payload)))
	}
	// 关键：飞书 HTTP 200 也可能是业务失败（code != 0），必须看 body
	var r struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	}
	if err := json.Unmarshal(payload, &r); err == nil && r.Code != 0 {
		// 签名错(19021)/机器人被停用这类，改配置才有用 → 永久
		return Permanent(fmt.Errorf("飞书业务错误 code=%d msg=%s", r.Code, r.Msg))
	}
	return nil
}

// ---------- 邮件（SMTP） ----------

// EmailSender 用 net/smtp 发信，不引第三方库。
//
// 只支持明文（含 STARTTLS）—— 公司内网 relay 通常够用；
// 需要 OAuth2/SSL 直连的话要换实现，那时再说，不要一开始就上重依赖。
type EmailSender struct {
	Host string
	Port int
	User string
	Pass string
	From string
	// StartTLS 为 true 时先 STARTTLS 再认证（多数内网 relay 的默认要求）
	StartTLS bool
	// LogOnly 为 true 时不真发，只记日志（本地与灰度期用）
	LogOnly bool
}

func (s *EmailSender) ready() bool {
	return strings.TrimSpace(s.Host) != "" && strings.TrimSpace(s.From) != ""
}

func (s *EmailSender) Send(ctx context.Context, ch Channel, to Recipient, msg Message) error {
	addr := strings.TrimSpace(to.Address)
	if addr == "" {
		// 值班组没有邮箱：不报错，记一条（与飞书同口径）
		logx.Ctx(ctx).Info("接收者没有邮箱，跳过邮件", "to", to.ID, "title", msg.Title)
		return nil
	}
	if !s.ready() || s.LogOnly {
		logx.Ctx(ctx).Info("未配置 SMTP，跳过邮件发送（消息仍会落到日志）",
			"to", addr, "subject", msg.Title, "kind", msg.Kind)
		return nil
	}

	raw := buildMail(s.From, addr, msg)
	port := s.Port
	if port == 0 {
		port = 25
	}
	var auth smtp.Auth
	if s.User != "" {
		auth = smtp.PlainAuth("", s.User, s.Pass, s.Host)
	}
	if err := smtp.SendMail(fmt.Sprintf("%s:%d", s.Host, port), auth, s.From, []string{addr}, raw); err != nil {
		// SMTP 的错误很难可靠区分可重试性（4xx 临时 / 5xx 永久在文本里），
		// 所以一律当可重试，交给上层限次 —— 宁可多试，不要漏告警。
		return fmt.Errorf("发邮件失败: %w", err)
	}
	return nil
}

// buildMail 组装 MIME 邮件。头部用 \r\n（RFC 5322），HTML 部分用 base64 编码
// 避免中文被中转网关改写。
func buildMail(from, to string, msg Message) []byte {
	var b bytes.Buffer
	writeHeader := func(k, v string) { fmt.Fprintf(&b, "%s: %s\r\n", k, encodeHeader(v)) }

	writeHeader("From", from)
	writeHeader("To", to)
	writeHeader("Subject", msg.Title)
	writeHeader("Date", msg.At.Format(time.RFC1123Z))
	writeHeader("MIME-Version", "1.0")
	b.WriteString("Content-Type: text/html; charset=UTF-8\r\n")
	b.WriteString("Content-Transfer-Encoding: base64\r\n")
	b.WriteString("\r\n")

	html := renderEmailHTML(msg)
	// 每行不超过 76 字符是 SMTP 的硬要求，否则有些 relay 会截断
	encoded := base64.StdEncoding.EncodeToString([]byte(html))
	for len(encoded) > 76 {
		b.WriteString(encoded[:76])
		b.WriteString("\r\n")
		encoded = encoded[76:]
	}
	b.WriteString(encoded)
	b.WriteString("\r\n")
	return b.Bytes()
}

// encodeHeader 对非 ASCII 头部做 RFC 2047 编码（主题里的中文必须走这一步）。
func encodeHeader(v string) string {
	ascii := true
	for i := 0; i < len(v); i++ {
		if v[i] > 127 {
			ascii = false
			break
		}
	}
	if ascii {
		return v
	}
	return "=?UTF-8?B?" + base64.StdEncoding.EncodeToString([]byte(v)) + "?="
}

// ---------- 组合发送器 ----------

// MultiSender 按渠道把消息分给具体实现。
//
// 一张表配齐：im → 飞书，email → SMTP，phone → 电话网关（暂缺）。
// phone 未接时记一条 Warn 并当成功 —— 否则升级流程会因为"电话发不出去"
// 整个失败，而 IM 其实已经到了。
type MultiSender struct {
	IM    Sender
	Email Sender
	Phone Sender
}

func (m *MultiSender) Send(ctx context.Context, ch Channel, to Recipient, msg Message) error {
	var s Sender
	switch ch {
	case ChannelIM:
		s = m.IM
	case ChannelEmail:
		s = m.Email
	case ChannelPhone:
		s = m.Phone
	default:
		return Permanent(fmt.Errorf("未知渠道 %q", ch))
	}
	if s == nil {
		logx.Ctx(ctx).Warn("渠道未配置实现，跳过", "channel", ch, "to", to.ID, "kind", msg.Kind)
		return nil
	}
	return s.Send(ctx, ch, to, msg)
}
