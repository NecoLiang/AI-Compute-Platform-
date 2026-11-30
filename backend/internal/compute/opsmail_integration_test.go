package compute_test

import (
	"errors"
	"strings"
	"testing"

	"tokenfactory/internal/opsmail"
)

type recordingSender struct {
	fail  bool
	mails []string
}

func (r *recordingSender) Send(to []string, subject, body string) error {
	if r.fail {
		return errors.New("smtp down")
	}
	r.mails = append(r.mails, strings.Join(to, ",")+"\n"+subject+"\n"+body)
	return nil
}

// 待办邮件: 首轮汇总当前全部待办; 无新增不发; 发信失败不前移游标(下轮重发); 已处理的不再提醒。
func TestOpsMailDigestsNewPendingItemsOnce(t *testing.T) {
	db := setupTradeDB(t)
	seedTradeUsers(db)
	db.MustExec(`INSERT INTO supplier_qualifications (user_id,qual_type,cert_name,status) VALUES (102,'supplier_onboarding','某某科技入驻申请','pending')`)
	sender := &recordingSender{fail: true}
	w := opsmail.NewWithSender([]string{"ops@example.com"}, "https://omnisline.com/", sender)

	if _, err := w.Run(db); err == nil {
		t.Fatal("发信失败必须返回错误")
	}
	sender.fail = false
	n, err := w.Run(db)
	if err != nil || n != 1 || len(sender.mails) != 1 {
		t.Fatalf("失败后下一轮应重发: n=%d err=%v mails=%d", n, err, len(sender.mails))
	}
	mail := sender.mails[0]
	for _, want := range []string{"ops@example.com", "1 项新的待处理事项", "供给方入驻申请", "某某科技入驻申请", "https://omnisline.com/admin/reviews"} {
		if !strings.Contains(mail, want) {
			t.Fatalf("邮件缺少 %q:\n%s", want, mail)
		}
	}
	if strings.Contains(mail, "Test license") {
		t.Fatalf("已审核通过的资质不应出现:\n%s", mail)
	}
	if n, err := w.Run(db); err != nil || n != 0 || len(sender.mails) != 1 {
		t.Fatalf("无新增不应再发: n=%d err=%v mails=%d", n, err, len(sender.mails))
	}

	// 之后新提交的申请触发新一封, 只含新增的那一条。
	db.MustExec(`INSERT INTO supplier_qualifications (user_id,qual_type,cert_name,status,created_at) VALUES (103,'supplier_onboarding','另一家公司入驻申请','pending',NOW()+INTERVAL 5 SECOND)`)
	n, err = w.Run(db)
	last := sender.mails[len(sender.mails)-1]
	if err != nil || n != 1 || !strings.Contains(last, "另一家公司入驻申请") || strings.Contains(last, "某某科技入驻申请") {
		t.Fatalf("新申请应单独提醒: n=%d err=%v\n%s", n, err, last)
	}
}
