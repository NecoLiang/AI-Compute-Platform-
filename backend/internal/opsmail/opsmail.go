// Package opsmail 运营待办邮件提醒: 定时汇总新出现的待处理事项(供给方入驻申请、企业认证、商品上架审核、
// 退款申请、开票申请、工单、线索), 发到运营邮箱。未配置 mail.* 时整体不启用。
package opsmail

import (
	"crypto/tls"
	"database/sql"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/mail"
	"net/smtp"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
)

// Config 由 main 从 mail.* / MAIL_* 装配。host/username/password/ops_to 要么全空(不启用), 要么全配。
type Config struct {
	Host     string // SMTP 服务器, 如 smtp.qiye.aliyun.com
	Port     int    // 留空 465(SMTP over TLS)
	Username string // 发信邮箱账号
	Password string // 发信邮箱密码/客户端授权码 — 敏感, 只从环境变量注入
	From     string // 发件人地址, 留空用 Username
	OpsTo    string // 运营收件人, 逗号分隔
	SiteURL  string // 邮件内链接前缀, 如 https://omnisline.com
}

// Sender 发一封纯文本邮件。
type Sender interface {
	Send(to []string, subject, body string) error
}

type smtpSender struct {
	host, addr, username, password, from string
	timeout                              time.Duration
}

// New 全空返回 (nil, nil): 不启用; 半配置报错, 不静默降级。
func New(cfg Config) (*Watcher, error) {
	required := []string{cfg.Host, cfg.Username, cfg.Password, cfg.OpsTo}
	set := 0
	for _, v := range required {
		if strings.TrimSpace(v) != "" {
			set++
		}
	}
	if set == 0 {
		return nil, nil
	}
	if set != len(required) {
		return nil, fmt.Errorf("mail.host/username/password/ops_to 必须同时配置")
	}
	from := strings.TrimSpace(cfg.From)
	if from == "" {
		from = cfg.Username
	}
	if _, err := mail.ParseAddress(from); err != nil {
		return nil, fmt.Errorf("mail.from 无效: %w", err)
	}
	var to []string
	for _, raw := range strings.Split(cfg.OpsTo, ",") {
		if raw = strings.TrimSpace(raw); raw == "" {
			continue
		}
		addr, err := mail.ParseAddress(raw)
		if err != nil {
			return nil, fmt.Errorf("mail.ops_to 含无效地址 %q", raw)
		}
		to = append(to, addr.Address)
	}
	if len(to) == 0 {
		return nil, fmt.Errorf("mail.ops_to 未包含收件人")
	}
	port := cfg.Port
	if port == 0 {
		port = 465
	}
	site := strings.TrimRight(strings.TrimSpace(cfg.SiteURL), "/")
	if site == "" {
		site = "https://omnisline.com"
	}
	return &Watcher{to: to, site: site, sender: &smtpSender{host: cfg.Host, addr: net.JoinHostPort(cfg.Host, fmt.Sprint(port)),
		username: cfg.Username, password: cfg.Password, from: from, timeout: 20 * time.Second}}, nil
}

// Send 经 SMTP over TLS(隐式 TLS, 465)发信; 校验服务器证书。
func (s *smtpSender) Send(to []string, subject, body string) error {
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: s.timeout}, "tcp", s.addr, &tls.Config{ServerName: s.host, MinVersion: tls.VersionTLS12})
	if err != nil {
		return fmt.Errorf("连接邮件服务器失败: %w", err)
	}
	_ = conn.SetDeadline(time.Now().Add(s.timeout))
	client, err := smtp.NewClient(conn, s.host)
	if err != nil {
		_ = conn.Close()
		return err
	}
	defer client.Close()
	if err := client.Auth(smtp.PlainAuth("", s.username, s.password, s.host)); err != nil {
		return fmt.Errorf("邮件服务器登录失败: %w", err)
	}
	if err := client.Mail(s.from); err != nil {
		return err
	}
	for _, rcpt := range to {
		if err := client.Rcpt(rcpt); err != nil {
			return fmt.Errorf("收件人 %s 被拒绝: %w", rcpt, err)
		}
	}
	w, err := client.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write(buildMessage(s.from, to, subject, body, time.Now())); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	return client.Quit()
}

// buildMessage RFC 5322 纯文本邮件(UTF-8, 标题按 RFC 2047 编码, 正文行尾 CRLF)。
func buildMessage(from string, to []string, subject, body string, now time.Time) []byte {
	clean := func(s string) string { return strings.NewReplacer("\r", " ", "\n", " ").Replace(s) }
	var b strings.Builder
	b.WriteString("From: " + mime.QEncoding.Encode("utf-8", "万象平台通知") + " <" + clean(from) + ">\r\n")
	b.WriteString("To: " + clean(strings.Join(to, ", ")) + "\r\n")
	b.WriteString("Subject: " + mime.QEncoding.Encode("utf-8", clean(subject)) + "\r\n")
	b.WriteString("Date: " + now.Format(time.RFC1123Z) + "\r\n")
	b.WriteString("MIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: 8bit\r\n\r\n")
	b.WriteString(strings.ReplaceAll(strings.ReplaceAll(body, "\r\n", "\n"), "\n", "\r\n"))
	return []byte(b.String())
}

// Watcher 汇总新增待办并发信。游标(上次已通知到的时刻)存 system_config.ops_mail_cursor, 发信成功才前移:
// 发信失败下轮重发, 不丢提醒。首次运行(无游标)汇总当前全部待办。
type Watcher struct {
	to     []string
	site   string
	sender Sender
}

const cursorKey = "ops_mail_cursor"

type category struct {
	title, page string
	// query 取 (描述, 时间), 参数为游标; 只列仍处于待处理状态的行。
	query string
}

var categories = []category{
	{"供给方入驻申请", "/admin/reviews", `SELECT CONCAT('用户 #', q.user_id, ' · ', COALESCE(NULLIF(q.cert_name,''), '入驻申请')) AS label, q.created_at AS at
		FROM supplier_qualifications q WHERE q.status='pending' AND q.created_at > ? ORDER BY q.created_at`},
	{"企业认证", "/admin/reviews", `SELECT CONCAT(e.name, '(用户 #', e.user_id, ')') AS label, COALESCE(e.updated_at, e.created_at) AS at
		FROM enterprises e WHERE e.status='pending' AND COALESCE(e.updated_at, e.created_at) > ? ORDER BY at`},
	{"算力商品上架审核", "/admin/reviews", `SELECT CONCAT('商品 #', p.id, ' · ', COALESCE(NULLIF(p.gpu_model,''), p.product_type), ' · 供给方 #', p.supplier_id) AS label,
		COALESCE(p.updated_at, p.created_at) AS at FROM products p WHERE p.status='pending' AND COALESCE(p.updated_at, p.created_at) > ? ORDER BY at`},
	{"设备商品上架审核", "/admin/reviews", `SELECT CONCAT('设备 #', p.id, ' · ', p.title) AS label, COALESCE(p.updated_at, p.created_at) AS at
		FROM equipment_products p WHERE p.status='pending' AND COALESCE(p.updated_at, p.created_at) > ? ORDER BY at`},
	{"买家退款申请", "/admin/finance", `SELECT CONCAT('订单 ', o.order_no, ' · 买家 #', o.buyer_id) AS label, COALESCE(o.updated_at, o.created_at) AS at
		FROM orders o WHERE o.status='refunding' AND COALESCE(o.updated_at, o.created_at) > ? ORDER BY at`},
	{"开票申请", "/admin/finance", `SELECT CONCAT(i.company_name, '(买家 #', i.buyer_id, ')') AS label, i.created_at AS at
		FROM invoices i WHERE i.status='pending' AND i.created_at > ? ORDER BY i.created_at`},
	{"工单", "/admin/tickets", `SELECT CONCAT(t.title, '(买家 #', t.buyer_id, ')') AS label, t.created_at AS at
		FROM tickets t WHERE t.status='pending' AND t.created_at > ? ORDER BY t.created_at`},
	{"销售线索", "/admin/crm", `SELECT CONCAT(COALESCE(NULLIF(l.company_name,''), '未填公司'), ' · ', l.contact_name) AS label, l.created_at AS at
		FROM leads l WHERE l.status='new' AND l.created_at > ? ORDER BY l.created_at`},
}

type item struct {
	Label string    `db:"label"`
	At    time.Time `db:"at"`
}

// Run 一轮检查。返回本轮提醒的条数; 无新增不发信。
func (w *Watcher) Run(db *sqlx.DB) (int, error) {
	if w == nil {
		return 0, nil
	}
	var now time.Time
	if err := db.Get(&now, "SELECT NOW()"); err != nil {
		return 0, err
	}
	since := time.Unix(0, 0)
	var raw string
	switch err := db.Get(&raw, "SELECT config_value FROM system_config WHERE config_key=?", cursorKey); {
	case err == nil:
		if t, perr := time.ParseInLocation("2006-01-02 15:04:05", raw, now.Location()); perr == nil {
			since = t
		}
	case !errors.Is(err, sql.ErrNoRows):
		return 0, err
	}
	var body strings.Builder
	total := 0
	for _, c := range categories {
		var items []item
		if err := db.Select(&items, c.query+" LIMIT 50", since); err != nil {
			return 0, fmt.Errorf("%s: %w", c.title, err)
		}
		if len(items) == 0 {
			continue
		}
		total += len(items)
		fmt.Fprintf(&body, "【%s】%d 项 — %s%s\n", c.title, len(items), w.site, c.page)
		for _, it := range items {
			fmt.Fprintf(&body, "  · %s  %s\n", it.At.Format("01-02 15:04"), it.Label)
		}
		body.WriteString("\n")
	}
	if total > 0 {
		subject := fmt.Sprintf("[万象] %d 项新的待处理事项", total)
		text := "运营后台有新的待处理事项:\n\n" + body.String() + "请登录运营后台处理。本邮件由系统自动发送, 请勿回复。\n"
		if err := w.sender.Send(w.to, subject, text); err != nil {
			return 0, err
		}
	}
	_, err := db.Exec(`INSERT INTO system_config (config_key, config_value) VALUES (?, ?)
		ON DUPLICATE KEY UPDATE config_value=VALUES(config_value)`, cursorKey, now.Format("2006-01-02 15:04:05"))
	return total, err
}

// NewWithSender 用自定义发信实现构造(测试/替换通道)。
func NewWithSender(to []string, siteURL string, sender Sender) *Watcher {
	return &Watcher{to: to, site: strings.TrimRight(siteURL, "/"), sender: sender}
}
