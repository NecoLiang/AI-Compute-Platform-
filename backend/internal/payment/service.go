package payment

import (
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"tokenfactory/internal/compute"
)

type Service struct {
	repo       *Repository
	db         *sqlx.DB
	yeepay     Gateway
	onRefunded func(orderNo string) error
	// onPaid 托管订单收款确认的同事务钩子(compute.OnOrderPaidTx → fleet 入队开通, docs/25 §25.5.1)。
	onPaid func(tx *sqlx.Tx, order *compute.Order) error
	// 续租收款校验/落账(SetRenewalHooks); nil 时回退 compute 包级函数。
	validateRenewal, applyRenewal RenewalPaymentFunc
	// partialRefunds 部分退款通道(EnablePartialRefunds, 仅 fleet.outage.yeepay_partial_refund_confirmed=true 时打开)。
	partialRefunds bool
}

// Gateway is the external payment boundary (易宝). Every result that moves
// order state must come from a signed response or a decrypted, verified notify.
type Gateway interface {
	Configured() bool
	PayChannels() []string
	CreatePayment(PaymentOrder) (*Checkout, error)
	QueryPayment(orderNo string) (*PaymentResult, error)
	Divide(DivideOrder) (*DivideResult, error)
	QueryDivide(orderNo, requestID string) (*DivideResult, error)
	Refund(RefundOrder) (*RefundResult, error)
	QueryRefund(orderNo, requestID string) (*RefundResult, error)
	UploadQualification(filename string, data []byte) (string, error)
	RegisterShareMerchant(ShareMerchantApplication) (*NetInResult, error)
	QueryNetIn(requestNo string) (*NetInResult, error)
	DecryptNotify(raw string) ([]byte, error)
}

func NewService(repo *Repository, db *sqlx.DB, gateway ...Gateway) *Service {
	var client Gateway = &YeepayClient{}
	if len(gateway) > 0 && gateway[0] != nil {
		client = gateway[0]
	}
	return &Service{repo: repo, db: db, yeepay: client}
}

// SetRefundHook 退款成功后回调订单域(释放余量、吊销凭证、通知买家)。
func (s *Service) SetRefundHook(fn func(orderNo string) error) { s.onRefunded = fn }

// SetPaidHook 收款确认后在同一事务内回调订单域。托管订单必须接入, 否则确认收款失败(重试由回调/补单驱动)。
func (s *Service) SetPaidHook(fn func(tx *sqlx.Tx, order *compute.Order) error) { s.onPaid = fn }

// RenewalPaymentFunc 续租收款校验/落账(order 为续租单, parent 为原订单)。
type RenewalPaymentFunc func(tx *sqlx.Tx, order, parent *compute.Order, r *compute.Renewal) error

// SetRenewalHooks 注入 compute.Service 的续租收款校验/落账(托管原订单经租约钩子, docs/25 §25.7.2)。
// 未注入时回退 compute 包级函数: 人工订单行为不变, 托管原订单返回 50000。
func (s *Service) SetRenewalHooks(validate, apply RenewalPaymentFunc) {
	s.validateRenewal, s.applyRenewal = validate, apply
}

func (s *Service) validateRenewalTx(tx *sqlx.Tx, order, parent *compute.Order, r *compute.Renewal) error {
	if s.validateRenewal != nil {
		return s.validateRenewal(tx, order, parent, r)
	}
	return compute.ValidateRenewalPaymentTx(tx, order, parent, r)
}

func (s *Service) applyRenewalTx(tx *sqlx.Tx, order, parent *compute.Order, r *compute.Renewal) error {
	if s.applyRenewal != nil {
		return s.applyRenewal(tx, order, parent, r)
	}
	return compute.ApplyRenewalPaymentTx(tx, order, parent, r)
}

type PayReq struct {
	OrderNo string `json:"order_no"`
	Channel string `json:"channel"` // wechat/alipay/bank
}

type PayResp struct {
	PayURL string `json:"pay_url"`
	TxID   string `json:"tx_id"`
}

// goodsName 易宝收银台展示的商品名。
func goodsName(gpuModel string, cards, machines int) string {
	name := strings.TrimSpace("算力租赁 " + gpuModel)
	switch {
	case cards > 0:
		return fmt.Sprintf("%s x%d卡", name, cards)
	case machines > 0:
		return fmt.Sprintf("%s x%d台", name, machines)
	}
	return name
}

// PayChannels 买家下单时可选的支付方式(与易宝已开通产品一致)。
func (s *Service) PayChannels() []string { return s.yeepay.PayChannels() }

// T-027: Create payment order
func (s *Service) Pay(buyerID int64, req PayReq) (*PayResp, error) {
	if err := compute.NewRepository(s.db).RequireTradingAccess(buyerID, "buyer"); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.OrderNo) == "" || limitPayTypes[req.Channel] == "" {
		return nil, fmt.Errorf("请选择有效订单和支付方式")
	}
	tx, err := s.db.Beginx()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	renewalOrder, parent, renewal, err := compute.NewRepository(s.db).LockOrderFamilyTx(tx, req.OrderNo)
	if err != nil {
		return nil, err
	}
	// 买断/算力中心商品没有卡数, 空心机房没有型号: 这些列可能为 NULL。
	var order struct {
		payableOrder
		GPUModel     string `db:"gpu_model"`
		CardCount    int    `db:"card_count"`
		MachineCount int    `db:"machine_count"`
	}
	if err := tx.Get(&order, `SELECT o.buyer_id,o.total_amount,o.status,o.payment_expires_at,
		COALESCE(p.gpu_model,'') AS gpu_model,COALESCE(p.card_count,0) AS card_count,COALESCE(p.machine_count,0) AS machine_count
		FROM orders o JOIN products p ON p.id=o.product_id WHERE o.order_no=? FOR UPDATE`, req.OrderNo); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("order not found")
		}
		return nil, err
	}
	if order.BuyerID != buyerID {
		return nil, fmt.Errorf("无权支付其他买家的订单")
	}
	if order.Status != "pending_payment" || order.ExpiresAt == nil || !order.ExpiresAt.After(time.Now()) {
		return nil, ErrPaymentConflict
	}
	if order.Amount <= 0 {
		return nil, fmt.Errorf("订单金额无效")
	}
	if s.yeepay.Configured() && !slices.Contains(s.yeepay.PayChannels(), req.Channel) {
		return nil, fmt.Errorf("该支付方式暂未开通, 请选择其他支付方式")
	}
	if err := s.validateRenewalTx(tx, renewalOrder, parent, renewal); err != nil {
		return nil, err
	}
	var paid int
	if err := tx.Get(&paid, "SELECT COUNT(*) FROM payments WHERE order_no=? AND status IN ('paid','refunded')", req.OrderNo); err != nil {
		return nil, err
	}
	if paid > 0 {
		return nil, ErrPaymentConflict
	}
	var existing Payment
	err = tx.Get(&existing, "SELECT * FROM payments WHERE order_no=? AND status='pending' ORDER BY id DESC LIMIT 1", req.OrderNo)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if err == nil && existing.PayURL != nil && *existing.PayURL != "" {
		if existing.Amount != order.Amount {
			return nil, ErrPaymentConflict
		}
		if existing.Channel != req.Channel {
			return nil, fmt.Errorf("该订单已创建支付，请使用原支付方式继续")
		}
		return &PayResp{PayURL: *existing.PayURL, TxID: existing.YeepayTxID}, nil
	}
	checkout, err := s.yeepay.CreatePayment(PaymentOrder{
		OrderNo: req.OrderNo, Amount: order.Amount, Channel: req.Channel, ExpiresAt: *order.ExpiresAt,
		GoodsName: goodsName(order.GPUModel, order.CardCount, order.MachineCount),
	})
	if err != nil {
		return nil, err
	}
	cashier, urlErr := url.Parse(checkout.PayURL)
	if urlErr != nil || cashier.Scheme != "https" || cashier.Host == "" || cashier.User != nil || checkout.UniqueOrderNo == "" {
		return nil, fmt.Errorf("payment provider returned an invalid checkout")
	}
	payURL, txID := checkout.PayURL, checkout.UniqueOrderNo
	if existing.ID != 0 {
		if existing.YeepayTxID != txID || existing.Amount != order.Amount || existing.Channel != req.Channel {
			return nil, ErrPaymentConflict
		}
		if _, err := tx.Exec("UPDATE payments SET pay_url=? WHERE id=?", payURL, existing.ID); err != nil {
			return nil, err
		}
	} else if _, err := tx.Exec(`INSERT INTO payments (order_no,amount,channel,yeepay_tx_id,pay_url,status) VALUES (?,?,?,?,?,'pending')`, req.OrderNo, order.Amount, req.Channel, txID, payURL); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &PayResp{PayURL: payURL, TxID: txID}, nil
}

type payableOrder struct {
	BuyerID   int64      `db:"buyer_id"`
	Amount    int64      `db:"total_amount"`
	Status    string     `db:"status"`
	ExpiresAt *time.Time `db:"payment_expires_at"`
}

var (
	ErrPaymentConflict   = errors.New("订单已支付、已关闭或超过支付期限，请刷新订单")
	ErrRefundNotAllowed  = errors.New("该订单当前不可退款")
	ErrUnknownNotify     = errors.New("未知的易宝通知类型")
	errPaymentNotFound   = errors.New("易宝通知对应的支付记录不存在")
	errPaymentNotPaidYet = errors.New("支付尚未确认, 等待支付通知")
)

// ===== 易宝异步通知 =====
//
// 🔴 安全铁律: 通知接口无鉴权(易宝服务器直连调用), 解密验签是唯一信任来源, 必须先于任何
// 业务处理执行。未接入易宝时没有密钥可用, 一律拒绝 —— 否则任何人知道 order_no 就能把订单
// 刷成已支付并触发分账。
//
// 返回 nil 表示已处理(含幂等重放), handler 回 SUCCESS; 返回错误时易宝会按策略重试。

const (
	NotifyPay    = "pay"
	NotifyClear  = "clear"
	NotifyRefund = "refund"
	NotifyNetIn  = "netin"
)

func (s *Service) HandleNotify(kind, raw string) error {
	content, err := s.yeepay.DecryptNotify(raw)
	if err != nil {
		return err
	}
	switch kind {
	case NotifyPay:
		result, err := parsePayNotify(content)
		if err != nil {
			return err
		}
		return s.confirmPayment(result)
	case NotifyClear:
		result, err := parseClearNotify(content)
		if err != nil {
			return err
		}
		return s.markCleared(result)
	case NotifyRefund:
		result, err := parseRefundNotify(content)
		if err != nil {
			return err
		}
		partial, err := s.isPartialRefundRequest(result.RequestID)
		if err != nil {
			return err
		}
		if partial {
			return s.applyPartialRefundResult(result)
		}
		return s.applyRefundResult(result)
	case NotifyNetIn:
		result, err := parseNetInNotify(content)
		if err != nil {
			return err
		}
		return s.applyNetIn(result)
	}
	return ErrUnknownNotify
}

// confirmPayment 确认一笔易宝支付成功。钱已经进了易宝账户, 因此即使订单已关闭/续租已失效,
// 也必须把这笔支付记为已收款并排队原路退回, 绝不能拒收后不了了之。
func (s *Service) confirmPayment(r *PaymentResult) error {
	if r.Status != "SUCCESS" {
		// 未支付/超时/关闭: 订单状态由本地支付期限驱动, 这里只确认收到。
		return nil
	}
	if r.OrderNo == "" || r.UniqueOrderNo == "" || r.Amount <= 0 {
		return fmt.Errorf("易宝支付结果缺少订单号或金额")
	}
	tx, err := s.db.Beginx()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	renewalOrder, parent, renewal, err := compute.NewRepository(s.db).LockOrderFamilyTx(tx, r.OrderNo)
	if err != nil {
		return err
	}
	if renewalOrder == nil {
		return fmt.Errorf("order not found")
	}
	var order struct {
		payableOrder
		SupplierID int64 `db:"supplier_id"`
		Fee        int64 `db:"platform_fee"`
	}
	if err := tx.Get(&order, `SELECT o.buyer_id,o.total_amount,o.platform_fee,o.status,o.payment_expires_at,p.supplier_id
		FROM orders o JOIN products p ON p.id=o.product_id WHERE o.order_no=? FOR UPDATE`, r.OrderNo); err != nil {
		return err
	}
	var record Payment
	if err := tx.Get(&record, "SELECT * FROM payments WHERE yeepay_tx_id=? FOR UPDATE", r.UniqueOrderNo); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return errPaymentNotFound
		}
		return err
	}
	if record.OrderNo != r.OrderNo || record.Amount != r.Amount || order.Amount != r.Amount {
		return fmt.Errorf("易宝支付结果与本地订单/支付金额不一致: order=%s", r.OrderNo)
	}
	if record.Status == "paid" || record.Status == "refunded" {
		return tx.Commit()
	}
	paidAt := time.Now()
	if r.PaidAt != nil {
		paidAt = *r.PaidAt
	}
	payable := order.Status == "pending_payment"
	if payable {
		switch err := s.validateRenewalTx(tx, renewalOrder, parent, renewal); {
		case errors.Is(err, compute.ErrRenewalConflict):
			payable = false
		case err != nil:
			return err
		}
	}
	if !payable {
		if _, err := tx.Exec(`UPDATE payments SET status='paid',paid_at=?,refund_status='pending',refund_reason=? WHERE id=?`,
			paidAt, "订单已关闭或已失效, 款项原路退回", record.ID); err != nil {
			return err
		}
		slog.Warn("收到已关闭订单的支付, 已排队原路退款", "order_no", r.OrderNo, "order_status", order.Status)
		return tx.Commit()
	}
	if order.Fee < 0 || order.Fee > order.Amount {
		return fmt.Errorf("invalid stored platform fee")
	}
	if _, err := tx.Exec("UPDATE payments SET status='paid',paid_at=? WHERE id=?", paidAt, record.ID); err != nil {
		return err
	}
	if _, err := tx.Exec("UPDATE orders SET status='paid' WHERE order_no=?", r.OrderNo); err != nil {
		return err
	}
	if err := s.applyRenewalTx(tx, renewalOrder, parent, renewal); err != nil {
		return err
	}
	if renewal == nil && renewalOrder.FulfillmentMode == compute.FulfillmentManaged {
		if s.onPaid == nil {
			return fmt.Errorf("托管订单 %s 收款钩子未接入(fleet 未启用), 无法确认收款", r.OrderNo)
		}
		renewalOrder.Status = "paid"
		if err := s.onPaid(tx, renewalOrder); err != nil {
			return err
		}
	}
	// 应结记录在收款时按下单时锁定的佣金生成; 实际分账在清算入账且交付确认后发起。
	for _, item := range []struct {
		payee  string
		id     int64
		amount int64
	}{{"platform", 0, order.Fee}, {"supplier", order.SupplierID, order.Amount - order.Fee}} {
		if _, err := tx.Exec(`INSERT INTO settlements (settlement_id,order_no,payee_type,payee_id,amount,status)
			VALUES (?,?,?,?,?,'pending')`, "SET-"+r.OrderNo+"-"+item.payee, r.OrderNo, item.payee, item.id, item.amount); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// markCleared 记录清算入账(之后才能分账/从待分账账户退款), 并尝试分账。
func (s *Service) markCleared(r *PaymentResult) error {
	if r.UniqueOrderNo == "" || !r.Cleared {
		return nil
	}
	at := time.Now()
	if r.ClearedAt != nil {
		at = *r.ClearedAt
	}
	res, err := s.db.Exec(`UPDATE payments SET cleared_at=COALESCE(cleared_at,?) WHERE yeepay_tx_id=? AND status IN ('paid','refunded')`, at, r.UniqueOrderNo)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		var status string
		err := s.db.Get(&status, "SELECT status FROM payments WHERE yeepay_tx_id=?", r.UniqueOrderNo)
		if errors.Is(err, sql.ErrNoRows) {
			return errPaymentNotFound
		}
		if err != nil {
			return err
		}
		if status == "pending" {
			return errPaymentNotPaidYet
		}
	}
	var orderNo string
	if err := s.db.Get(&orderNo, "SELECT order_no FROM payments WHERE yeepay_tx_id=?", r.UniqueOrderNo); err != nil {
		return err
	}
	if err := s.trySplit(orderNo); err != nil {
		slog.Error("清算后分账失败, 定时任务会重试", "order_no", orderNo, "error", err)
	}
	return nil
}

// ===== 分账 =====

// splitEligibleSQL 分账时机: 清算入账 + 买家已确认交付(订单 active/completed)。
// 交付前资金留在易宝待分账账户, 交付前退款直接从待分账账户原路退回, 无需向供给方追款。
// 续租订单还要求其租约母单已在使用中(重新开通的续租需等新的交付确认)。
func splitEligible(orderStatus string, parentStatus *string) bool {
	if orderStatus != "active" && orderStatus != "completed" {
		return false
	}
	return parentStatus == nil || *parentStatus == "active" || *parentStatus == "completed"
}

func isManagedFamily(order, parent *compute.Order) bool {
	root := order
	if parent != nil {
		root = parent
	}
	return root.FulfillmentMode == compute.FulfillmentManaged
}

// splitRowsOpen 两行应结都还未发起分账(pending/failed)。
func splitRowsOpen(rows []Settlement) bool {
	for _, r := range rows {
		if r.Status != "pending" && r.Status != "failed" {
			return false
		}
	}
	return true
}

func managedSettleBlocked(order, parent *compute.Order) bool {
	root := order
	if parent != nil {
		root = parent
	}
	return root.FulfillmentMode == compute.FulfillmentManaged && root.SettleReadyAt == nil
}

// trySplit 对一笔已清算、未退款、交付已确认的订单发起分账: 供给方应得部分分到其易宝商编,
// 剩余部分(平台服务费)随分账解冻到平台收款商编。请求号先落库再请求易宝, 结果不明时按请求号查询。
func (s *Service) trySplit(orderNo string) error {
	tx, err := s.db.Beginx()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	order, parent, _, err := compute.NewRepository(s.db).LockOrderFamilyTx(tx, orderNo)
	if err != nil || order == nil {
		return err
	}
	var parentStatus *string
	if parent != nil {
		parentStatus = &parent.Status
	}
	if !splitEligible(order.Status, parentStatus) {
		return nil
	}
	// 托管订单: 激活(active)不代表可分账, 须等租期末结算(settle_ready_at, T-106)。续租看母单。
	if managedSettleBlocked(order, parent) {
		return nil
	}
	var pay Payment
	if err := tx.Get(&pay, "SELECT * FROM payments WHERE order_no=? AND status='paid' ORDER BY id DESC LIMIT 1 FOR UPDATE", orderNo); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	if pay.ClearedAt == nil || pay.RefundStatus != nil {
		return nil
	}
	var rows []Settlement
	if err := tx.Select(&rows, "SELECT * FROM settlements WHERE order_no=? FOR UPDATE", orderNo); err != nil {
		return err
	}
	managed := isManagedFamily(order, parent)
	if managed {
		// 托管订单: 按已成功的部分退款重算两行应结(T-106); 有未终结的部分退款时本轮不分账。
		if !splitRowsOpen(rows) {
			return nil
		}
		ok, err := adjustManagedSplitTx(tx, &pay, rows)
		if err != nil || !ok {
			return err
		}
	}
	var supplier *Settlement
	var total int64
	for i := range rows {
		total += rows[i].Amount
		if rows[i].PayeeType == "supplier" {
			supplier = &rows[i]
		}
	}
	if supplier == nil || len(rows) != 2 || (!managed && total != pay.Amount) {
		return fmt.Errorf("订单 %s 应结记录与支付金额不一致", orderNo)
	}
	if supplier.Status != "pending" && supplier.Status != "failed" {
		return nil
	}
	if managed && total == 0 {
		// 实付已通过部分退款全部退回买家: 无可分资金, 两行应结关闭。
		if _, err := tx.Exec(`UPDATE settlements SET status='cancelled', fail_reason='实付已全部部分退款'
			WHERE order_no=? AND status IN ('pending','failed')`, orderNo); err != nil {
			return err
		}
		return tx.Commit()
	}
	if supplier.Amount <= 0 {
		return fmt.Errorf("订单 %s 供给方应结金额无效", orderNo)
	}
	ledgerNo, err := completedMerchantNo(tx, supplier.PayeeID)
	if err != nil {
		return err
	}
	if ledgerNo == "" {
		// 供给方尚未开通易宝商编: 资金安全地留在待分账账户, 开通后定时任务自动补分。
		return nil
	}
	requestID := newRequestID("D", orderNo)
	if _, err := tx.Exec(`UPDATE settlements SET status='processing',divide_request_id=?,ledger_no=?,fail_reason='' WHERE order_no=?`,
		requestID, ledgerNo, orderNo); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	result, err := s.yeepay.Divide(DivideOrder{OrderNo: orderNo, RequestID: requestID, Items: []DivideItem{
		{LedgerNo: ledgerNo, Amount: supplier.Amount, Desc: "算力订单 " + orderNo + " 供给方结算"},
	}})
	if err != nil {
		if rejected(err) {
			return s.applyDivideResult(orderNo, requestID, &DivideResult{Status: "FAIL"}, err.Error())
		}
		return err // 结果不明: 保持 processing, 定时任务按请求号查询
	}
	return s.applyDivideResult(orderNo, requestID, result, "")
}

func (s *Service) applyDivideResult(orderNo, requestID string, r *DivideResult, reason string) error {
	switch r.Status {
	case "SUCCESS":
		var detailNo *string
		for _, d := range r.Details {
			if d.DetailNo != "" {
				no := d.DetailNo
				detailNo = &no
			}
		}
		_, err := s.db.Exec(`UPDATE settlements SET status='success',divide_detail_no=CASE WHEN payee_type='supplier' THEN ? ELSE divide_detail_no END
			WHERE order_no=? AND divide_request_id=? AND status='processing'`, detailNo, orderNo, requestID)
		return err
	case "FAIL":
		if reason == "" {
			reason = "易宝分账失败"
		}
		_, err := s.db.Exec(`UPDATE settlements SET status='failed',fail_reason=? WHERE order_no=? AND divide_request_id=? AND status='processing'`,
			truncateRunes(reason, 250), orderNo, requestID)
		return err
	}
	return nil
}

// ===== 退款 =====

// ExecuteRefund 运营审批退款: 买家申请退款(refunding)或已关闭(cancelled)且已收款的订单,
// 经易宝原路退回买家。已分账的订单同时从供给方商编归还其分得部分。
func (s *Service) ExecuteRefund(operatorID int64, orderNo, reason string) (string, error) {
	if operatorID <= 0 {
		return "", fmt.Errorf("无权操作退款")
	}
	if !s.yeepay.Configured() {
		return "", ErrYeepayNotConfigured
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "运营审核通过退款"
	}
	tx, err := s.db.Beginx()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	order, _, _, err := compute.NewRepository(s.db).LockOrderFamilyTx(tx, orderNo)
	if err != nil {
		return "", err
	}
	if order == nil {
		return "", fmt.Errorf("order not found")
	}
	if order.Status != "refunding" && order.Status != "cancelled" {
		return "", ErrRefundNotAllowed
	}
	var pay Payment
	if err := tx.Get(&pay, "SELECT * FROM payments WHERE order_no=? AND status='paid' ORDER BY id DESC LIMIT 1 FOR UPDATE", orderNo); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", ErrRefundNotAllowed
		}
		return "", err
	}
	if pay.RefundStatus != nil && *pay.RefundStatus != "pending" && *pay.RefundStatus != "failed" {
		return "", fmt.Errorf("退款已在处理中")
	}
	if _, err := tx.Exec("UPDATE payments SET refund_status='pending',refund_reason=? WHERE id=?", truncateRunes(reason, 250), pay.ID); err != nil {
		return "", err
	}
	if _, err := tx.Exec(`INSERT INTO audit_logs (operator_id,action,target_type,target_id,before_value,after_value,ip)
		VALUES (?,'execute_refund','order',?,?,?,'')`, operatorID, order.ID, order.Status, "refund_pending"); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	if pay.ClearedAt == nil {
		return "pending", nil // 清算入账后由定时任务自动提交
	}
	return s.submitRefund(orderNo)
}

// submitRefund 提交一笔 pending 退款。分账处理中时等待分账终态, 避免退款与分账交叉。
func (s *Service) submitRefund(orderNo string) (string, error) {
	tx, err := s.db.Beginx()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if _, _, _, err := compute.NewRepository(s.db).LockOrderFamilyTx(tx, orderNo); err != nil {
		return "", err
	}
	var pay Payment
	if err := tx.Get(&pay, "SELECT * FROM payments WHERE order_no=? AND status='paid' AND refund_status='pending' ORDER BY id DESC LIMIT 1 FOR UPDATE", orderNo); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return "", err
	}
	var rows []Settlement
	if err := tx.Select(&rows, "SELECT * FROM settlements WHERE order_no=? FOR UPDATE", orderNo); err != nil {
		return "", err
	}
	var back []DivideBackItem
	for _, row := range rows {
		if row.Status == "processing" {
			return "pending", nil
		}
		if row.PayeeType == "supplier" && row.Status == "success" {
			if row.LedgerNo == nil || row.DivideDetailNo == nil {
				return "", fmt.Errorf("订单 %s 已分账但缺少分账明细, 需人工处理", orderNo)
			}
			back = append(back, DivideBackItem{LedgerNo: *row.LedgerNo, DivideDetailNo: *row.DivideDetailNo, Amount: row.Amount})
		}
	}
	// 托管订单的部分退款(停机补偿/违约, T-106): 处理中时等终态; 已成功的从全额退款中扣除, 只退剩余。
	refunded, err := partialRefundProcessingTx(tx, pay.ID)
	if err != nil {
		return "", err
	}
	if refunded < 0 {
		return "pending", nil
	}
	amount := pay.Amount - refunded
	if amount <= 0 {
		return "", fmt.Errorf("订单 %s 已通过部分退款退完实付, 需人工处理", orderNo)
	}
	requestID := newRequestID("R", orderNo)
	if _, err := tx.Exec("UPDATE payments SET refund_status='processing',refund_request_id=? WHERE id=?", requestID, pay.ID); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	result, err := s.yeepay.Refund(RefundOrder{OrderNo: orderNo, RequestID: requestID, Amount: amount, Reason: pay.RefundReason, DivideBack: back})
	if err != nil {
		if rejected(err) {
			return "failed", s.applyRefundResult(&RefundResult{OrderNo: orderNo, RequestID: requestID, Status: "FAILED", FailReason: err.Error()})
		}
		return "processing", err
	}
	result.OrderNo, result.RequestID = orderNo, requestID
	if err := s.applyRefundResult(result); err != nil {
		return "", err
	}
	return strings.ToLower(result.Status), nil
}

// applyRefundResult 落地退款终态(同步结果/查询/异步通知共用, 幂等)。
func (s *Service) applyRefundResult(r *RefundResult) error {
	if r.RequestID == "" {
		return fmt.Errorf("退款结果缺少请求号")
	}
	switch r.Status {
	case "SUCCESS":
	case "FAILED", "CANCEL":
		reason := r.FailReason
		if reason == "" {
			reason = "易宝退款失败(" + r.Status + ")"
		}
		_, err := s.db.Exec("UPDATE payments SET refund_status='failed',refund_reason=? WHERE refund_request_id=? AND refund_status='processing'",
			truncateRunes(reason, 250), r.RequestID)
		return err
	default:
		return nil // PROCESSING / SUSPEND: 等待终态
	}
	tx, err := s.db.Beginx()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var orderNo string
	if err := tx.Get(&orderNo, "SELECT order_no FROM payments WHERE refund_request_id=?", r.RequestID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return errPaymentNotFound
		}
		return err
	}
	if _, _, _, err := compute.NewRepository(s.db).LockOrderFamilyTx(tx, orderNo); err != nil {
		return err
	}
	var pay Payment
	if err := tx.Get(&pay, "SELECT * FROM payments WHERE refund_request_id=? FOR UPDATE", r.RequestID); err != nil {
		return err
	}
	if pay.Status == "refunded" {
		return tx.Commit()
	}
	refunded, _, err := partialRefundTotals(tx, pay.ID)
	if err != nil {
		return err
	}
	if r.Amount > 0 && r.Amount != pay.Amount-refunded {
		return fmt.Errorf("易宝退款金额与支付金额(扣除已成功部分退款)不一致: order=%s", orderNo)
	}
	// 尚未提交的部分退款由全额退款覆盖, 不再提交(处理中的部分退款在 submitRefund 已等待终态)。
	if _, err := tx.Exec(`UPDATE payment_refunds SET status='failed', last_error='订单已全额退款, 本笔不再提交'
		WHERE payment_id=? AND status IN ('pending','failed')`, pay.ID); err != nil {
		return err
	}
	if _, err := tx.Exec("UPDATE payments SET status='refunded',refund_status='success',refunded_at=NOW() WHERE id=?", pay.ID); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE settlements SET status=CASE WHEN status='success' THEN 'reversed' ELSE 'cancelled' END WHERE order_no=?`, orderNo); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if s.onRefunded != nil {
		if err := s.onRefunded(orderNo); err != nil {
			slog.Error("退款已完成但订单状态流转失败", "order_no", orderNo, "error", err)
		}
	}
	return nil
}

// ===== 主动查询与定时任务 =====

// RunJobs 支付状态兜底同步(漏通知/通知延迟)、分账与退款推进。须在关闭超时订单之前执行,
// 以免最后一刻付款成功的订单因通知延迟被误关。
func (s *Service) RunJobs() error {
	if !s.yeepay.Configured() {
		return nil
	}
	var firstErr error
	keep := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	keep(s.syncPendingPayments())
	keep(s.syncClearing())
	keep(s.queueCancelledPaidRefunds())
	keep(s.syncDivides())
	keep(s.runPartialRefunds())
	keep(s.runSplits())
	keep(s.runRefunds())
	return firstErr
}

func (s *Service) syncPayment(orderNo string) error {
	result, err := s.yeepay.QueryPayment(orderNo)
	if err != nil {
		return err
	}
	if result.OrderNo == "" {
		result.OrderNo = orderNo
	}
	if err := s.confirmPayment(result); err != nil {
		return err
	}
	if result.Status == "SUCCESS" && result.Cleared {
		return s.markCleared(result)
	}
	return nil
}

func (s *Service) syncPendingPayments() error {
	var nos []string
	if err := s.db.Select(&nos, `SELECT DISTINCT order_no FROM payments WHERE status='pending' AND created_at > NOW() - INTERVAL 2 DAY LIMIT 200`); err != nil {
		return err
	}
	return eachOrder(nos, s.syncPayment)
}

func (s *Service) syncClearing() error {
	var nos []string
	if err := s.db.Select(&nos, `SELECT DISTINCT order_no FROM payments WHERE status IN ('paid','refunded') AND cleared_at IS NULL
		AND paid_at > NOW() - INTERVAL 30 DAY LIMIT 200`); err != nil {
		return err
	}
	return eachOrder(nos, s.syncPayment)
}

// queueCancelledPaidRefunds 已收款但被运营关闭的订单: 关单即运营决定, 自动排队原路退款。
// queueCancelledPaidRefunds 租期从未开始就被关闭的已付订单自动原路退款。
// 租期已开始(供给方已交付)后关闭的订单不自动退: 是否全额退回、追回供给方分账
// 属于运营判断, 进入退款待办由运营执行(见 ListRefunds / ExecuteRefund)。
func (s *Service) queueCancelledPaidRefunds() error {
	_, err := s.db.Exec(`UPDATE payments p JOIN orders o ON o.order_no=p.order_no
		SET p.refund_status='pending',p.refund_reason='订单已关闭, 款项原路退回'
		WHERE p.status='paid' AND p.refund_status IS NULL AND o.status='cancelled' AND o.lease_start_at IS NULL
		AND NOT EXISTS (SELECT 1 FROM settlements st WHERE st.order_no=p.order_no AND st.status IN ('processing','success'))`)
	return err
}

func (s *Service) syncDivides() error {
	var rows []struct {
		OrderNo   string `db:"order_no"`
		RequestID string `db:"divide_request_id"`
	}
	if err := s.db.Select(&rows, `SELECT order_no,divide_request_id FROM settlements
		WHERE payee_type='supplier' AND status='processing' AND divide_request_id IS NOT NULL LIMIT 200`); err != nil {
		return err
	}
	var firstErr error
	for _, row := range rows {
		result, err := s.yeepay.QueryDivide(row.OrderNo, row.RequestID)
		if err != nil {
			if bizCode(err) != "" {
				err = s.applyDivideResult(row.OrderNo, row.RequestID, &DivideResult{Status: "FAIL"}, err.Error())
			}
		} else {
			err = s.applyDivideResult(row.OrderNo, row.RequestID, result, "")
		}
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (s *Service) runSplits() error {
	var nos []string
	if err := s.db.Select(&nos, `SELECT s.order_no FROM settlements s
		JOIN payments p ON p.order_no=s.order_no AND p.status='paid'
		WHERE s.payee_type='supplier' AND p.cleared_at IS NOT NULL AND p.refund_status IS NULL
		AND (s.status='pending' OR (s.status='failed' AND s.updated_at < NOW() - INTERVAL 1 HOUR))
		GROUP BY s.order_no ORDER BY MIN(s.updated_at) LIMIT 500`); err != nil {
		return err
	}
	return eachOrder(nos, s.trySplit)
}

func (s *Service) runRefunds() error {
	var pending []string
	if err := s.db.Select(&pending, `SELECT order_no FROM payments WHERE status='paid' AND refund_status='pending' AND cleared_at IS NOT NULL LIMIT 100`); err != nil {
		return err
	}
	firstErr := eachOrder(pending, func(no string) error { _, err := s.submitRefund(no); return err })
	var processing []struct {
		OrderNo   string `db:"order_no"`
		RequestID string `db:"refund_request_id"`
	}
	if err := s.db.Select(&processing, `SELECT order_no,refund_request_id FROM payments WHERE refund_status='processing' AND refund_request_id IS NOT NULL LIMIT 100`); err != nil {
		return err
	}
	for _, row := range processing {
		result, err := s.yeepay.QueryRefund(row.OrderNo, row.RequestID)
		if err != nil {
			if bizCode(err) != "" {
				err = s.applyRefundResult(&RefundResult{OrderNo: row.OrderNo, RequestID: row.RequestID, Status: "FAILED", FailReason: err.Error()})
			}
		} else {
			result.OrderNo, result.RequestID = row.OrderNo, row.RequestID
			err = s.applyRefundResult(result)
		}
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// eachOrder 单笔失败不中断整批, 否则一笔坏数据会卡住后面所有订单。
func eachOrder(nos []string, fn func(string) error) error {
	var firstErr error
	for _, no := range nos {
		if err := fn(no); err != nil {
			slog.Warn("易宝同步单笔失败", "order_no", no, "error", err)
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

func newRequestID(prefix, orderNo string) string {
	return prefix + orderNo + "-" + strconv.FormatInt(time.Now().UnixNano(), 36)
}

// T-032: Daily reconciliation —— 逐笔向易宝核对当日已收款支付的状态与金额。
func (s *Service) Reconcile(date string) (*ReconcileResult, error) {
	if !s.yeepay.Configured() {
		return nil, ErrYeepayNotConfigured
	}
	if date == "" {
		date = time.Now().In(shanghai).Format("2006-01-02")
	}
	if _, err := time.Parse("2006-01-02", date); err != nil {
		return nil, fmt.Errorf("日期格式应为 YYYY-MM-DD")
	}
	var list []Payment
	if err := s.db.Select(&list, "SELECT * FROM payments WHERE status IN ('paid','refunded') AND DATE(paid_at)=? ORDER BY id", date); err != nil {
		return nil, err
	}
	result := &ReconcileResult{Date: date, Mismatches: make([]string, 0)}
	for _, p := range list {
		result.Checked++
		result.PlatformTotal += p.Amount
		remote, err := s.yeepay.QueryPayment(p.OrderNo)
		if err != nil {
			result.Mismatches = append(result.Mismatches, p.OrderNo+": 易宝查询失败 "+err.Error())
			continue
		}
		if remote.Status != "SUCCESS" || remote.UniqueOrderNo != p.YeepayTxID {
			result.Mismatches = append(result.Mismatches, fmt.Sprintf("%s: 易宝状态 %s 流水 %s", p.OrderNo, remote.Status, remote.UniqueOrderNo))
			continue
		}
		result.YeepayTotal += remote.Amount
		if remote.Amount != p.Amount {
			result.Mismatches = append(result.Mismatches, fmt.Sprintf("%s: 金额不一致 平台 %d 分 / 易宝 %d 分", p.OrderNo, p.Amount, remote.Amount))
		}
	}
	result.Diff = result.PlatformTotal - result.YeepayTotal
	return result, nil
}

// ===== 供给方易宝商编(入网) =====

type OnboardStatus struct {
	Status            string  `json:"status"` // not_started / pending / rejected / completed
	ApplicationStatus string  `json:"application_status"`
	MerchantNo        *string `json:"merchant_no"`
	AuditOpinion      string  `json:"audit_opinion"`
	// SignURL 易宝要求电子签约时的签约链接(仅 AGREEMENT_SIGNING 阶段下发)。
	SignURL string `json:"sign_url,omitempty"`
	// Prefill 平台已审核的企业资料, 供进件表单预填(仅未开通时下发)。
	Prefill *OnboardPrefill `json:"prefill,omitempty"`
}

type OnboardPrefill struct {
	SignName  string `db:"sign_name" json:"sign_name"`
	LicenceNo string `db:"licence_no" json:"licence_no"`
	LegalName string `db:"legal_name" json:"legal_name"`
}

func onboardView(m *Merchant) *OnboardStatus {
	if m == nil {
		return &OnboardStatus{Status: "not_started"}
	}
	view := &OnboardStatus{Status: "pending", ApplicationStatus: m.ApplicationStatus, MerchantNo: m.MerchantNo, AuditOpinion: m.AuditOpinion}
	if m.ApplicationStatus == "AGREEMENT_SIGNING" && m.NetInURL != nil {
		view.SignURL = *m.NetInURL
	}
	switch m.ApplicationStatus {
	case "COMPLETED":
		view.Status = "completed"
	case "REVIEW_BACK":
		view.Status = "rejected"
	case "INIT":
		// 已生成请求号但进件尚未被易宝受理(提交失败或未提交)。
		view.Status = "not_started"
	}
	return view
}

// OnboardApplication 供给方在平台填写的进件资料(企业 → 易宝分账接收方)。*_url 来自 UploadOnboardFile。
type OnboardApplication struct {
	SignName              string `json:"sign_name"`
	ShortName             string `json:"short_name"`
	LicenceNo             string `json:"licence_no"`
	LicenceURL            string `json:"licence_url"`
	OpenAccountLicenceURL string `json:"open_account_licence_url"`
	LegalName             string `json:"legal_name"`
	LegalLicenceNo        string `json:"legal_licence_no"`
	LegalFrontURL         string `json:"legal_front_url"`
	LegalBackURL          string `json:"legal_back_url"`
	ContactName           string `json:"contact_name"`
	ContactMobile         string `json:"contact_mobile"`
	ContactEmail          string `json:"contact_email"`
	Province              string `json:"province"`
	City                  string `json:"city"`
	District              string `json:"district"`
	Address               string `json:"address"`
	BankCardNo            string `json:"bank_card_no"`
	CnapsCode             string `json:"cnaps_code"`
	ShareCertificateURL   string `json:"share_certificate_url"`
}

var (
	onboardUSCC    = regexp.MustCompile(`^[0-9A-Z]{18}$`)
	onboardIDCard  = regexp.MustCompile(`^[0-9]{17}[0-9X]$`)
	onboardMobile  = regexp.MustCompile(`^1[0-9]{10}$`)
	onboardEmail   = regexp.MustCompile(`^[^@\s]+@[^@\s]+\.[^@\s]+$`)
	onboardRegion  = regexp.MustCompile(`^[0-9]{2,12}$`)
	onboardAccount = regexp.MustCompile(`^[0-9]{8,32}$`)
	onboardCnaps   = regexp.MustCompile(`^[0-9]{12}$`)
)

// normalize 去首尾空白并校验; 返回第一条面向供给方的错误。
func (a *OnboardApplication) normalize() error {
	fields := []*string{&a.SignName, &a.ShortName, &a.LicenceNo, &a.LicenceURL, &a.OpenAccountLicenceURL, &a.LegalName,
		&a.LegalLicenceNo, &a.LegalFrontURL, &a.LegalBackURL, &a.ContactName, &a.ContactMobile, &a.ContactEmail,
		&a.Province, &a.City, &a.District, &a.Address, &a.BankCardNo, &a.CnapsCode, &a.ShareCertificateURL}
	for _, f := range fields {
		*f = strings.TrimSpace(*f)
	}
	a.LicenceNo, a.LegalLicenceNo = strings.ToUpper(a.LicenceNo), strings.ToUpper(a.LegalLicenceNo)
	runes := func(s string) int { return len([]rune(s)) }
	fileOK := func(u string) bool { return u != "" && len(u) <= 256 && !strings.ContainsAny(u, " \t\r\n") }
	switch {
	case runes(a.SignName) < 2 || runes(a.SignName) > 128:
		return fmt.Errorf("请填写与营业执照一致的企业全称")
	case runes(a.ShortName) < 2 || runes(a.ShortName) > 20 || strings.Trim(a.ShortName, "0123456789") == "":
		return fmt.Errorf("企业简称为 2-20 个字, 不能是纯数字")
	case !onboardUSCC.MatchString(a.LicenceNo):
		return fmt.Errorf("统一社会信用代码应为 18 位")
	case runes(a.LegalName) < 2 || runes(a.LegalName) > 64:
		return fmt.Errorf("请填写法定代表人姓名")
	case !onboardIDCard.MatchString(a.LegalLicenceNo):
		return fmt.Errorf("法定代表人身份证号应为 18 位")
	case runes(a.ContactName) < 2 || strings.Trim(a.ContactName, "0123456789") == "":
		return fmt.Errorf("请填写联系人真实姓名")
	case !onboardMobile.MatchString(a.ContactMobile):
		return fmt.Errorf("联系人手机号格式不正确")
	case len(a.ContactEmail) > 128 || !onboardEmail.MatchString(a.ContactEmail):
		return fmt.Errorf("联系人邮箱格式不正确")
	case !onboardRegion.MatchString(a.Province) || !onboardRegion.MatchString(a.City) || !onboardRegion.MatchString(a.District):
		return fmt.Errorf("请选择经营地址所在省市区")
	case runes(a.Address) < 5 || runes(a.Address) > 200:
		return fmt.Errorf("经营详细地址为 5-200 个字(不含省市区)")
	case !onboardAccount.MatchString(a.BankCardNo):
		return fmt.Errorf("对公结算账号格式不正确")
	case !onboardCnaps.MatchString(a.CnapsCode):
		return fmt.Errorf("开户行联行号应为 12 位数字")
	case !fileOK(a.LicenceURL):
		return fmt.Errorf("请上传营业执照")
	case !fileOK(a.LegalFrontURL) || !fileOK(a.LegalBackURL):
		return fmt.Errorf("请上传法定代表人身份证正反面")
	case a.OpenAccountLicenceURL != "" && !fileOK(a.OpenAccountLicenceURL), a.ShareCertificateURL != "" && !fileOK(a.ShareCertificateURL):
		return fmt.Errorf("上传文件地址无效, 请重新上传")
	}
	return nil
}

const onboardMaxFileBytes = 6 << 20

// ErrOnboardInProgress 进件已受理, 审核中不能重复提交。
var ErrOnboardInProgress = errors.New("收款账户开通申请正在审核中, 请等待结果")

// UploadOnboardFile 把供给方上传的资质文件转存到易宝, 返回易宝存储地址。只接受图片与 PDF, 不落平台磁盘。
func (s *Service) UploadOnboardFile(filename string, data []byte) (string, error) {
	if len(data) == 0 || len(data) > onboardMaxFileBytes {
		return "", fmt.Errorf("文件大小须在 6MB 以内")
	}
	ext := map[string]string{"image/jpeg": ".jpg", "image/png": ".png", "application/pdf": ".pdf"}[http.DetectContentType(data)]
	if ext == "" {
		return "", fmt.Errorf("仅支持 JPG、PNG 图片或 PDF 文件")
	}
	_ = filename // 不信任客户端文件名: 易宝侧只需要扩展名
	return s.yeepay.UploadQualification("qualification"+ext, data)
}

// T-026: ApplyOnboard 供给方提交企业资料, 平台代为向易宝进件为分账接收方。
// 请求号先落库再请求易宝: 结果不明时重试沿用同一请求号(易宝幂等); 驳回后重提也沿用, 商编不变。
func (s *Service) ApplyOnboard(userID int64, app OnboardApplication) (*OnboardStatus, error) {
	if !s.yeepay.Configured() {
		return nil, ErrYeepayNotConfigured
	}
	if err := app.normalize(); err != nil {
		return nil, err
	}
	m, err := s.repo.GetMerchant(userID)
	if err != nil {
		return nil, err
	}
	requestNo := "NI" + strconv.FormatInt(userID, 10) + "-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	if m != nil {
		switch {
		case m.ApplicationStatus == "COMPLETED":
			return onboardView(m), nil
		case m.ApplicationStatus != "INIT" && m.ApplicationStatus != "REVIEW_BACK":
			return nil, ErrOnboardInProgress
		case strings.HasPrefix(m.RequestNo, "NI"):
			requestNo = m.RequestNo
		}
	}
	if _, err := s.db.Exec(`INSERT INTO yeepay_merchants (user_id,request_no,application_status) VALUES (?,?,'INIT')
		ON DUPLICATE KEY UPDATE request_no=VALUES(request_no)`, userID, requestNo); err != nil {
		return nil, err
	}
	result, err := s.yeepay.RegisterShareMerchant(ShareMerchantApplication{
		RequestNo: requestNo, SignName: app.SignName, ShortName: app.ShortName, LicenceNo: app.LicenceNo, LicenceURL: app.LicenceURL,
		OpenAccountLicenceURL: app.OpenAccountLicenceURL, LegalName: app.LegalName, LegalLicenceNo: app.LegalLicenceNo,
		LegalFrontURL: app.LegalFrontURL, LegalBackURL: app.LegalBackURL, ContactName: app.ContactName,
		ContactMobile: app.ContactMobile, ContactEmail: app.ContactEmail, Province: app.Province, City: app.City,
		District: app.District, Address: app.Address, BankCardNo: app.BankCardNo, CnapsCode: app.CnapsCode,
		ShareCertificate: app.ShareCertificateURL,
	})
	if err != nil {
		return nil, err
	}
	status := result.ApplicationStatus
	if status == "" {
		status = "REVIEWING"
	}
	if _, err := s.db.Exec(`UPDATE yeepay_merchants SET application_status=?,audit_opinion='' WHERE user_id=? AND request_no=? AND application_status<>'COMPLETED'`,
		status, userID, requestNo); err != nil {
		return nil, err
	}
	if status == "COMPLETED" {
		result.RequestNo = requestNo
		if err := s.applyNetIn(result); err != nil {
			return nil, err
		}
	}
	if m, err = s.repo.GetMerchant(userID); err != nil {
		return nil, err
	}
	return onboardView(m), nil
}

// onboardPrefill 平台入驻审核时登记的企业名称/信用代码/法人, 用于进件表单预填。
func (s *Service) onboardPrefill(userID int64) *OnboardPrefill {
	var p OnboardPrefill
	if err := s.db.Get(&p, `SELECT name AS sign_name, uscc AS licence_no, COALESCE(legal_person,'') AS legal_name
		FROM enterprises WHERE user_id=?`, userID); err != nil {
		return nil
	}
	return &p
}

func (s *Service) GetOnboardStatus(userID int64) (*OnboardStatus, error) {
	m, err := s.repo.GetMerchant(userID)
	if err != nil {
		return nil, err
	}
	if m == nil {
		view := onboardView(nil)
		view.Prefill = s.onboardPrefill(userID)
		return view, nil
	}
	if m.ApplicationStatus != "COMPLETED" && m.ApplicationStatus != "INIT" && m.BoundBy == nil && s.yeepay.Configured() {
		if result, err := s.yeepay.QueryNetIn(m.RequestNo); err == nil {
			result.RequestNo = m.RequestNo
			if err := s.applyNetIn(result); err != nil {
				return nil, err
			}
			if m, err = s.repo.GetMerchant(userID); err != nil {
				return nil, err
			}
		} else {
			slog.Warn("易宝入网进度查询失败", "user_id", userID, "error", err)
		}
	}
	view := onboardView(m)
	if view.Status == "not_started" || view.Status == "rejected" {
		view.Prefill = s.onboardPrefill(userID)
	}
	return view, nil
}

func (s *Service) applyNetIn(r *NetInResult) error {
	if r.RequestNo == "" || r.ApplicationStatus == "" {
		return fmt.Errorf("入网结果缺少请求号或状态")
	}
	var merchantNo *string
	if r.ApplicationStatus == "COMPLETED" {
		if r.MerchantNo == "" {
			return fmt.Errorf("入网完成但缺少商编")
		}
		merchantNo = &r.MerchantNo
	}
	// 需电子签约时(AGREEMENT_SIGNING)易宝下发签约链接, 存下来给供给方; 仅接受 https。
	var signURL *string
	if u, perr := url.Parse(r.NetInURL); perr == nil && u.Scheme == "https" && u.Host != "" {
		signURL = &r.NetInURL
	}
	_, err := s.db.Exec(`UPDATE yeepay_merchants SET application_status=?,merchant_no=COALESCE(?,merchant_no),audit_opinion=?,
		netin_url=COALESCE(?,netin_url)
		WHERE request_no=? AND application_status<>'COMPLETED'`, r.ApplicationStatus, merchantNo, truncateRunes(r.AuditOpinion, 500), signURL, r.RequestNo)
	return err
}

// BindMerchant 运营人工绑定供给方已在易宝开通的商编(线下入网的兜底通道)。
func (s *Service) BindMerchant(operatorID, userID int64, merchantNo string) error {
	merchantNo = strings.TrimSpace(merchantNo)
	if operatorID <= 0 || userID <= 0 {
		return fmt.Errorf("无权操作")
	}
	if len(merchantNo) < 8 || len(merchantNo) > 32 || strings.Trim(merchantNo, "0123456789") != "" {
		return fmt.Errorf("易宝商编应为数字")
	}
	var supplier int
	if err := s.db.Get(&supplier, "SELECT COUNT(*) FROM user_roles WHERE user_id=? AND role='supplier'", userID); err != nil {
		return err
	}
	if supplier == 0 {
		return fmt.Errorf("该用户不是供给方")
	}
	tx, err := s.db.Beginx()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// merchant_no 有唯一键: 不先查的话 ON DUPLICATE KEY 会改到已持有该商编的另一位供给方的记录上并报成功。
	var holder int64
	switch err := tx.Get(&holder, "SELECT user_id FROM yeepay_merchants WHERE merchant_no=? FOR UPDATE", merchantNo); {
	case err == nil && holder != userID:
		return fmt.Errorf("商编 %s 已绑定给其他供给方(用户 %d)", merchantNo, holder)
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return err
	}
	if _, err := tx.Exec(`INSERT INTO yeepay_merchants (user_id,request_no,merchant_no,application_status,bound_by) VALUES (?,?,?,'COMPLETED',?)
		ON DUPLICATE KEY UPDATE merchant_no=VALUES(merchant_no),application_status='COMPLETED',bound_by=VALUES(bound_by),audit_opinion=''`,
		userID, "MANUAL"+strconv.FormatInt(userID, 10), merchantNo, operatorID); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO audit_logs (operator_id,action,target_type,target_id,before_value,after_value,ip)
		VALUES (?,'bind_yeepay_merchant','user',?,'',?,'')`, operatorID, userID, merchantNo); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Service) ListMerchants() ([]Merchant, error) { return s.repo.ListMerchants() }

func (s *Service) ListRefunds() ([]RefundItem, error) { return s.repo.ListRefunds() }

// GetOrderPayments 买家查询支付状态; 从收银台返回时支付仍 pending 则主动向易宝查询一次,
// 不必等异步通知。
func (s *Service) GetOrderPayments(buyerID int64, orderNo string) ([]Payment, error) {
	var list = make([]Payment, 0)
	var owner int64
	if err := s.db.Get(&owner, "SELECT buyer_id FROM orders WHERE order_no=?", orderNo); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("order not found")
		}
		return nil, err
	}
	if owner != buyerID {
		return nil, fmt.Errorf("无权查看其他买家的支付记录")
	}
	p, err := s.repo.GetPaymentByOrder(orderNo)
	if errors.Is(err, sql.ErrNoRows) {
		return list, nil
	}
	if err != nil {
		return list, err
	}
	if p.Status == "pending" && s.yeepay.Configured() {
		if err := s.syncPayment(orderNo); err != nil {
			slog.Warn("易宝支付状态查询失败", "order_no", orderNo, "error", err)
		} else if p, err = s.repo.GetPaymentByOrder(orderNo); err != nil {
			return list, err
		}
	}
	return append(list, *p), nil
}

func (s *Service) GetOrderSettlements(supplierID int64, orderNo string) ([]SupplierSettlement, error) {
	return s.repo.GetSettlementsByOrder(supplierID, orderNo)
}

var settlementStatuses = map[string]bool{"pending": true, "processing": true, "success": true, "failed": true, "cancelled": true, "reversed": true}

// ListSupplierSettlements 供给方结算流水(按商品归属)。
func (s *Service) ListSupplierSettlements(supplierID int64, status string, page, pageSize int) ([]SupplierSettlement, int64, error) {
	if status != "" && !settlementStatuses[status] {
		return nil, 0, fmt.Errorf("invalid status")
	}
	return s.repo.ListSupplierSettlements(supplierID, status, page, pageSize)
}

// SumSupplierSettlements 应结/已分账/待结合计。
func (s *Service) SumSupplierSettlements(supplierID int64) (int64, int64, int64, error) {
	return s.repo.SumSupplierSettlements(supplierID)
}

func (s *Service) ListPaymentsByDate(date string) ([]Payment, error) {
	if date == "" {
		date = time.Now().In(shanghai).Format("2006-01-02")
	}
	return s.repo.ListPaymentsByDate(date)
}
