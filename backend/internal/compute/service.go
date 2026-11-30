package compute

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"

	"tokenfactory/internal/blockchain"
	"tokenfactory/internal/legal"
	"tokenfactory/internal/trading"
	"tokenfactory/pkg/crypto"
	"tokenfactory/pkg/errcode"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/redis/go-redis/v9"
)

// ===== 商品类型 / 计费模式常量 (C-01, C-04) =====

const (
	ProductTypeCardRental = "card_rental" // 零租: 按卡租, 计费 h/d/w
	ProductTypeOutright   = "outright"    // 零售买断: 使用权永久, 一次性交付机器使用权
	ProductTypeCenter     = "center"      // 成熟算力中心: 整体打包(x卡 / x台 / 约xxxP)
	ProductTypeColocation = "colocation"  // 空心机房: 有机房无设备, 面议
)

const (
	PricingHourly    = "hourly"
	PricingDaily     = "daily"
	PricingWeekly    = "weekly"
	PricingMonthly   = "monthly"
	PricingPerpetual = "perpetual"
)

// 访问凭证状态 (C-06)
const (
	AccessStatusNone      = "none"
	AccessStatusGenerated = "generated"
	AccessStatusDelivered = "delivered"
	AccessStatusRevoked   = "revoked"
)

// 下单参数硬上限: 防止 int64 溢出与恶意超大值。
const (
	MaxOrderQuantity = 100000      // 单笔最大数量
	MaxOrderTotalFen = int64(1e12) // 单笔订单金额上限(分) = 100 亿元
	AccessKeyPrefix  = "ak-"       // 访问凭证标识前缀
	accessKeyRandLen = 16          // 16 字节 -> 32 位 hex
	accessValRandLen = 24          // 24 字节 -> 48 位 hex
)

// ===== duration 语义（C-04 口径） =====
//
// `duration` 表示**计费周期数**，不是小时数：
//   hourly  -> 小时数     daily -> 天数
//   weekly  -> 周数       monthly -> 月数
//   perpetual -> 买断无租期，强制归一为 1
//
// 单价 `unit_price` 相应是「元/卡·该计费周期」。这样前后端只need传一个数字，
// 不引入除不尽的取整误差（涉及资金，取整规则越少越安全）。

// maxDurationByPricingMode 各计费模式的单笔最大周期数，统一折合约 10 年。
var maxDurationByPricingMode = map[string]int{
	PricingHourly:    87600, // 10 年 ≈ 87600 小时
	PricingDaily:     3650,  // 10 年
	PricingWeekly:    520,   // 10 年
	PricingMonthly:   120,   // 10 年
	PricingPerpetual: 1,     // 买断无租期
	PricingNightly:   31,    // 包夜按晚, 单笔最多 31 晚 (docs/26 §26.4)
}

// durationUnitLabel 用于拼中文错误提示，避免"租期超出上限 120"这种没有单位的歧义提示。
var durationUnitLabel = map[string]string{
	PricingHourly:    "小时",
	PricingDaily:     "天",
	PricingWeekly:    "周",
	PricingMonthly:   "个月",
	PricingPerpetual: "次",
	PricingNightly:   "晚",
}

// MaxDurationFor 返回该计费模式允许的最大周期数；未知模式回退到最严格的上限。
func MaxDurationFor(pricingMode string) int {
	if m, ok := maxDurationByPricingMode[pricingMode]; ok {
		return m
	}
	return maxDurationByPricingMode[PricingMonthly]
}

// DurationUnit 返回该计费模式下 duration 的单位中文名。
func DurationUnit(pricingMode string) string {
	if u, ok := durationUnitLabel[pricingMode]; ok {
		return u
	}
	return "个周期"
}

// LeaseEndAt 按计费模式把「计费周期数」换算成租期结束时间。
// monthly / weekly 走自然日历（AddDate），不用固定 30 天/720 小时近似，
// 避免"买 1 个月却在 2 月少给 2 天"这类与账单不符的情况。
// 买断（perpetual）无结束时间，返回零值 time.Time，调用方必须判空。
// 包夜（nightly）必须显式走窗口换算，窗口取订单快照(win)；缺窗口直接报错，绝不落入默认的按小时分支。
func LeaseEndAt(start time.Time, pricingMode string, duration int, win *NightWindow) (time.Time, error) {
	switch pricingMode {
	case PricingHourly:
		return start.Add(time.Duration(duration) * time.Hour), nil
	case PricingDaily:
		return start.AddDate(0, 0, duration), nil
	case PricingWeekly:
		return start.AddDate(0, 0, duration*7), nil
	case PricingMonthly:
		return start.AddDate(0, duration, 0), nil
	case PricingPerpetual:
		return time.Time{}, nil
	case PricingNightly:
		if win == nil {
			return time.Time{}, fmt.Errorf("包夜订单缺少夜间窗口快照, 无法计算租期")
		}
		return NightlyLeaseEnd(NightDateOf(start, *win), duration, *win), nil
	default:
		return start.Add(time.Duration(duration) * time.Hour), nil
	}
}

// AnomalyRatioThreshold 盘点异常阈值: |diff|/stock_before > 0.3 判为异常 (C-05)。
// 用整数比值(3/10)判定, 避免 float 精度问题。
const (
	anomalyRatioNum = 3
	anomalyRatioDen = 10
)

// validProductTypes 全部合法商品类型。
var validProductTypes = map[string]bool{
	ProductTypeCardRental: true,
	ProductTypeOutright:   true,
	ProductTypeCenter:     true,
	ProductTypeColocation: true,
}

var validDeliveryModes = map[string]bool{
	"bare_metal": true,
	"container":  true,
	"rack":       true,
	"vm":         true,
}

// allowedPricingModes 各商品类型允许的计费模式 (C-01, C-04)。
var allowedPricingModes = map[string]map[string]bool{
	// v1.2: 零租全天商品 h/d/w/m 可多选; 夜间窗口商品仅 nightly。组合约束见 validateCardRentalPricing。
	ProductTypeCardRental: {PricingHourly: true, PricingDaily: true, PricingWeekly: true, PricingMonthly: true, PricingNightly: true},
	ProductTypeOutright:   {PricingPerpetual: true},
	ProductTypeCenter:     {PricingDaily: true, PricingWeekly: true, PricingMonthly: true, PricingPerpetual: true},
	ProductTypeColocation: {PricingHourly: true, PricingDaily: true, PricingWeekly: true, PricingMonthly: true, PricingPerpetual: true},
}

// pricingModeLabels 用于拼中文错误提示。
var pricingModeLabels = map[string]string{
	PricingHourly:    "按小时",
	PricingDaily:     "按天",
	PricingWeekly:    "按周",
	PricingMonthly:   "按月",
	PricingPerpetual: "永久",
	PricingNightly:   "包夜",
}

type Service struct {
	repo *Repository
	db   *sqlx.DB

	// credentialKey 是访问凭证的 AES-256-GCM 密钥。为 nil/空 表示未配置:
	// 此时任何需要加解密的操作都会返回 crypto.ErrKeyNotConfigured, 绝不降级存明文。
	credentialKey []byte
	// attester 区块链存证挂钩 (T-059)。nil 表示存证未装配, 业务照常。
	attester Attester
	// notifier 消息中心写入口。nil 表示未启用, 业务照常。
	notifier Notifier
	// managedGate 托管履约判定(fleet 注入)。nil = fleet 未启用, 托管商品不可提审/下单。
	managedGate ManagedGate
	// leaseHooks 托管租约钩子(fleet 注入, managed_lease.go)。零值 = 未接入, 托管商品不可下单。
	leaseHooks LeaseHooks
	// rdb availability 限流(每用户每分钟 30 次)。nil = 未装配, availability 返回 50000。
	rdb *redis.Client
}

// Notifier 消息中心写接口, 由 notification 包实现。
type Notifier interface {
	Record(userID int64, notifType, title, content, link string) error
}

// Attester 异步存证接口 (REQ-H-020), 由 blockchain.Service 实现。
// 只在业务事务提交成功之后调用; 存证失败只记日志, 决不回滚/阻塞业务。
type Attester interface {
	Attest(targetType, targetID string, payload any) error
}

type CurrentLease struct {
	OrderNo     string `json:"order_no"`
	Duration    int    `json:"duration"`
	PricingMode string `json:"pricing_mode"`
}

type BuyerOrderDetail struct {
	CurrentLease          *CurrentLease            `json:"current_lease"`
	PendingRenewalOrderNo string                   `json:"pending_renewal_order_no"`
	Renewal               *Renewal                 `json:"renewal"`
	Order                 BuyerOrderDetailOrder    `json:"order"`
	Product               BuyerOrderDetailProduct  `json:"product"`
	Supplier              BuyerOrderDetailSupplier `json:"supplier"`
	Delivery              *BuyerOrderDeliveryView  `json:"delivery"`
	Actions               BuyerOrderActions        `json:"actions"`
}

type BuyerOrderDetailOrder struct {
	ParentOrderNo    string     `json:"parent_order_no"`
	OrderNo          string     `json:"order_no"`
	Status           string     `json:"status"`
	Quantity         int        `json:"quantity"`
	Duration         int        `json:"duration"`
	UnitPrice        int64      `json:"unit_price"`
	TotalAmount      int64      `json:"total_amount"`
	PlatformFee      int64      `json:"platform_fee"`
	PaymentExpiresAt *time.Time `json:"payment_expires_at"`
	LeaseStartAt     *time.Time `json:"lease_start_at"`
	LeaseEndAt       *time.Time `json:"lease_end_at"`
	ComplianceAgreed bool       `json:"compliance_agreed"`
	CreatedAt        time.Time  `json:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at"`
	// 下单快照(与订单列表行同名同类型): 履约模式、计费方式; 包夜订单另有首晚日期与夜间窗口(分钟), 其他订单为 null。
	FulfillmentMode string     `json:"fulfillment_mode"`
	PricingMode     string     `json:"pricing_mode"`
	NightStartDate  *time.Time `json:"night_start_date"`
	NightStartMin   *int       `json:"night_start_min"`
	NightEndMin     *int       `json:"night_end_min"`
}

type BuyerOrderDetailProduct struct {
	MinDuration       int     `json:"min_duration"`
	ID                int64   `json:"id"`
	ProductType       string  `json:"product_type"`
	GPUModel          string  `json:"gpu_model"`
	CardCount         int     `json:"card_count"`
	MachineCount      *int    `json:"machine_count"`
	TotalPflopsApprox *string `json:"total_pflops_approx"`
	PowerCapacityKW   *int    `json:"power_capacity_kw"`
	RackCount         *int    `json:"rack_count"`
	CPUSpec           string  `json:"cpu_spec"`
	MemorySpec        string  `json:"memory_spec"`
	StorageSpec       string  `json:"storage_spec"`
	BandwidthSpec     string  `json:"bandwidth_spec"`
	DeliveryMode      string  `json:"delivery_mode"`
	PricingMode       string  `json:"pricing_mode"`
	Region            string  `json:"region"`
	SelfOperated      bool    `json:"self_operated"`
}

type BuyerOrderDetailSupplier struct {
	Name         string          `json:"name"`
	SelfOperated bool            `json:"self_operated"`
	Credit       *SupplierCredit `json:"credit"`
}

type SupplierCredit struct {
	FulfillRate    float64   `json:"fulfill_rate"`
	SLARate        float64   `json:"sla_rate"`
	ViolationCount int       `json:"violation_count"`
	TotalOrders    int       `json:"total_orders"`
	UpdatedAt      time.Time `json:"updated_at"`
}

type BuyerOrderDeliveryView struct {
	AccessStatus     string     `json:"access_status"`
	AccessExpiresAt  *time.Time `json:"access_expires_at"`
	RevokedAt        *time.Time `json:"revoked_at"`
	ConfirmedByBuyer bool       `json:"confirmed_by_buyer"`
	BuyerConfirmedAt *time.Time `json:"buyer_confirmed_at"`
	CreatedAt        time.Time  `json:"created_at"`
}

type BuyerOrderActions struct {
	CanConfirm        bool `json:"can_confirm"`
	CanRenew          bool `json:"can_renew"`
	CanRefund         bool `json:"can_refund"`
	CanViewCredential bool `json:"can_view_credential"`
}

type SeededBuyerOrder struct {
	OrderNo string `json:"order_no"`
	Status  string `json:"status"`
}

// NewService 兼容既有调用 NewService(repo, db)。
// 可选第三参传 config.Security.CredentialKey (64 位 hex), 用于交付访问凭证加解密;
// 不传或传空串时凭证功能返回明确的"密钥未配置"错误, 不做任何明文降级。
func NewService(repo *Repository, db *sqlx.DB, credentialKeyHex ...string) *Service {
	s := &Service{repo: repo, db: db}
	if len(credentialKeyHex) > 0 {
		// 配置非法只记录为未配置状态, 由调用点返回明确错误, 不在此处 panic 影响其他模块启动。
		if key, err := crypto.ParseKeyHex(credentialKeyHex[0]); err == nil {
			s.credentialKey = key
		}
	}
	return s
}

// SetCredentialKey 显式注入凭证密钥(供 main.go 装配时调用)。key 非法时返回错误。
func (s *Service) SetCredentialKey(hexKey string) error {
	key, err := crypto.ParseKeyHex(hexKey)
	if err != nil {
		return err
	}
	s.credentialKey = key
	return nil
}

// SupplierDisplayName 买家/公开视角的供给方展示名(脱敏)。
func (s *Service) SupplierDisplayName(supplierID int64, selfOperated bool) (string, error) {
	name, err := s.repo.SupplierCompanyName(supplierID, selfOperated)
	if err != nil {
		return "", err
	}
	return MaskCompanyName(name), nil
}

// ===== 区块链存证埋点 (T-059, docs/14) =====

// SetAttester 装配存证挂钩(供 main.go 调用)。
func (s *Service) SetAttester(a Attester) { s.attester = a }

// SetNotifier 装配消息中心(供 main.go 调用)。
func (s *Service) SetNotifier(n Notifier) { s.notifier = n }

// notify 业务事件产生买家通知。与存证同一原则: 旁路失败只记日志, 不反噬业务。
func (s *Service) notify(userID int64, title, content, link string) {
	if s.notifier == nil {
		return
	}
	if err := s.notifier.Record(userID, "order", title, content, link); err != nil {
		slog.Warn("订单通知写入失败", "error", err)
	}
}

// notifyOrderEvent 回读订单拿买家后发通知; 必须在主流程提交成功后调用,
// 避免主事务回滚而通知已落库的假消息。
func (s *Service) notifyOrderEvent(orderNo, title, content string) {
	if s.notifier == nil {
		return
	}
	o, err := s.repo.GetOrderByNo(orderNo)
	if err != nil || o == nil {
		return
	}
	s.notify(o.BuyerID, title, content, "/console/buyer/orders/"+orderNo)
}

// attest 业务成功后发存证事件。载荷由 build 惰性构建(从库中回读, 保证与验证时
// 重算同源同值); 任何一步失败只记日志 —— 存证是旁路, 不能反噬业务 (REQ-H-020)。
func (s *Service) attest(targetType, targetID string, build func() (any, error)) {
	if s.attester == nil {
		return
	}
	payload, err := build()
	if err != nil {
		slog.Error("构建存证载荷失败", "target", targetType+"/"+targetID, "error", err)
		return
	}
	if err := s.attester.Attest(targetType, targetID, payload); err != nil {
		slog.Error("记录存证事件失败", "target", targetType+"/"+targetID, "error", err)
	}
}

// BuildOrderAttestPayload 从库中重建订单存证载荷 (REQ-H-010)。
// 发事件与验证重算走同一函数, 且只取下单后不再变更的列 —— 这是 hash 可复现的前提。
func (s *Service) BuildOrderAttestPayload(orderNo string) (blockchain.OrderPayload, error) {
	var p blockchain.OrderPayload
	o, err := s.repo.GetOrderByNo(orderNo)
	if err != nil {
		return p, err
	}
	if o == nil {
		return p, fmt.Errorf("order not found: %s", orderNo)
	}
	prod, err := s.repo.GetProductByID(o.ProductID)
	if err != nil || prod == nil {
		return p, fmt.Errorf("product not found for order %s", orderNo)
	}
	return blockchain.OrderPayload{
		OrderNo:        o.OrderNo,
		BuyerIDHash:    blockchain.HashID(o.BuyerID),
		SupplierIDHash: blockchain.HashID(prod.SupplierID),
		Spec:           fmt.Sprintf("product:%d qty:%d duration:%d unit_price:%d", o.ProductID, o.Quantity, o.Duration, o.UnitPrice),
		TotalAmountFen: o.TotalAmount,
		PlacedAt:       blockchain.FormatTime(o.CreatedAt),
	}, nil
}

// BuildDeliveryAttestPayload 从库中重建交付确认存证载荷 (REQ-H-011)。
// 通过 order_hash 与订单存证链式关联; 只在买家已签收后可构建。
func (s *Service) BuildDeliveryAttestPayload(orderNo string) (blockchain.DeliveryPayload, error) {
	var p blockchain.DeliveryPayload
	orderPayload, err := s.BuildOrderAttestPayload(orderNo)
	if err != nil {
		return p, err
	}
	o, err := s.repo.GetOrderByNo(orderNo)
	if err != nil || o == nil {
		return p, fmt.Errorf("order not found: %s", orderNo)
	}
	var confirmedAt, startedAt *time.Time
	renewal, err := GetRenewal(s.db, orderNo)
	if err != nil {
		return p, err
	}
	if renewal != nil {
		confirmedAt, startedAt = renewal.ConfirmedAt, o.LeaseStart
	} else {
		var history []struct {
			StartedAt   *time.Time `db:"previous_lease_start_at"`
			ConfirmedAt *time.Time `db:"previous_confirmed_at"`
		}
		if err := s.db.Select(&history, `SELECT previous_lease_start_at,previous_confirmed_at FROM order_renewals
			WHERE parent_order_id=? AND previous_confirmed_at IS NOT NULL ORDER BY order_id LIMIT 1`, o.ID); err != nil {
			return p, err
		}
		if len(history) > 0 {
			confirmedAt, startedAt = history[0].ConfirmedAt, history[0].StartedAt
		} else {
			d, err := s.repo.GetDeliveryByOrder(o.ID)
			if err != nil {
				return p, err
			}
			if d != nil && d.ConfirmedByBuyer {
				confirmedAt, startedAt = d.BuyerConfirmedAt, o.LeaseStart
			}
		}
	}
	if confirmedAt == nil {
		return p, fmt.Errorf("delivery not confirmed for order %s", orderNo)
	}
	leaseStart := ""
	if startedAt != nil {
		leaseStart = blockchain.FormatTime(*startedAt)
	}
	return blockchain.DeliveryPayload{
		OrderNo: o.OrderNo, OrderHash: blockchain.ComputeHash(orderPayload),
		ConfirmedAt: blockchain.FormatTime(*confirmedAt), LeaseStartAt: leaseStart,
	}, nil
}

// ===== Qualifications (T-009, T-010) =====

type SupplierOnboardingReq struct {
	CompanyName             string `json:"company_name"`
	CreditCode              string `json:"credit_code"`
	Representative          string `json:"representative"`
	RepresentativeIDNumber  string `json:"representative_id_number"`
	BusinessLicenseFileName string `json:"business_license_file_name"`
	BusinessLicenseType     string `json:"-"`
	BusinessLicenseData     []byte `json:"-"`
	ContactMethod           string `json:"contact_method"`
	BankName                string `json:"bank_name"`
	AccountName             string `json:"account_name"`
	AccountNumber           string `json:"account_number"`
	// Retained for reading historical applications; new certification excludes facilities.
	FacilityAddress    string `json:"facility_address"`
	HasIDCLicense      bool   `json:"has_idc_license"`
	PowerDescription   string `json:"power_description"`
	CoolingDescription string `json:"cooling_description"`
}

var supplierIdentityNumberPattern = regexp.MustCompile(`^(?:\d{15}|\d{17}[\dXx])$`)
var supplierAccountNumberPattern = regexp.MustCompile(`^\d{8,32}$`)

func ValidateSupplierOnboardingReq(req SupplierOnboardingReq) error {
	required := []struct{ name, value string }{
		{"企业名称", req.CompanyName}, {"法定代表人", req.Representative},
		{"营业执照", req.BusinessLicenseFileName}, {"业务联系人", req.ContactMethod},
		{"开户银行", req.BankName}, {"账户名称", req.AccountName},
	}
	for _, field := range required {
		if strings.TrimSpace(field.value) == "" {
			return fmt.Errorf("请填写%s", field.name)
		}
	}
	if len(strings.TrimSpace(req.CreditCode)) != 18 {
		return fmt.Errorf("统一社会信用代码需为 18 位")
	}
	if !supplierIdentityNumberPattern.MatchString(strings.TrimSpace(req.RepresentativeIDNumber)) {
		return fmt.Errorf("法定代表人证件号格式不正确")
	}
	if !supplierAccountNumberPattern.MatchString(strings.TrimSpace(req.AccountNumber)) {
		return fmt.Errorf("银行账号需为 8–32 位数字")
	}
	if len(req.BusinessLicenseData) == 0 {
		return fmt.Errorf("请选择营业执照文件")
	}
	return nil
}

func (s *Service) SubmitSupplierApplication(userID int64, req SupplierOnboardingReq) (*SupplierQualification, error) {
	if err := ValidateSupplierOnboardingReq(req); err != nil {
		return nil, err
	}
	return s.repo.CreateSupplierApplication(userID, req)
}

func (s *Service) GetSupplierApplications(userID int64) ([]SupplierQualification, error) {
	list, err := s.repo.GetQualificationsByUser(userID)
	if err != nil {
		return nil, err
	}
	result := make([]SupplierQualification, 0, len(list))
	for _, item := range list {
		if item.QualType == "supplier_onboarding" {
			result = append(result, item)
		}
	}
	return result, nil
}

func (s *Service) SubmitQualification(userID int64, qualType, certName, certNumber, certURL string, expiresAt *time.Time) (int64, error) {
	if strings.TrimSpace(qualType) == "" || strings.TrimSpace(certName) == "" || len([]rune(qualType)) > 64 || len([]rune(certName)) > 128 || len([]rune(certNumber)) > 64 || len([]rune(certURL)) > 512 {
		return 0, fmt.Errorf("请填写有效的资质类型和证照信息")
	}
	if qualType == "supplier_onboarding" {
		return 0, fmt.Errorf("供给方入驻请使用入驻申请入口")
	}
	q := &SupplierQualification{
		UserID:     userID,
		QualType:   qualType,
		CertName:   certName,
		CertNumber: certNumber,
		CertURL:    certURL,
		ExpiresAt:  expiresAt,
	}
	return s.repo.CreateQualification(q)
}

func (s *Service) GetMyQualifications(userID int64) ([]SupplierQualification, error) {
	return s.repo.GetQualificationsByUser(userID)
}

func (s *Service) ApproveQualification(id, operatorID int64, ip string) error {
	return s.repo.ReviewQualification(id, "verified", "", operatorID, ip)
}

func (s *Service) RejectQualification(id, operatorID int64, reason, ip string) error {
	return s.repo.ReviewQualification(id, "rejected", strings.TrimSpace(reason), operatorID, ip)
}

func (s *Service) GetAdminQualifications(status string) ([]SupplierQualification, error) {
	return s.repo.GetAdminQualifications(status)
}

func (s *Service) GetQualificationDocument(id int64) (string, string, []byte, error) {
	return s.repo.GetQualificationDocument(id)
}

// ===== Products (T-011, T-012, C-01, C-02) =====

type CreateProductReq struct {
	ProductType       string `json:"product_type"`
	GpuModel          string `json:"gpu_model"`
	CardCount         int    `json:"card_count"`
	MachineCount      int    `json:"machine_count"`
	TotalPflopsApprox string `json:"total_pflops_approx"`
	PowerCapacityKw   int    `json:"power_capacity_kw"`
	RackCount         int    `json:"rack_count"`
	PriceNegotiable   bool   `json:"price_negotiable"`
	CpuSpec           string `json:"cpu_spec"`
	MemorySpec        string `json:"memory_spec"`
	StorageSpec       string `json:"storage_spec"`
	BandwidthSpec     string `json:"bandwidth_spec"`
	DeliveryMode      string `json:"delivery_mode"`
	PricingMode       string `json:"pricing_mode"`
	UnitPrice         int64  `json:"unit_price"` // fen
	AvailableHours    string `json:"available_hours"`
	Stock             int    `json:"stock"`
	MinOrder          int    `json:"min_order"`
	MinDuration       int    `json:"min_duration"`
	Region            string `json:"region"`
	ComplianceAgreed  bool   `json:"compliance_agreed"`
	ComplianceVersion string `json:"compliance_version"`

	// FulfillmentMode manual(默认)/managed(平台托管, docs/25); 创建后不可修改。
	// v1.2 灵活计费 (docs/26 §26.9)。零租商品传 prices 时忽略顶层 pricing_mode/unit_price/min_duration,
	// 改由已启用价格中周期最短的一项同步为展示主价; 不传则按顶层字段生成一行(兼容旧前端)。
	FulfillmentMode string       `json:"fulfillment_mode"`
	Availability    string       `json:"availability"`
	NightStartMin   *int         `json:"night_start_min"`
	NightEndMin     *int         `json:"night_end_min"`
	Prices          []PriceInput `json:"prices"`
	// CardSplitOptions 托管分卡容器商品的可选卡数(docs/26 §26.5.1), 须为平台集合 {1,2,4,6,8} 的子集且不超过 card_count;
	// 省略取默认集合(平台集合中 ≤ card_count 的全部值)。其他商品不得提交。
	CardSplitOptions []int `json:"card_split_options"`
}

// NormalizeProductReq 填补可省略字段的默认值。纯函数, 便于测试。
// 注意: 只补默认值, 不做任何"猜测式修正" —— 非法输入交给 ValidateProductReq 报错。
func NormalizeProductReq(req CreateProductReq) CreateProductReq {
	if req.ProductType == "" {
		req.ProductType = ProductTypeCardRental
	}
	if req.FulfillmentMode == "" {
		req.FulfillmentMode = FulfillmentManual
	}
	// 托管商品库存由卡槽派生(探活通过的空闲卡), 忽略人工填写值。
	if req.FulfillmentMode == FulfillmentManaged {
		req.Stock = 0
	}
	if req.MinOrder <= 0 {
		req.MinOrder = 1
	}
	if req.MinDuration <= 0 {
		req.MinDuration = 1
	}

	switch req.ProductType {
	case ProductTypeOutright:
		// 买断型库存等于可售台数; 计费模式恒为永久。
		if req.Stock <= 0 {
			req.Stock = req.MachineCount
		}
		req.PricingMode = PricingPerpetual
	case ProductTypeCenter:
		// 算力中心整体打包, 默认 1 份可售。
		if req.Stock <= 0 {
			req.Stock = 1
		}
		if req.PricingMode == "" {
			req.PricingMode = PricingMonthly
		}
	case ProductTypeColocation:
		// 空心机房面议: 强制 price_negotiable=1 且不带在线价格。
		req.PriceNegotiable = true
		req.UnitPrice = 0
		if req.Stock <= 0 {
			req.Stock = 1
		}
		if req.PricingMode == "" {
			req.PricingMode = PricingMonthly
		}
	case ProductTypeCardRental:
		req = normalizeCardRentalPricing(req)
	}
	if req.Availability == "" {
		req.Availability = AvailabilityFulltime
	}
	if isSplitProduct(req.ProductType, req.FulfillmentMode, req.DeliveryMode) {
		if len(req.CardSplitOptions) == 0 {
			req.CardSplitOptions = defaultSplitOptions(req.CardCount)
		} else {
			req.CardSplitOptions = normalizeSplitOptions(req.CardSplitOptions)
		}
	}
	return req
}

// ValidateProductReq 按 product_type 做服务端强校验 (C-02)。
// 前端校验只是体验优化, 这里是唯一可信的关卡。
func ValidateProductReq(req CreateProductReq) error {
	if !validProductTypes[req.ProductType] {
		return fmt.Errorf("商品类型非法: 仅支持 card_rental(零租)/outright(买断)/center(算力中心)/colocation(空心机房)")
	}
	if req.UnitPrice < 0 {
		return fmt.Errorf("单价不能为负数")
	}
	if req.Stock < 0 {
		return fmt.Errorf("库存不能为负数")
	}
	if req.UnitPrice > MaxOrderTotalFen {
		return fmt.Errorf("单价超出上限(不得超过 100 亿元)")
	}
	if req.Stock > MaxOrderQuantity {
		return fmt.Errorf("库存超出上限(不得超过 %d)", MaxOrderQuantity)
	}
	if err := validateFulfillmentAndAvailability(req); err != nil {
		return err
	}
	if err := validateSplitOptions(req); err != nil {
		return err
	}
	// 零租: 多价格组合约束先于顶层展示主价校验(传 prices 时顶层字段由归一化同步, 不作为输入)。
	if req.ProductType == ProductTypeCardRental {
		if err := validateCardRentalPricing(req); err != nil {
			return err
		}
	}

	if modes := allowedPricingModes[req.ProductType]; !modes[req.PricingMode] {
		return fmt.Errorf("计费模式 %q 不适用于该商品类型, 允许: %s", req.PricingMode, allowedModesText(req.ProductType))
	}

	switch req.ProductType {
	case ProductTypeCardRental:
		if strings.TrimSpace(req.GpuModel) == "" {
			return fmt.Errorf("零租商品必须填写 GPU 型号")
		}
		if req.CardCount <= 0 {
			return fmt.Errorf("零租商品的卡数必须大于 0")
		}
		if req.Stock <= 0 && req.FulfillmentMode != FulfillmentManaged {
			return fmt.Errorf("零租商品的可租库存必须大于 0")
		}
		if req.UnitPrice <= 0 {
			return fmt.Errorf("零租商品的单价必须大于 0")
		}
		if req.PriceNegotiable {
			return fmt.Errorf("零租商品不支持面议, 必须给出明确单价")
		}
	case ProductTypeOutright:
		if strings.TrimSpace(req.GpuModel) == "" {
			return fmt.Errorf("买断商品必须填写 GPU 型号")
		}
		if req.MachineCount <= 0 {
			return fmt.Errorf("买断商品的台数必须大于 0")
		}
		if err := validateCardsPerMachine(req); err != nil {
			return err
		}
		if req.UnitPrice <= 0 {
			return fmt.Errorf("买断商品的单价必须大于 0")
		}
		if req.PriceNegotiable {
			return fmt.Errorf("买断商品不支持面议, 必须给出明确单价")
		}
	case ProductTypeCenter:
		if req.MachineCount <= 0 {
			return fmt.Errorf("算力中心商品的台数必须大于 0")
		}
		if err := validateCardsPerMachine(req); err != nil {
			return err
		}
		if strings.TrimSpace(req.TotalPflopsApprox) == "" {
			return fmt.Errorf("算力中心商品必须填写约总算力(如 128P)")
		}
		if !req.PriceNegotiable && req.UnitPrice <= 0 {
			return fmt.Errorf("算力中心商品需填写单价, 或勾选面议")
		}
	case ProductTypeColocation:
		if req.PowerCapacityKw <= 0 {
			return fmt.Errorf("空心机房必须填写电力容量(kW)且大于 0")
		}
		if req.RackCount <= 0 {
			return fmt.Errorf("空心机房必须填写机柜数且大于 0")
		}
		if !req.PriceNegotiable {
			return fmt.Errorf("空心机房仅支持面议, price_negotiable 必须为 1")
		}
		if req.UnitPrice != 0 {
			return fmt.Errorf("空心机房为面议商品, 单价必须为 0")
		}
	}
	return nil
}

// validateCardsPerMachine 买断/算力中心按台交易, 但调度建议、算力评估都按卡核算,
// 所以发布时就必须给出总卡数且每台一致(见 CardsPerUnit), 不能留到下单交付时才报错。
func validateCardsPerMachine(req CreateProductReq) error {
	if req.CardCount <= 0 {
		return fmt.Errorf("请填写每台卡数")
	}
	if _, err := CardsPerUnit(req.ProductType, req.CardCount, req.MachineCount); err != nil {
		return fmt.Errorf("总卡数必须是台数的整数倍(每台卡数一致)")
	}
	return nil
}

func allowedModesText(productType string) string {
	order := []string{PricingHourly, PricingDaily, PricingWeekly, PricingMonthly, PricingNightly, PricingPerpetual}
	modes := allowedPricingModes[productType]
	var parts []string
	for _, m := range order {
		if modes[m] {
			parts = append(parts, fmt.Sprintf("%s(%s)", m, pricingModeLabels[m]))
		}
	}
	return strings.Join(parts, "/")
}

// CreateProduct 发布商品; 返回价格倒挂提醒(只提醒不阻断, 永不为 nil)。
func (s *Service) CreateProduct(supplierID int64, req CreateProductReq) (int64, []PriceWarning, error) {
	p, err := s.prepareProduct(supplierID, req)
	if err != nil {
		return 0, nil, err
	}
	id, err := s.repo.CreateProduct(p, req.ComplianceVersion)
	if err != nil {
		return 0, nil, err
	}
	return id, PriceWarnings(p.Prices), nil
}

func (s *Service) ResubmitProduct(supplierID, id int64, req CreateProductReq) ([]PriceWarning, error) {
	p, err := s.prepareProduct(supplierID, req)
	if err != nil {
		return nil, err
	}
	existing, err := s.repo.GetProductByID(id)
	if err != nil {
		return nil, err
	}
	if existing.SupplierID != supplierID {
		return nil, fmt.Errorf("无权修改其他供给方的商品")
	}
	if fulfillmentOrManual(existing.FulfillmentMode) != p.FulfillmentMode {
		return nil, fmt.Errorf("履约模式创建后不可修改, 如需切换请新建商品")
	}
	if p.FulfillmentMode == FulfillmentManaged {
		if err := s.checkManagedSubmit(id, p.GpuModel); err != nil {
			return nil, err
		}
		if managedScheduleChanged(existing, p) {
			// 商品处于 draft/offline 时不能下新单, 在用状态不会在本次检查与写入之间新增。
			inUse, err := s.managedGate.ManagedProductInUse(id)
			if err != nil {
				return nil, err
			}
			if inUse {
				return nil, ErrManagedWindowLocked
			}
		}
	}
	if err := s.repo.ResubmitProduct(id, p, req.ComplianceVersion); err != nil {
		return nil, err
	}
	return PriceWarnings(p.Prices), nil
}

// managedScheduleChanged 托管商品的售卖时段口径(可用时段/夜间窗口/交付方式)是否变化。
func managedScheduleChanged(old, p *Product) bool {
	eq := func(a, b *int) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }
	return old.Availability != p.Availability || !eq(old.NightStartMin, p.NightStartMin) ||
		!eq(old.NightEndMin, p.NightEndMin) || old.DeliveryMode != p.DeliveryMode
}

func (s *Service) prepareProduct(supplierID int64, req CreateProductReq) (*Product, error) {
	if err := s.repo.RequireTradingAccess(supplierID, "supplier"); err != nil {
		return nil, err
	}
	if !req.ComplianceAgreed {
		return nil, fmt.Errorf("请先确认算力资源使用规范")
	}
	if err := legal.ValidateVersion(req.ComplianceVersion); err != nil {
		return nil, err
	}
	req = NormalizeProductReq(req)
	if err := ValidateProductReq(req); err != nil {
		return nil, err
	}

	p := &Product{
		SupplierID:       supplierID,
		ProductType:      req.ProductType,
		GpuModel:         strings.TrimSpace(req.GpuModel),
		CardCount:        req.CardCount,
		CpuSpec:          req.CpuSpec,
		MemorySpec:       req.MemorySpec,
		StorageSpec:      req.StorageSpec,
		BandwidthSpec:    req.BandwidthSpec,
		DeliveryMode:     req.DeliveryMode,
		FulfillmentMode:  req.FulfillmentMode,
		PricingMode:      req.PricingMode,
		UnitPrice:        req.UnitPrice,
		PriceNegotiable:  req.PriceNegotiable,
		AvailableHours:   req.AvailableHours,
		Stock:            req.Stock,
		MinOrder:         req.MinOrder,
		MinDuration:      req.MinDuration,
		Region:           req.Region,
		ComplianceAgreed: req.ComplianceAgreed,
		Availability:     req.Availability,
	}
	if req.ProductType == ProductTypeCardRental {
		p.Prices = priceRowsOf(req.Prices)
		if req.Availability == AvailabilityNightWindow {
			p.NightStartMin, p.NightEndMin = req.NightStartMin, req.NightEndMin
		}
		if len(req.CardSplitOptions) > 0 {
			v := FormatCardSplitOptions(req.CardSplitOptions)
			p.CardSplitOptionsRaw = &v
		}
	}
	// 可空字段: 只在有意义时写入, 否则留 NULL, 避免 0/"" 被当成真实值展示。
	if req.MachineCount > 0 {
		v := req.MachineCount
		p.MachineCount = &v
	}
	if strings.TrimSpace(req.TotalPflopsApprox) != "" {
		v := strings.TrimSpace(req.TotalPflopsApprox)
		p.TotalPflopsApprox = &v
	}
	if req.PowerCapacityKw > 0 {
		v := req.PowerCapacityKw
		p.PowerCapacityKw = &v
	}
	if req.RackCount > 0 {
		v := req.RackCount
		p.RackCount = &v
	}

	return p, nil
}

// GetProduct exposes on-shelf products through the market endpoint: active, 以及交易还在进行中的 sold_out
// (订单未走完时买卖双方仍要能打开商品详情; 交易全部走完后隐藏)。下单仍只接受 active(CreateOrder 校验)。
func (s *Service) GetProduct(id int64) (*Product, *CreditScore, error) {
	p, err := s.repo.GetProductByID(id)
	if err != nil {
		return nil, nil, err
	}
	if p.Status == "sold_out" {
		open, err := s.repo.SoldOutProductOpen(id)
		if err != nil {
			return nil, nil, err
		}
		if !open {
			return nil, nil, fmt.Errorf("product not found")
		}
	} else if p.Status != "active" {
		return nil, nil, fmt.Errorf("product not found")
	}
	p.Prices = EnabledPrices(p.Prices) // 市场只展示已启用价格
	credit, _ := s.repo.GetCreditScore(p.SupplierID)
	return p, credit, nil
}

func (s *Service) ListProducts(f ProductFilter) ([]Product, int64, error) {
	f.Normalize()
	if f.ProductType != "" && !validProductTypes[f.ProductType] {
		return nil, 0, fmt.Errorf("商品类型非法: %s", f.ProductType)
	}
	if f.PricingMode != "" {
		if _, ok := maxDurationByPricingMode[f.PricingMode]; !ok {
			return nil, 0, fmt.Errorf("计费模式非法: %s", f.PricingMode)
		}
	}
	if f.DeliveryMode != "" && !validDeliveryModes[f.DeliveryMode] {
		return nil, 0, fmt.Errorf("交付方式非法: %s", f.DeliveryMode)
	}
	if f.PriceMin > 0 && f.PriceMax > 0 && f.PriceMin > f.PriceMax {
		return nil, 0, fmt.Errorf("最低价格不能高于最高价格")
	}
	if len([]rune(f.Query)) > 100 || len([]rune(f.GpuModel)) > 100 ||
		len([]rune(f.Region)) > 100 || len([]rune(f.AvailableHours)) > 100 {
		return nil, 0, fmt.Errorf("搜索条件不能超过 100 个字符")
	}
	list, total, err := s.repo.ListProducts(f)
	if err != nil {
		return nil, 0, err
	}
	for i := range list {
		list[i].Prices = EnabledPrices(list[i].Prices) // 市场只展示已启用价格
	}
	return list, total, nil
}

func (s *Service) GetSupplierProducts(supplierID int64) ([]Product, error) {
	return s.repo.GetProductsBySupplier(supplierID)
}

// ===== C-03 供给方工作台按类型分组 =====

// ProductTypeGroup 单个商品类型的分组结果 + 统计。
type ProductTypeGroup struct {
	ProductType  string    `json:"product_type"`
	Label        string    `json:"label"`
	Count        int       `json:"count"`         // 商品数
	TotalMachine int       `json:"total_machine"` // 总台数
	TotalCard    int       `json:"total_card"`    // 总卡数
	TotalStock   int       `json:"total_stock"`   // 总可售库存
	ActiveCount  int       `json:"active_count"`  // 在售数
	Products     []Product `json:"products"`
}

var productTypeLabels = map[string]string{
	ProductTypeCardRental: "零租(按卡租)",
	ProductTypeOutright:   "零售买断",
	ProductTypeCenter:     "成熟算力中心",
	ProductTypeColocation: "空心机房",
}

// productTypeOrder 固定分组顺序, 保证前端展示稳定。
var productTypeOrder = []string{ProductTypeCardRental, ProductTypeOutright, ProductTypeCenter, ProductTypeColocation}

// GroupProductsByType 纯函数: 按 product_type 分组并统计。四种类型恒定出现(空组返回 0),
// 前端不必自己补空态。
func GroupProductsByType(list []Product) []ProductTypeGroup {
	// 用 map 累积, 最后再按固定顺序物化成切片, 避免持有切片元素指针被 append 扩容打断。
	acc := make(map[string]*ProductTypeGroup, len(productTypeOrder)+2)
	order := make([]string, 0, len(productTypeOrder)+2)
	for _, t := range productTypeOrder {
		acc[t] = &ProductTypeGroup{ProductType: t, Label: productTypeLabels[t], Products: []Product{}}
		order = append(order, t)
	}

	for _, p := range list {
		t := p.ProductType
		if t == "" {
			t = ProductTypeCardRental
		}
		g, ok := acc[t]
		if !ok {
			// 未知类型(理论上被 DB ENUM 挡住)也如实归档, 不静默丢弃数据。
			g = &ProductTypeGroup{ProductType: t, Label: t, Products: []Product{}}
			acc[t] = g
			order = append(order, t)
		}
		g.Count++
		g.TotalStock += p.Stock
		g.TotalCard += p.CardCount
		if p.MachineCount != nil {
			g.TotalMachine += *p.MachineCount
		}
		if p.Status == "active" {
			g.ActiveCount++
		}
		g.Products = append(g.Products, p)
	}

	out := make([]ProductTypeGroup, 0, len(order))
	for _, t := range order {
		out = append(out, *acc[t])
	}
	return out
}

// GetSupplierProductsGrouped 供给方工作台: 按商品类型分组 + 每组统计 (C-03)。
func (s *Service) GetSupplierProductsGrouped(supplierID int64) ([]ProductTypeGroup, error) {
	list, err := s.repo.GetProductsBySupplier(supplierID)
	if err != nil {
		return nil, err
	}
	return GroupProductsByType(list), nil
}

func (s *Service) ApproveProduct(id int64) error {
	p, err := s.repo.GetProductByID(id)
	if err != nil {
		return err
	}
	// 早期发布的买断/算力中心商品没有卡数, 重新上架时也要拦住, 让供给方补全后再审。
	if p.ProductType == ProductTypeOutright || p.ProductType == ProductTypeCenter {
		machines := 0
		if p.MachineCount != nil {
			machines = *p.MachineCount
		}
		if _, err := CardsPerUnit(p.ProductType, p.CardCount, machines); err != nil {
			return fmt.Errorf("商品规格缺少每台卡数, 请驳回让供给方补全后再通过")
		}
	}
	if p.FulfillmentMode == FulfillmentManaged {
		// 审核期间节点可能已探活失败: 通过前按当前节点状态复核一次。
		if err := s.checkManagedSubmit(id, p.GpuModel); err != nil {
			return err
		}
	}
	if err := s.repo.ReviewProduct(id, "active", ""); err != nil {
		return err
	}
	if p.FulfillmentMode == FulfillmentManaged {
		if err := s.managedGate.RefreshManagedStock(id); err != nil {
			// 审核已生效; 库存由下一轮探活(60s)重算兜底, 这里只记录。
			slog.Error("托管商品审核通过后重算库存失败", "product_id", id, "error", err)
		}
	}
	return nil
}

func (s *Service) RejectProduct(id int64, reason string) error {
	reason = strings.TrimSpace(reason)
	if reason == "" || len([]rune(reason)) > 256 {
		return fmt.Errorf("请填写 1–256 字的驳回原因")
	}
	return s.repo.ReviewProduct(id, "draft", reason)
}

func (s *Service) OfflineProduct(id int64) error {
	return s.repo.UpdateProductStatus(id, "offline")
}

// SupplierOfflineProduct 供给方主动下架自己的商品(区别于运营下架的 OfflineProduct)。
func (s *Service) SupplierOfflineProduct(supplierID, id int64) error {
	if supplierID <= 0 {
		return fmt.Errorf("未识别到操作人身份")
	}
	return s.repo.SupplierOfflineProduct(id, supplierID)
}

// ===== Orders (T-015, T-016) =====

type PlaceOrderReq struct {
	ProductID int64 `json:"product_id"`
	Quantity  int   `json:"quantity"`
	Duration  int   `json:"duration"` // 计费周期数: hourly=小时 daily=天 weekly=周 monthly=月; perpetual 忽略并强制为 1
	// PricingMode v1.2: 零租多价格商品选择计费方式; 省略取商品展示主价方式(兼容旧前端)。
	PricingMode string `json:"pricing_mode"`
	// NightStartDate 包夜必填(YYYY-MM-DD, Asia/Shanghai): 首晚窗口开始的日期; duration 为晚数(docs/26 §26.6)。
	NightStartDate    string `json:"night_start_date"`
	ComplianceAgreed  bool   `json:"compliance_agreed"`
	ComplianceVersion string `json:"compliance_version"`
}

// ValidateOrderParams 校验并归一化下单数量与时长。纯函数, 是资金安全的第一道闸门。
// 返回归一化后的 (quantity, duration)。
//
// 修复的历史漏洞:
//  1. Quantity 负数 -> totalFen 为负, 且 DecrProductStock 的 `stock = stock - ?` 配
//     `stock >= ?` 会凭空增加库存并通过校验。
//  2. Duration = 0 -> 总价 0, 白嫖。
//  3. 超大值 -> int64 溢出。
func ValidateOrderParams(p *Product, quantity, duration int) (int, int, error) {
	return validateOrderParams(p, displayQuote(p), quantity, duration, true)
}

// ValidateOrderParamsFor 按指定计费方式的价格(PriceFor 结果)校验下单参数: 最短/最长租期取该方式。
func ValidateOrderParamsFor(p *Product, price PriceQuote, quantity, duration int) (int, int, error) {
	return validateOrderParams(p, price, quantity, duration, true)
}

// ValidateRenewParamsFor 同 ValidateRenewParams, 但按订单快照的计费方式价格校验。
func ValidateRenewParamsFor(p *Product, price PriceQuote, quantity, duration int) (int, int, error) {
	return validateOrderParams(p, price, quantity, duration, false)
}

// displayQuote 商品顶层展示主价, 供不区分计费方式的旧调用方使用。
func displayQuote(p *Product) PriceQuote {
	if p == nil {
		return PriceQuote{}
	}
	return PriceQuote{PricingMode: p.PricingMode, UnitPrice: p.UnitPrice, MinDuration: p.MinDuration}
}

// ValidateRenewParams 校验续租参数。规则与下单完全一致, 但**不校验库存**:
// 续租是在买家已持有的同一批卡上延长租期, 不再占用新库存。
// (下单时库存已扣减, 若此处再校验, 会出现"卡已卖光 -> 老客户无法续租"的错误拒绝。)
func ValidateRenewParams(p *Product, quantity, duration int) (int, int, error) {
	return validateOrderParams(p, displayQuote(p), quantity, duration, false)
}

func validateOrderParams(p *Product, price PriceQuote, quantity, duration int, checkStock bool) (int, int, error) {
	if p == nil {
		return 0, 0, fmt.Errorf("product not found")
	}

	// 面议商品禁止在线下单。
	if p.PriceNegotiable || p.ProductType == ProductTypeColocation {
		return 0, 0, fmt.Errorf("该商品为面议商品，请通过询价联系")
	}
	if price.UnitPrice <= 0 {
		return 0, 0, fmt.Errorf("该商品未设置有效单价，暂不支持在线下单")
	}

	if opts := p.SplitOptions(); opts != nil {
		// 托管分卡商品: 可选卡数集合代替起订量(docs/26 §26.5.1/§26.7); 能否成交以同机卡槽预留为准,
		// 不按派生库存 stock 预判(stock 是全商品空闲卡合计, 不代表单机余量)。
		// 整机卡数(max_free_per_node)始终可选: 不支持磁盘配额的节点只能整机出租, 其卡数可能不在平台分卡集合内。
		whole := p.MaxFreePerNode != nil && *p.MaxFreePerNode > 0 && quantity == *p.MaxFreePerNode
		if !whole && !containsInt(opts, quantity) {
			return 0, 0, fmt.Errorf("所选卡数 %d 不在该商品可选卡数 %s 内", quantity, FormatCardSplitOptions(opts))
		}
	} else {
		minOrder := p.MinOrder
		if minOrder < 1 {
			minOrder = 1
		}
		if quantity < minOrder {
			return 0, 0, fmt.Errorf("购买数量不能少于起订量 %d", minOrder)
		}
		if quantity > MaxOrderQuantity {
			return 0, 0, fmt.Errorf("购买数量超出上限 %d", MaxOrderQuantity)
		}
		if p.Stock > 0 && checkStock && quantity > p.Stock {
			return 0, 0, errInsufficientStock
		}
	}

	// 买断/永久使用权: 时长概念不存在, 强制归一为 1, 忽略客户端传值。
	if price.PricingMode == PricingPerpetual {
		return quantity, 1, nil
	}

	unit := DurationUnit(price.PricingMode)
	minDuration := price.MinDuration
	if minDuration < 1 {
		minDuration = 1
	}
	if duration < minDuration {
		return 0, 0, fmt.Errorf("租期不能少于最短租期 %d%s", minDuration, unit)
	}
	maxDuration := MaxDurationFor(price.PricingMode)
	if duration > maxDuration {
		return 0, 0, fmt.Errorf("租期超出上限 %d%s", maxDuration, unit)
	}
	return quantity, duration, nil
}

// CalcOrderAmount 计算订单总额与平台佣金(单位: 分)。全程 int64, 每步乘法都做溢出检查。
func CalcOrderAmount(unitPriceFen int64, quantity, duration int, feeRateBp int64) (totalFen int64, feeFen int64, err error) {
	if unitPriceFen <= 0 {
		return 0, 0, fmt.Errorf("单价必须大于 0")
	}
	if quantity <= 0 {
		return 0, 0, fmt.Errorf("购买数量必须大于 0")
	}
	if duration <= 0 {
		return 0, 0, fmt.Errorf("租期必须大于 0")
	}

	q := int64(quantity)
	d := int64(duration)

	step := unitPriceFen * q
	if step/unitPriceFen != q {
		return 0, 0, fmt.Errorf("订单金额计算溢出，请减少购买数量")
	}
	total := step * d
	if total/step != d {
		return 0, 0, fmt.Errorf("订单金额计算溢出，请缩短租期")
	}
	if total <= 0 {
		return 0, 0, fmt.Errorf("订单金额必须大于 0")
	}
	if total > MaxOrderTotalFen {
		return 0, 0, fmt.Errorf("订单金额超出单笔上限(100 亿元)，请拆单或联系商务")
	}

	fee := total / 10000 * feeRateBp
	// total/10000 的余数部分单独算, 保证佣金结果与 total*rate/10000 一致又不溢出。
	fee += (total % 10000) * feeRateBp / 10000
	if fee < 0 || fee > total {
		return 0, 0, fmt.Errorf("平台佣金计算异常")
	}
	return total, fee, nil
}

func (s *Service) PlaceOrder(buyerID int64, req PlaceOrderReq) (*Order, error) {
	if err := s.repo.RequireTradingAccess(buyerID, "buyer"); err != nil {
		return nil, err
	}
	if !req.ComplianceAgreed {
		return nil, fmt.Errorf("请先确认算力资源使用规范")
	}
	if err := legal.ValidateVersion(req.ComplianceVersion); err != nil {
		return nil, err
	}
	p, err := s.repo.GetProductByID(req.ProductID)
	if err != nil {
		return nil, fmt.Errorf("product not found")
	}
	if p.Status != "active" {
		return nil, fmt.Errorf("product not available")
	}
	if err := requireUnexpiredQualifications(s.db, p.SupplierID); err != nil {
		return nil, err
	}
	// 节点探活联动: 供应方节点全部离线的商品拦截下单, 避免收了钱交付不出资源。
	// unknown(未接入探活)不拦截, 存量商品不受影响。
	if p.Health == "offline" {
		return nil, fmt.Errorf("供应方算力节点已全部离线, 该商品暂不可下单")
	}
	// 托管商品: fleet 未启用 → 40001; 租约钩子未接入 → 50000, 不走人工交付路径。
	// 托管订单不扣 products.stock(派生库存由 fleet 按卡槽重算), 改为同事务预留同机卡槽(docs/26 §26.5.2)。
	managed := p.FulfillmentMode == FulfillmentManaged
	if managed {
		if s.managedGate == nil {
			return nil, ErrManagedDisabled
		}
		if !s.leaseWired() {
			return nil, errManagedLeaseNotWired
		}
	}

	// 参数与价格的预校验(事务外, 失败不占用交易配置锁); 事务内以锁定的费率按同一纯函数重算。
	pre, err := QuoteOrder(p, req.PricingMode, req.Quantity, req.Duration, 0)
	if err != nil {
		return nil, err
	}
	// 包夜: 起始夜晚必填并校验可订范围(当晚截止为窗口开始后 2 小时, Q-36), 窗口与起始夜晚快照进订单。
	var nightStart *time.Time
	var nightWin NightWindow
	if pre.Price.PricingMode == PricingNightly {
		if nightWin, err = NightOrderWindow(p); err != nil {
			return nil, err
		}
		d, err := ParseNightStartDate(strings.TrimSpace(req.NightStartDate), pre.Duration, nightWin, time.Now())
		if err != nil {
			return nil, err
		}
		nightStart = &d
	} else if strings.TrimSpace(req.NightStartDate) != "" {
		return nil, errcode.New(errcode.ParamInvalid, "night_start_date 仅适用于包夜计费")
	}
	tx, err := s.beginManagedAware(managed)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	policy, err := trading.LockConfig(tx)
	if err != nil {
		return nil, err
	}
	if !policy.TradingEnabled {
		return nil, trading.ErrDisabled
	}
	quote, err := QuoteOrder(p, req.PricingMode, req.Quantity, req.Duration, int64(policy.FeeRate))
	if err != nil {
		return nil, err
	}
	price, qty, dur := quote.Price, quote.Quantity, quote.Duration
	totalFen, feeFen := quote.TotalAmount, quote.PlatformFee

	expires := time.Now().Add(15 * time.Minute)
	orderNo := "ORD" + time.Now().Format("20060102150405") + uuid.New().String()[:6]

	o := &Order{
		OrderNo:          orderNo,
		BuyerID:          buyerID,
		ProductID:        req.ProductID,
		Quantity:         qty,
		StockReserved:    &qty,
		Duration:         dur,
		PricingMode:      &price.PricingMode, // 计费方式快照: 续租/租期换算只认它, 不随商品改价漂移
		UnitPrice:        price.UnitPrice,
		TotalAmount:      totalFen,
		PlatformFee:      feeFen,
		Status:           "pending_payment",
		PaymentExpires:   &expires,
		ComplianceAgreed: req.ComplianceAgreed,
	}
	if nightStart != nil {
		if price.PricingMode != PricingNightly {
			return nil, fmt.Errorf("商品计费方式已变化, 请刷新后重新下单")
		}
		startMin, endMin := nightWin.StartMin, nightWin.EndMin
		o.NightStartDate, o.NightStartMin, o.NightEndMin = nightStart, &startMin, &endMin
	}

	if managed {
		zero := 0
		o.StockReserved, o.FulfillmentMode = &zero, FulfillmentManaged
	} else if err := s.repo.DecrProductStock(tx, p.ID, qty); err != nil {
		return nil, errInsufficientStock
	}
	if err := s.repo.CreateOrderTx(tx, o); err != nil {
		return nil, err
	}
	if managed {
		if err := s.leaseHooks.ReserveTx(tx, o, p); err != nil {
			return nil, err
		}
	}
	if err := legal.Record(tx, buyerID, legal.Acceptance{Document: "resource-usage-rules", Version: req.ComplianceVersion}, "order", orderNo); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	// REQ-H-010: 下单成功存证。
	s.attest("order", orderNo, func() (any, error) { return s.BuildOrderAttestPayload(orderNo) })
	return o, nil
}

func (s *Service) GetOrder(orderNo string) (*Order, error) {
	o, err := s.repo.GetOrderByNo(orderNo)
	if err != nil {
		return nil, err
	}
	if o == nil {
		return nil, fmt.Errorf("order not found")
	}
	return o, nil
}

func (s *Service) GetOrderByID(id int64) (*Order, error) {
	return s.repo.GetOrderByID(id)
}

// CanAccessOrder 判断某用户是否有权查看该订单: 买家本人 / 商品所属供给方 / 运营。
func (s *Service) CanAccessOrder(userID int64, o *Order, isAdmin bool) (bool, error) {
	if o == nil {
		return false, fmt.Errorf("order not found")
	}
	if isAdmin || o.BuyerID == userID {
		return true, nil
	}
	p, err := s.repo.GetProductByID(o.ProductID)
	if err != nil {
		return false, err
	}
	return p.SupplierID == userID, nil
}

// CompleteOrder 订单完成并归还余量 (REQ-A-043)。
func (s *Service) CompleteOrder(orderNo string) error {
	_, err := s.releaseStock(orderNo, stockHoldingStatuses, "completed")
	return err
}

// CancelOrder 取消订单并吊销访问凭证 (C-06), 同时归还余量 (REQ-A-012)。
func (s *Service) CancelOrder(orderNo string) error {
	// 仅从「未消耗资源」的状态取消才归还库存。
	released, err := s.releaseStock(orderNo, stockHoldingStatuses, "cancelled")
	if err != nil {
		return err
	}
	if released {
		s.notifyOrderEvent(orderNo, "订单已取消", fmt.Sprintf("您的订单 %s 已取消, 占用资源已释放。", orderNo))
	}
	return nil
}

// FreezeOrder 冻结订单(风控/违规)。冻结意味着买家不应再访问算力,
// 因此必须同步吊销访问凭证 —— 与 C-06「订单到期/退款/冻结 → 凭证自动失效」一致。
func (s *Service) FreezeOrder(orderNo string) error {
	managed, err := s.orderIsManaged(orderNo)
	if err != nil {
		return err
	}
	tx, err := s.beginManagedAware(managed)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	before, err := s.FreezeOrderTx(tx, orderNo)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if before != "frozen" {
		s.AttestOrderFreeze(orderNo)
	}
	return nil
}

// FreezeOrderTx lets alert resolution share the order and credential transaction.
func (s *Service) FreezeOrderTx(tx *sqlx.Tx, orderNo string) (string, error) {
	order, _, renewal, err := s.repo.LockOrderFamilyTx(tx, orderNo)
	if err != nil {
		return "", err
	}
	if order == nil {
		return "", fmt.Errorf("order not found")
	}
	switch order.Status {
	case "pending_payment", "paid", "provisioning", "active", "frozen":
	default:
		return "", fmt.Errorf("order not active")
	}
	if err := s.repo.UpdateOrderStatusTx(tx, orderNo, "frozen"); err != nil {
		return "", err
	}
	if renewal == nil {
		if err := s.cancelPendingRenewalsTx(tx, order.ID); err != nil {
			return "", err
		}
	}
	if order.FulfillmentMode == FulfillmentManaged && order.Status != "frozen" {
		// 托管: 租约 suspended + 断开会话(T-088)。fleet 未接入时订单冻结与凭证吊销照常生效, 只记告警。
		if s.leaseHooks.FreezeTx == nil {
			slog.Warn("托管订单冻结: 租约钩子未接入, 未暂停租约", "order_no", orderNo)
		} else if err := s.leaseHooks.FreezeTx(tx, order); err != nil {
			return "", err
		}
	}
	return order.Status, s.repo.RevokeAccessByOrderTx(tx, order.ID)
}

// Call after a new freeze commits; retries must not emit another attestation.
func (s *Service) AttestOrderFreeze(orderNo string) {
	s.attest("violation", orderNo, func() (any, error) {
		return blockchain.ViolationPayload{TargetNo: orderNo, Violation: "order_frozen", Conclusion: "risk_freeze"}, nil
	})
}

func (s *Service) ListBuyerOrders(f OrderListFilter) ([]BuyerOrder, int64, error) {
	list, total, err := s.repo.ListBuyerOrders(f)
	// 信息隔离: 买家只看脱敏后的供给方名称(北京***有限公司), 全名仅供给方本人与运营可见。
	for i := range list {
		list[i].SupplierName = MaskCompanyName(list[i].SupplierName)
	}
	return list, total, err
}

func (s *Service) GetBuyerOrderDetail(buyerID int64, orderNo string) (*BuyerOrderDetail, error) {
	buyerOrder, err := s.repo.GetBuyerOrderByNo(buyerID, orderNo)
	if err != nil {
		return nil, err
	}
	if buyerOrder == nil {
		return nil, fmt.Errorf("order not found")
	}

	product, err := s.repo.GetProductByID(buyerOrder.ProductID)
	if err != nil {
		return nil, err
	}
	delivery, err := s.repo.GetDeliveryByOrder(buyerOrder.ID)
	if err != nil {
		return nil, err
	}
	credit, err := s.repo.FindCreditScore(product.SupplierID)
	if err != nil {
		return nil, err
	}

	order := buyerOrder.Order
	// 订单计费方式只认快照(CR M1), 不回退商品当前展示方式; 最短租期取该方式的价格行,
	// 续租探测与展示都按它。快照缺失属数据异常: 展示为空, 续租报价返回 50000, can_renew=false。
	orderMode := buyerOrder.PricingMode
	orderMinDuration := max(1, product.MinDuration)
	if orderMode != "" {
		if price, err := PriceFor(product, orderMode); err == nil {
			orderMinDuration = price.MinDuration
		}
	}
	detail := &BuyerOrderDetail{
		Order: BuyerOrderDetailOrder{
			OrderNo: order.OrderNo, Status: order.Status, Quantity: order.Quantity, Duration: order.Duration,
			UnitPrice: order.UnitPrice, TotalAmount: order.TotalAmount, PlatformFee: order.PlatformFee,
			PaymentExpiresAt: order.PaymentExpires, LeaseStartAt: order.LeaseStart, LeaseEndAt: order.LeaseEnd,
			ComplianceAgreed: order.ComplianceAgreed, CreatedAt: order.CreatedAt, UpdatedAt: order.UpdatedAt,
			FulfillmentMode: fulfillmentOrManual(order.FulfillmentMode), PricingMode: orderMode,
			NightStartDate: order.NightStartDate, NightStartMin: order.NightStartMin, NightEndMin: order.NightEndMin,
		},
		Product: BuyerOrderDetailProduct{
			ID: product.ID, ProductType: product.ProductType, GPUModel: product.GpuModel, MinDuration: orderMinDuration,
			CardCount: product.CardCount, MachineCount: product.MachineCount, TotalPflopsApprox: product.TotalPflopsApprox,
			PowerCapacityKW: product.PowerCapacityKw, RackCount: product.RackCount, CPUSpec: product.CpuSpec,
			MemorySpec: product.MemorySpec, StorageSpec: product.StorageSpec, BandwidthSpec: product.BandwidthSpec,
			DeliveryMode: product.DeliveryMode, PricingMode: orderMode, Region: product.Region,
			SelfOperated: product.SelfOperated,
		},
		Supplier: BuyerOrderDetailSupplier{
			// 信息隔离: 买家视角一律脱敏。
			Name: MaskCompanyName(buyerOrder.SupplierName), SelfOperated: product.SelfOperated,
		},
		Actions: buyerOrderActions(&order, product, delivery),
	}
	if credit != nil {
		detail.Supplier.Credit = &SupplierCredit{
			FulfillRate: credit.FulfillRate, SLARate: credit.SlaRate, ViolationCount: credit.ViolationCount,
			TotalOrders: credit.TotalOrders, UpdatedAt: credit.UpdatedAt,
		}
	}
	if delivery != nil {
		detail.Delivery = &BuyerOrderDeliveryView{
			AccessStatus: delivery.AccessStatus, AccessExpiresAt: delivery.AccessExpiresAt, RevokedAt: delivery.RevokedAt,
			ConfirmedByBuyer: delivery.ConfirmedByBuyer, BuyerConfirmedAt: delivery.BuyerConfirmedAt,
			CreatedAt: delivery.CreatedAt,
		}
	}
	renewal, err := GetRenewal(s.db, orderNo)
	if err != nil {
		return nil, err
	}
	detail.Renewal = renewal
	if renewal != nil {
		detail.Order.ParentOrderNo = renewal.ParentOrderNo
		detail.Product.PricingMode = renewal.PricingMode
		parent, err := s.repo.GetOrderByID(renewal.ParentID)
		if err != nil {
			return nil, err
		}
		detail.Actions.CanRefund = order.Status == "completed" && unusedRenewal(parent, renewal)
	} else {
		lease, pricingMode, err := s.currentLeaseOrder(s.db, &order, orderMode)
		if err != nil {
			return nil, err
		}
		if lease.ID != order.ID {
			detail.CurrentLease = &CurrentLease{OrderNo: lease.OrderNo, Duration: lease.Duration, PricingMode: pricingMode}
			detail.Actions.CanRefund = false
		}
		var pending []string
		if err := s.db.Select(&pending, `SELECT o.order_no FROM order_renewals r JOIN orders o ON o.id=r.order_id WHERE r.parent_order_id=? AND o.status='pending_payment' ORDER BY o.id LIMIT 1`, order.ID); err != nil {
			return nil, err
		}
		if len(pending) > 0 {
			detail.PendingRenewalOrderNo = pending[0]
		}
		if len(pending) == 0 {
			_, err := s.GetRenewalQuote(buyerID, orderNo, orderMinDuration)
			detail.Actions.CanRenew = err == nil
		}
	}
	return detail, nil
}

// buyerCanRequestRefund 买家可自助申请退款的订单: 已付款待交付、待确认, 以及使用中的租赁订单。
// 买断(永久使用权)订单确认验收即交易完成, 之后的争议走工单由运营处理, 不再提供自助退款入口。
func buyerCanRequestRefund(o *Order) bool {
	switch o.Status {
	case "paid", "provisioning":
		return true
	case "active":
		return o.PricingMode == nil || *o.PricingMode != PricingPerpetual
	}
	return false
}

// AutoConfirmAfter 人工交付订单: 供给方提交交付后买家超过该时长未确认, 系统自动确认签收/验收。
const AutoConfirmAfter = 7 * 24 * time.Hour

func buyerOrderActions(order *Order, product *Product, delivery *OrderDelivery) BuyerOrderActions {
	if order == nil || product == nil {
		return BuyerOrderActions{}
	}
	return BuyerOrderActions{
		CanConfirm: order.Status == "provisioning" && delivery != nil &&
			delivery.AccessStatus == AccessStatusGenerated && !delivery.ConfirmedByBuyer,
		CanRenew:  false,
		CanRefund: buyerCanRequestRefund(order),
		CanViewCredential: delivery != nil && delivery.AccessValueEncrypted != "" &&
			(delivery.AccessStatus == AccessStatusGenerated || delivery.AccessStatus == AccessStatusDelivered),
	}
}

func (s *Service) SeedBuyerOrders(buyerID int64) ([]SeededBuyerOrder, error) {
	var products []Product
	if err := s.db.Select(&products, "SELECT "+productColumns+" FROM products WHERE status='active' AND unit_price>0 ORDER BY id LIMIT 4"); err != nil {
		return nil, err
	}
	if len(products) == 0 {
		return nil, fmt.Errorf("no active products available for buyer fixtures")
	}

	policy, err := trading.ReadConfig(s.db)
	if err != nil {
		return nil, err
	}
	statuses := []string{"pending_payment", "paid", "active", "completed"}
	now := time.Now().UTC().Truncate(time.Second)
	tx, err := s.db.Beginx()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	seeded := make([]SeededBuyerOrder, 0, len(statuses))
	for i, status := range statuses {
		product := products[i%len(products)]
		duration := 1
		if product.PricingMode == PricingHourly {
			duration = 24
		}
		orderNo := fmt.Sprintf("ORDDEV%010d%02d", buyerID, i+1)
		createdAt := now.Add(-time.Duration(len(statuses)-i) * 24 * time.Hour)
		var paymentExpiresAt, leaseStartAt, leaseEndAt *time.Time
		if status == "pending_payment" {
			expires := now.Add(15 * time.Minute)
			paymentExpiresAt = &expires
		}
		if status == "active" || status == "completed" {
			start := createdAt.Add(time.Hour)
			end, err := LeaseEndAt(start, product.PricingMode, duration, NightWindowOf(&product))
			if err != nil {
				return nil, err
			}
			leaseStartAt = &start
			if !end.IsZero() {
				leaseEndAt = &end
			}
		}
		total := product.UnitPrice * int64(duration)
		platformFee := total * int64(policy.FeeRate) / 10000
		_, err := tx.Exec(`INSERT INTO orders
			(order_no,buyer_id,product_id,quantity,duration,pricing_mode,unit_price,total_amount,platform_fee,status,
			 payment_expires_at,lease_start_at,lease_end_at,compliance_agreed,created_at,updated_at,stock_reserved)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,1,?,?,0)
			ON DUPLICATE KEY UPDATE buyer_id=VALUES(buyer_id),product_id=VALUES(product_id),quantity=VALUES(quantity),
			duration=VALUES(duration),pricing_mode=VALUES(pricing_mode),unit_price=VALUES(unit_price),total_amount=VALUES(total_amount),
			platform_fee=VALUES(platform_fee),status=VALUES(status),payment_expires_at=VALUES(payment_expires_at),
			lease_start_at=VALUES(lease_start_at),lease_end_at=VALUES(lease_end_at),compliance_agreed=1,updated_at=VALUES(updated_at)`,
			orderNo, buyerID, product.ID, 1, duration, product.PricingMode, product.UnitPrice, total, platformFee, status,
			paymentExpiresAt, leaseStartAt, leaseEndAt, createdAt, now)
		if err != nil {
			return nil, err
		}
		seeded = append(seeded, SeededBuyerOrder{OrderNo: orderNo, Status: status})
	}
	return seeded, tx.Commit()
}

func (s *Service) ListSupplierOrders(supplierID int64, status string, page, pageSize int) ([]SupplierOrder, int64, map[string]int64, error) {
	list, total, counts, err := s.repo.ListSupplierOrders(supplierID, status, page, pageSize)
	if err != nil {
		return nil, 0, nil, err
	}
	// ponytail: one lease lookup per row (20 by default); use a bulk join if larger pages become common.
	for i := range list {
		list[i].SettleReadyAt = list[i].Order.SettleReadyAt
		lease, mode, err := s.currentLeaseOrder(s.db, &list[i].Order, list[i].PricingMode)
		if err != nil {
			return nil, 0, nil, err
		}
		if lease.ID != list[i].ID {
			list[i].CurrentLease = &CurrentLease{OrderNo: lease.OrderNo, Duration: lease.Duration, PricingMode: mode}
		}
	}
	return list, total, counts, nil
}

// ===== Delivery + 访问凭证 (T-017, C-06) =====

// DeliverInfo 供给方回填的交付信息。整体加密后存 credential_encrypted, 绝不落明文。
type DeliverInfo struct {
	IpAddress      string `json:"ip_address"`
	SshPort        int    `json:"ssh_port"`
	Username       string `json:"username"`
	Password       string `json:"password"`
	CredentialNote string `json:"credential_note"`
}

// validateDeliverInfo 交付信息按订单类型校验: 租赁交付的是机器, 必须有实例地址; 买断(永久使用权)交付的是
// 设备本身, 没有"登录信息"可言, 必须写明交割说明(物流/上门交接方式、设备序列号、联系人等)。
func validateDeliverInfo(info DeliverInfo, pricingMode string) error {
	if pricingMode == PricingPerpetual {
		if strings.TrimSpace(info.CredentialNote) == "" {
			return fmt.Errorf("买断订单请填写交割说明(交付方式、设备序列号、联系人等)")
		}
		return nil
	}
	if strings.TrimSpace(info.IpAddress) == "" {
		return fmt.Errorf("请填写实例 IP 地址")
	}
	return nil
}

// AccessCredential 返回给调用方的访问凭证视图。Value 是否脱敏由调用入口决定。
type AccessCredential struct {
	AccessKey   string     `json:"access_key"`
	AccessValue string     `json:"access_value"`
	Status      string     `json:"access_status"`
	ExpiresAt   *time.Time `json:"access_expires_at"`
	RevokedAt   *time.Time `json:"revoked_at"`
	Masked      bool       `json:"masked"`
	// Delivery 供给方回填的交付信息(实例地址/账号/密码/说明), 仅在 reveal(留审计)时解密下发。
	Delivery *DeliverInfo `json:"delivery,omitempty"`
}

// GenerateAccessKey 生成访问凭证标识: "ak-" + 32 位随机 hex。使用 crypto/rand。
func GenerateAccessKey() (string, error) {
	h, err := crypto.RandomHex(accessKeyRandLen)
	if err != nil {
		return "", err
	}
	return AccessKeyPrefix + h, nil
}

// GenerateAccessValue 生成 48 位随机 hex 的访问凭证明文。使用 crypto/rand。
func GenerateAccessValue() (string, error) {
	return crypto.RandomHex(accessValRandLen)
}

// IsValidAccessKey 校验 access_key 格式: "ak-" + 32 位小写 hex。
func IsValidAccessKey(k string) bool {
	if !strings.HasPrefix(k, AccessKeyPrefix) {
		return false
	}
	body := k[len(AccessKeyPrefix):]
	if len(body) != accessKeyRandLen*2 {
		return false
	}
	for i := 0; i < len(body); i++ {
		c := body[i]
		if !(c >= '0' && c <= '9') && !(c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// MaskAccessValue 脱敏: 只保留前 4 后 4, 中间固定打码。
// 长度不足 8 时全部打码, 避免短串泄露全部内容。
func MaskAccessValue(v string) string {
	if v == "" {
		return ""
	}
	if len(v) <= 8 {
		return strings.Repeat("*", len(v))
	}
	return v[:4] + "********" + v[len(v)-4:]
}

// Deliver 保留原签名以兼容既有调用: 只带 IP 的极简交付。
// 注意: 交付信息同样走加密存储, 未配置密钥时返回明确错误。
func (s *Service) Deliver(orderNo string, ipAddress string) error {
	_, err := s.DeliverWithAccess(0, orderNo, DeliverInfo{IpAddress: ipAddress}, true)
	return err
}

// DeliverWithAccess 供给方回填交付信息 -> 平台生成访问凭证 -> 加密存储 (C-06)。
// skipOwnerCheck 仅供内部/兼容调用; 对外必须传 false 并带真实 supplierID。
// 未配置加密密钥时返回 crypto.ErrKeyNotConfigured, 不做任何明文降级。
func (s *Service) DeliverWithAccess(supplierID int64, orderNo string, info DeliverInfo, skipOwnerCheck bool) (*AccessCredential, error) {
	if len(s.credentialKey) == 0 {
		return nil, crypto.ErrKeyNotConfigured
	}

	tx, err := s.db.Beginx()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	o, _, renewal, err := s.repo.LockOrderFamilyTx(tx, orderNo)
	if renewal != nil {
		return nil, ErrRenewalConflict
	}
	if err != nil {
		return nil, err
	}
	if o == nil {
		return nil, fmt.Errorf("order not found")
	}

	p, err := s.repo.GetProductByID(o.ProductID)
	if err != nil {
		return nil, err
	}
	if !skipOwnerCheck && p.SupplierID != supplierID {
		return nil, fmt.Errorf("无权操作该订单: 商品不属于当前供给方")
	}
	if o.Status != "paid" && o.Status != "provisioning" {
		return nil, fmt.Errorf("invalid status transition")
	}
	if !skipOwnerCheck {
		mode, err := OrderPricingMode(o)
		if err != nil {
			return nil, err
		}
		if err := validateDeliverInfo(info, mode); err != nil {
			return nil, err
		}
	}

	infoJSON, err := json.Marshal(info)
	if err != nil {
		return nil, err
	}
	credEnc, err := crypto.Encrypt(string(infoJSON), s.credentialKey)
	if err != nil {
		return nil, err
	}

	accessKey, err := GenerateAccessKey()
	if err != nil {
		return nil, err
	}
	accessVal, err := GenerateAccessValue()
	if err != nil {
		return nil, err
	}
	accessEnc, err := crypto.Encrypt(accessVal, s.credentialKey)
	if err != nil {
		return nil, err
	}

	// 永久使用权无到期时间; 其余按租期换算, 到期后由 RevokeExpiredAccess 吊销。
	// duration 是计费周期数, 必须走 LeaseEndAt 换算, 否则 monthly 订单的凭证会在几小时后就失效。
	orderMode, err := OrderPricingMode(o)
	if err != nil {
		return nil, err
	}
	leaseOrder, pricingMode, err := s.currentLeaseOrder(tx, o, orderMode)
	if err != nil {
		return nil, err
	}
	var expiresAt *time.Time
	if pricingMode != PricingPerpetual {
		e, err := LeaseEndAt(time.Now(), pricingMode, leaseOrder.Duration, OrderNightWindow(o))
		if err != nil {
			return nil, err
		}
		expiresAt = &e
	}

	d := &OrderDelivery{
		OrderID:              o.ID,
		CredentialEncrypted:  credEnc,
		AccessKey:            accessKey,
		AccessValueEncrypted: accessEnc,
		AccessStatus:         AccessStatusGenerated,
		AccessExpiresAt:      expiresAt,
	}
	if err := s.repo.SaveDeliveryWithAccessTx(tx, d); err != nil {
		return nil, err
	}
	if err := s.repo.UpdateOrderStatusTx(tx, orderNo, "provisioning"); err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	deliveredMsg := fmt.Sprintf("您的订单 %s 已交付并生成访问凭证, 请前往订单详情确认签收; 7 天内未确认将自动确认。", orderNo)
	if pricingMode == PricingPerpetual {
		deliveredMsg = fmt.Sprintf("您的买断订单 %s 供给方已提交交割信息, 请前往订单详情查看并在收到设备后确认验收; 7 天内未确认将自动确认, 有问题请及时申请退款或提交工单。", orderNo)
	}
	s.notify(o.BuyerID, "订单已交付", deliveredMsg, "/console/buyer/orders/"+orderNo)

	// 回给供给方的也是脱敏值: 明文只在买家 reveal 时下发并留审计。
	return &AccessCredential{
		AccessKey: accessKey, AccessValue: MaskAccessValue(accessVal),
		Status: AccessStatusGenerated, ExpiresAt: expiresAt, Masked: true,
	}, nil
}

const (
	errOrderNotConfirmable    = "订单当前状态不可确认签收"
	errDeliveryNotConfirmable = "订单尚未生成可签收的交付凭证"
)

func validateDeliveryConfirmation(o *Order, d *OrderDelivery, buyerID int64) error {
	if o == nil {
		return fmt.Errorf("order not found")
	}
	if o.BuyerID != buyerID {
		return fmt.Errorf("无权操作该订单: 订单不属于当前买家")
	}
	if o.Status != "provisioning" {
		return fmt.Errorf(errOrderNotConfirmable)
	}
	if d == nil || d.AccessStatus != AccessStatusGenerated || d.ConfirmedByBuyer {
		return fmt.Errorf(errDeliveryNotConfirmable)
	}
	return nil
}

// ConfirmDelivery 仅允许订单本人签收已生成凭证的 provisioning 订单。
// 两次状态更新在同一事务内并带条件，防止并发退款/改单后又被覆盖为 active。
func (s *Service) ConfirmDelivery(buyerID int64, orderNo string) error {
	tx, err := s.db.Beginx()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	o, _, renewal, err := s.repo.LockOrderFamilyTx(tx, orderNo)
	if renewal != nil {
		return ErrRenewalConflict
	}
	if err != nil {
		return err
	}
	if o == nil {
		return fmt.Errorf("order not found")
	}
	d, err := s.repo.GetDeliveryByOrder(o.ID)
	if err != nil {
		return err
	}
	if err := validateDeliveryConfirmation(o, d, buyerID); err != nil {
		return err
	}
	p, err := s.repo.GetProductByID(o.ProductID)
	if err != nil || p == nil {
		return fmt.Errorf("product not found")
	}

	orderMode, err := OrderPricingMode(o)
	if err != nil {
		return err
	}
	leaseOrder, pricingMode, err := s.currentLeaseOrder(tx, o, orderMode)
	if err != nil {
		return err
	}
	now := time.Now().Truncate(time.Second)
	var leaseEnd interface{}
	if pricingMode != PricingPerpetual {
		end, err := LeaseEndAt(now, pricingMode, leaseOrder.Duration, OrderNightWindow(o))
		if err != nil {
			return err
		}
		leaseEnd = end
	}

	result, err := tx.Exec(`UPDATE order_deliveries d
		JOIN orders o ON o.id=d.order_id
		SET d.confirmed_by_buyer=1, d.buyer_confirmed_at=?, d.access_status='delivered', d.access_expires_at=?
		WHERE d.order_id=? AND d.access_status='generated' AND d.confirmed_by_buyer=0
		AND o.buyer_id=? AND o.status='provisioning'`, now, leaseEnd, o.ID, buyerID)
	if err != nil {
		return err
	}
	if changed, err := result.RowsAffected(); err != nil || changed != 1 {
		if err != nil {
			return err
		}
		return fmt.Errorf(errDeliveryNotConfirmable)
	}

	result, err = tx.Exec(`UPDATE orders SET status='active', lease_start_at=?, lease_end_at=?
		WHERE id=? AND buyer_id=? AND status='provisioning'`, now, leaseEnd, o.ID, buyerID)
	if err != nil {
		return err
	}
	if changed, err := result.RowsAffected(); err != nil || changed != 1 {
		if err != nil {
			return err
		}
		return fmt.Errorf(errOrderNotConfirmable)
	}
	if leaseOrder.ID != o.ID {
		if _, err := tx.Exec("UPDATE orders SET lease_start_at=?,lease_end_at=? WHERE id=?", now, leaseEnd, leaseOrder.ID); err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE order_renewals SET confirmed_at=? WHERE order_id=?", now, leaseOrder.ID); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	// REQ-H-011: 买家签收后存证交付确认。买家/机房签名并入待 T-061, 当前平台见证签名。
	s.attest("delivery", leaseOrder.OrderNo, func() (any, error) { return s.BuildDeliveryAttestPayload(leaseOrder.OrderNo) })
	return nil
}

func (s *Service) GetDelivery(orderID int64) (*OrderDelivery, error) {
	return s.repo.GetDeliveryByOrder(orderID)
}

// GetAccessCredentialMasked 买家/供给方查看访问凭证, 明文一律脱敏 (C-06)。
func (s *Service) GetAccessCredentialMasked(userID int64, orderNo string) (*AccessCredential, error) {
	o, d, err := s.loadOrderAccess(userID, orderNo)
	if err != nil {
		return nil, err
	}
	_ = o

	ac := &AccessCredential{
		AccessKey: d.AccessKey, Status: d.AccessStatus,
		ExpiresAt: d.AccessExpiresAt, RevokedAt: d.RevokedAt, Masked: true,
	}
	if d.AccessValueEncrypted == "" {
		return ac, nil
	}
	// 脱敏也需要先解密才知道明文长度与首尾; 密钥未配置时如实报错, 不返回假数据。
	plain, err := crypto.Decrypt(d.AccessValueEncrypted, s.credentialKey)
	if err != nil {
		return nil, err
	}
	ac.AccessValue = MaskAccessValue(plain)
	return ac, nil
}

// RevealAccessCredential 返回完整访问凭证明文, 必须写 audit_logs (C-06)。
func (s *Service) RevealAccessCredential(userID int64, orderNo, ip string) (*AccessCredential, error) {
	o, d, err := s.loadOrderAccess(userID, orderNo)
	if err != nil {
		return nil, err
	}

	if d.AccessStatus == AccessStatusRevoked {
		return nil, fmt.Errorf("访问凭证已吊销，无法查看")
	}
	if d.AccessStatus == AccessStatusNone || d.AccessValueEncrypted == "" {
		return nil, fmt.Errorf("访问凭证尚未生成，请等待供给方完成交付")
	}
	if d.AccessExpiresAt != nil && d.AccessExpiresAt.Before(time.Now()) {
		return nil, fmt.Errorf("访问凭证已过期，请联系供给方或申请续期")
	}

	plain, err := crypto.Decrypt(d.AccessValueEncrypted, s.credentialKey)
	if err != nil {
		return nil, err
	}

	// 审计写失败必须让整个操作失败: 无法留痕的明文下发不允许发生。
	if err := s.repo.CreateAuditLog(userID, "reveal_access_credential", "order", o.ID,
		"", "access_key="+d.AccessKey, ip); err != nil {
		return nil, fmt.Errorf("审计日志写入失败，已阻止凭证明文下发: %w", err)
	}

	// 供给方回填的交付信息此前只加密入库、从未下发, 买家拿不到实例地址与登录信息; 随 reveal 一并解密(同一条审计)。
	var delivery *DeliverInfo
	if d.CredentialEncrypted != "" {
		raw, err := crypto.Decrypt(d.CredentialEncrypted, s.credentialKey)
		if err != nil {
			return nil, err
		}
		var info DeliverInfo
		if err := json.Unmarshal([]byte(raw), &info); err != nil {
			return nil, fmt.Errorf("交付信息解析失败: %w", err)
		}
		delivery = &info
	}

	return &AccessCredential{
		AccessKey: d.AccessKey, AccessValue: plain, Status: d.AccessStatus,
		ExpiresAt: d.AccessExpiresAt, RevokedAt: d.RevokedAt, Masked: false, Delivery: delivery,
	}, nil
}

// loadOrderAccess 载入订单与交付记录, 并校验访问归属(买家本人或商品所属供给方)。
func (s *Service) loadOrderAccess(userID int64, orderNo string) (*Order, *OrderDelivery, error) {
	if len(s.credentialKey) == 0 {
		return nil, nil, crypto.ErrKeyNotConfigured
	}
	o, err := s.repo.GetOrderByNo(orderNo)
	if err != nil {
		return nil, nil, err
	}
	if o == nil {
		return nil, nil, fmt.Errorf("order not found")
	}

	if o.BuyerID != userID {
		p, err := s.repo.GetProductByID(o.ProductID)
		if err != nil {
			return nil, nil, err
		}
		if p.SupplierID != userID {
			return nil, nil, fmt.Errorf("无权查看该订单的访问凭证")
		}
	}

	d, err := s.repo.GetDeliveryByOrder(o.ID)
	if err != nil {
		return nil, nil, err
	}
	if d == nil {
		return nil, nil, fmt.Errorf("delivery not found")
	}
	return o, d, nil
}

// RevokeExpiredAccess 供定时任务调用: 吊销所有已过期凭证, 返回处理条数。
func (s *Service) RevokeExpiredAccess() (int64, error) {
	return s.repo.RevokeExpiredAccess()
}

func (s *Service) revokeAccessByOrderNo(orderNo string) error {
	o, err := s.repo.GetOrderByNo(orderNo)
	if err != nil {
		return err
	}
	if o == nil {
		return fmt.Errorf("order not found")
	}
	return s.repo.RevokeAccessByOrder(o.ID)
}

// ===== C-05 资源同步与盘点 =====

type ResourceSyncReq struct {
	ProductID  int64  `json:"product_id"`
	StockAfter int    `json:"stock_after"`
	Reason     string `json:"reason"`
}

// ComputeAnomaly 盘点异常判定 (C-05): stock_before > 0 且 |diff|/stock_before > 0.3 -> 异常。
// 纯整数比较, 无浮点误差。
func ComputeAnomaly(stockBefore, stockAfter int) (diff int, anomaly bool) {
	diff = stockAfter - stockBefore
	if stockBefore <= 0 {
		return diff, false
	}
	abs := diff
	if abs < 0 {
		abs = -abs
	}
	// abs/before > 3/10  <=>  abs*10 > before*3
	return diff, abs*anomalyRatioDen > stockBefore*anomalyRatioNum
}

// SyncResource 资源盘点: 主动盘(admin)/被动报(supplier)。
//
// 资金与数量安全要点:
//   - stock_after >= 0, 否则拒绝
//   - SELECT ... FOR UPDATE 锁 product 行后再读 stock_before, 防并发盘点丢更新
//   - 快照写入与 products.stock 更新在同一事务, 要么都成要么都不成
//   - 只有商品所属 supplier 或运营(isAdmin)可操作
func (s *Service) SyncResource(operatorID int64, isAdmin bool, syncType string, req ResourceSyncReq) (*ResourceSnapshot, error) {
	if syncType != "active" && syncType != "passive" {
		return nil, fmt.Errorf("盘点类型非法: 仅支持 active(平台主动盘点)/passive(机房主动上报)")
	}
	if req.ProductID <= 0 {
		return nil, fmt.Errorf("product_id 必填")
	}
	if req.StockAfter < 0 {
		return nil, fmt.Errorf("盘点后库存不能为负数")
	}
	if req.StockAfter > MaxOrderQuantity {
		return nil, fmt.Errorf("盘点后库存超出上限 %d", MaxOrderQuantity)
	}
	if len(req.Reason) > 256 {
		return nil, fmt.Errorf("盘点原因不得超过 256 字")
	}

	tx, err := s.db.Beginx()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	// 行锁后再读, stock_before 才是可信基线。
	p, err := s.repo.LockProductForUpdate(tx, req.ProductID)
	if err != nil {
		return nil, err
	}
	// 归属校验: 非运营时必须是商品所属供给方。
	if !isAdmin && p.SupplierID != operatorID {
		return nil, fmt.Errorf("无权盘点该商品: 商品不属于当前供给方")
	}
	if p.FulfillmentMode == FulfillmentManaged {
		return nil, errcode.New(errcode.ParamInvalid, "托管商品库存由平台按卡槽自动计算")
	}
	// 被动上报只能由供给方发起, 主动盘点只能由运营发起, 防止身份与类型错配。
	if syncType == "active" && !isAdmin {
		return nil, fmt.Errorf("主动盘点仅限平台运营操作")
	}
	if syncType == "passive" && p.SupplierID != operatorID {
		return nil, fmt.Errorf("被动上报仅限商品所属机房操作")
	}

	diff, anomaly := ComputeAnomaly(p.Stock, req.StockAfter)

	snap := &ResourceSnapshot{
		ProductID: p.ID, SupplierID: p.SupplierID, SyncType: syncType,
		StockBefore: p.Stock, StockAfter: req.StockAfter, Diff: diff,
		Reason: req.Reason, OperatorID: operatorID, Anomaly: anomaly,
	}
	id, err := s.repo.CreateSnapshotTx(tx, snap)
	if err != nil {
		return nil, err
	}
	if err := s.repo.SetProductStockTx(tx, p.ID, req.StockAfter); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}

	// C-05: 盘点差异超阈值必须触发告警, 不能只在库里留个标记。
	// v1 先落到结构化日志(可被日志平台/风控消费), 后续接入风控告警通道见 Q-CR-05。
	if anomaly {
		slog.Warn("资源盘点异常",
			"product_id", p.ID, "supplier_id", p.SupplierID, "sync_type", syncType,
			"stock_before", p.Stock, "stock_after", req.StockAfter, "diff", diff,
			"reason", req.Reason, "operator_id", operatorID,
			"threshold", "|diff|/stock_before > 30%",
		)
	}

	snap.ID = id
	snap.CreatedAt = time.Now()
	return snap, nil
}

// ListResourceSyncs 盘点记录。product_id > 0 时按商品查(需校验归属), 否则查该供给方全部。
func (s *Service) ListResourceSyncs(operatorID int64, isAdmin bool, productID int64, page, pageSize int) ([]ResourceSnapshot, int64, error) {
	if productID > 0 {
		p, err := s.repo.GetProductByID(productID)
		if err != nil {
			return nil, 0, err
		}
		if !isAdmin && p.SupplierID != operatorID {
			return nil, 0, fmt.Errorf("无权查看该商品的盘点记录")
		}
		return s.repo.ListSnapshotsByProduct(productID, page, pageSize)
	}
	return s.repo.ListSnapshotsBySupplier(operatorID, page, pageSize)
}

// ===== Refund (T-019) =====

// RequestRefund 买家申请退款。必须校验订单归属:
// 否则任意登录买家都能把他人正常使用中的订单打成 refunding 状态。
func (s *Service) RequestRefund(buyerID int64, orderNo string) error {
	// 托管订单取消待支付的 restart 续租会退回卡槽并重算派生库存, 须 READ COMMITTED。
	managed, err := s.orderIsManaged(orderNo)
	if err != nil {
		return err
	}
	tx, err := s.beginManagedAware(managed)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	o, parent, renewal, err := s.repo.LockOrderFamilyTx(tx, orderNo)
	if err != nil {
		return err
	}
	if o == nil {
		return fmt.Errorf("order not found")
	}
	if o.BuyerID != buyerID {
		return fmt.Errorf("无权操作该订单: 订单不属于当前买家")
	}
	if o.Status == "refunding" {
		return nil
	}
	if renewal != nil {
		if o.Status != "completed" || !unusedRenewal(parent, renewal) {
			return ErrRenewalConflict
		}
		if err := s.cancelPendingRenewalsTx(tx, parent.ID); err != nil {
			return err
		}
	} else {
		lease, _, err := s.currentLeaseOrder(tx, o, "")
		if err != nil {
			return err
		}
		if lease.ID != o.ID {
			return fmt.Errorf("%w，请在本次续租订单 %s 申请退款", ErrRenewalConflict, lease.OrderNo)
		}
		if !buyerCanRequestRefund(o) {
			if o.Status == "active" {
				return fmt.Errorf("买断订单已确认验收, 交易已完成; 如有问题请提交工单由平台处理")
			}
			return fmt.Errorf("invalid status transition")
		}
		if err := s.cancelPendingRenewalsTx(tx, o.ID); err != nil {
			return err
		}
	}
	if err := s.repo.UpdateOrderStatusTx(tx, orderNo, "refunding"); err != nil {
		return err
	}
	return tx.Commit()
}

// AdminRejectRefund 运营驳回买家的退款申请: 订单从 refunding 回到申请前所处的阶段(按交付事实推断:
// 已确认 → active, 已交付待确认 → provisioning, 否则 paid), 供给方结算不再被挂起。仅人工交付订单;
// 托管订单的退款牵涉租约与卡槽, 由运营关单/全额退款处理。
func (s *Service) AdminRejectRefund(operatorID int64, orderNo, reason, ip string) error {
	reason = strings.TrimSpace(reason)
	if operatorID <= 0 {
		return fmt.Errorf("无权操作订单")
	}
	if len([]rune(reason)) < 2 || len([]rune(reason)) > 200 {
		return fmt.Errorf("请填写驳回原因(2-200 字)")
	}
	tx, err := s.db.Beginx()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	o, _, renewal, err := s.repo.LockOrderFamilyTx(tx, orderNo)
	if err != nil {
		return err
	}
	if o == nil {
		return fmt.Errorf("order not found")
	}
	if o.Status != "refunding" {
		return errcode.New(errcode.Conflict, "该订单没有待处理的退款申请")
	}
	if renewal != nil || o.FulfillmentMode == FulfillmentManaged {
		return errcode.New(errcode.Conflict, "续租订单与平台托管订单的退款申请不支持驳回, 请执行退款或关闭订单")
	}
	var refundStarted int
	if err := tx.Get(&refundStarted, `SELECT COUNT(*) FROM payments WHERE order_no=? AND refund_status IN ('processing','success')`, orderNo); err != nil {
		return err
	}
	if refundStarted > 0 {
		return errcode.New(errcode.Conflict, "该订单的退款已提交易宝, 不能驳回")
	}
	d, err := s.repo.GetDeliveryByOrder(o.ID)
	if err != nil {
		return err
	}
	to := "paid"
	switch {
	case d != nil && d.ConfirmedByBuyer:
		to = "active"
	case d != nil && d.AccessStatus == AccessStatusGenerated:
		to = "provisioning"
	}
	res, err := tx.Exec(`UPDATE orders SET status=? WHERE id=? AND status='refunding'`, to, o.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return errcode.New(errcode.Conflict, "订单状态已变化, 请刷新后重试")
	}
	// 运营此前若已点过"执行退款"但尚未提交易宝(pending/failed), 一并撤销排队。
	if _, err := tx.Exec(`UPDATE payments SET refund_status=NULL, refund_reason='' WHERE order_no=? AND refund_status IN ('pending','failed')`, orderNo); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO audit_logs (operator_id,action,target_type,target_id,before_value,after_value,ip) VALUES (?,'reject_refund','order',?,?,?,?)`,
		operatorID, o.ID, "refunding", to+": "+reason, ip); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.notify(o.BuyerID, "退款申请未通过", fmt.Sprintf("您的订单 %s 的退款申请未通过: %s。如有疑问请提交工单。", orderNo, reason),
		"/console/buyer/orders/"+orderNo)
	return nil
}

// AutoConfirmDeliveries 人工交付订单超过 AutoConfirmAfter 买家仍未确认: 系统代为确认(与买家确认同一路径),
// 否则订单永远停在待确认、款项永远托管, 已交付的供给方无从结算。返回处理条数。
func (s *Service) AutoConfirmDeliveries() (int, error) {
	var rows []struct {
		OrderNo string `db:"order_no"`
		BuyerID int64  `db:"buyer_id"`
	}
	if err := s.db.Select(&rows, `SELECT o.order_no, o.buyer_id FROM orders o JOIN order_deliveries d ON d.order_id=o.id
		WHERE o.status='provisioning' AND COALESCE(o.fulfillment_mode,'manual')<>'managed'
		AND d.access_status='generated' AND d.confirmed_by_buyer=0 AND d.created_at < ? ORDER BY d.created_at LIMIT 200`,
		time.Now().Add(-AutoConfirmAfter)); err != nil {
		return 0, err
	}
	n := 0
	var firstErr error
	for _, r := range rows {
		if err := s.ConfirmDelivery(r.BuyerID, r.OrderNo); err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("自动确认 %s: %w", r.OrderNo, err)
			}
			continue
		}
		n++
		s.notifyOrderEvent(r.OrderNo, "订单已自动确认", fmt.Sprintf("订单 %s 交付后 7 天内未确认, 系统已自动确认。", r.OrderNo))
	}
	return n, firstErr
}

// CompleteRefund 退款完成: 归还余量 + 吊销访问凭证 (C-06, REQ-A-012)。
func (s *Service) CompleteRefund(orderNo string) error {
	released, err := s.releaseStock(orderNo, []string{"refunding"}, "refunded")
	if err != nil {
		return err
	}
	if released {
		s.notifyOrderEvent(orderNo, "退款已完成", fmt.Sprintf("您的订单 %s 退款已完成, 占用资源已释放。", orderNo))
	}
	return nil
}

// ===== 余量归还与到期处理 (REQ-A-012 / REQ-A-023 / REQ-A-043) =====

// stockHoldingStatuses 仍然占用着商品余量的订单状态。
// 下单时扣减余量, 只要订单还处于这些状态, 这份余量就归它占用;
// 一旦流转到 cancelled/refunded/completed, 余量必须归还。
var stockHoldingStatuses = []string{"pending_payment", "paid", "provisioning", "active", "frozen"}

// releaseStock 守卫式流转订单状态并归还商品余量, 二者在同一事务内完成。
//
// 返回 released 表示本次发生终态流转, 并归还实际占用量(可能为零)。若已处于目标状态(或不在 from 列表中),
// 返回 false 且不做任何改动 —— 幂等, 重复调用不会把余量越加越多。
//
// 为什么必须同事务 + 条件 UPDATE: 关单定时任务、买家退款、运营改单三条路径可能同时命中
// 同一笔订单。若先查状态再决定是否归还, 三者会各自读到「仍占用」并各归还一次, 余量凭空变多。
func (s *Service) releaseStock(orderNo string, from []string, to string) (bool, error) {
	return s.releaseStockTxDeadline(orderNo, from, to, false)
}

func (s *Service) releaseStockTxDeadline(orderNo string, from []string, to string, expiredLeaseOnly bool) (bool, error) {
	managed, err := s.orderIsManaged(orderNo)
	if err != nil {
		return false, err
	}
	tx, err := s.beginManagedAware(managed)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	o, parent, renewal, err := s.repo.LockOrderFamilyTx(tx, orderNo)
	if err != nil {
		return false, err
	}
	if o == nil {
		return false, nil
	}
	if expiredLeaseOnly && (o.LeaseEnd == nil || o.LeaseEnd.After(time.Now())) {
		return false, nil
	}
	moved, err := s.repo.TransitionOrderStatusTx(tx, orderNo, from, to)
	if err != nil {
		return false, err
	}
	if !moved {
		return false, nil
	}
	if renewal != nil && to == "completed" {
		return false, ErrRenewalConflict
	}
	if renewal != nil && renewal.AppliedAt != nil {
		if to != "refunded" {
			return false, ErrRenewalConflict
		}
		if err := s.refundRenewalTx(tx, parent, renewal); err != nil {
			return false, err
		}
	}
	if renewal != nil && renewal.AppliedAt == nil {
		// 未支付的托管 restart 续租单关闭: 退回下单时预留的卡槽(续租单本身 stock_reserved=0)。
		if err := s.releaseManagedRenewalTx(tx, parent, renewal); err != nil {
			return false, err
		}
	}
	if err := s.releaseHoldTx(tx, o, to); err != nil {
		return false, err
	}
	if renewal == nil {
		if err := s.cancelPendingRenewalsTx(tx, o.ID); err != nil {
			return false, err
		}
	}
	if err := s.repo.RevokeAccessByOrderTx(tx, o.ID); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// CloseExpiredUnpaidOrders 关闭超时未支付的订单并释放余量 (REQ-A-023 / T-015)。
// 不做这件事的后果: 下单不付款的余量被永久锁死, 商品一路扣到 sold_out 且无法恢复。
// 返回本次关闭的订单数。
func (s *Service) CloseExpiredUnpaidOrders() (int, error) {
	nos, err := s.repo.ListExpiredUnpaidOrderNos(500)
	if err != nil {
		return 0, err
	}
	n := 0
	var firstErr error
	for _, no := range nos {
		released, err := s.releaseStock(no, []string{"pending_payment"}, "cancelled")
		if err != nil {
			// 单笔失败不能中断整批, 否则一笔坏数据会让后面所有订单永远关不掉。
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if released {
			n++
			s.notifyOrderEvent(no, "订单已自动取消",
				fmt.Sprintf("订单 %s 超时未支付, 已自动取消并释放资源。", no))
		}
	}
	return n, firstErr
}

// CompleteExpiredLeases 将租期已到的订单置为已完成并释放余量 (REQ-A-043)。
// 买断(perpetual)订单 lease_end_at 为 NULL, 已在 SQL 层排除, 不会被误关。
// 返回本次完成的订单数。
func (s *Service) CompleteExpiredLeases() (int, error) {
	nos, err := s.repo.ListExpiredLeaseOrderNos(500)
	if err != nil {
		return 0, err
	}
	n := 0
	var firstErr error
	for _, no := range nos {
		released, err := s.releaseStockTxDeadline(no, []string{"active"}, "completed", true)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if released {
			n++
		}
	}
	return n, firstErr
}

// ===== Credit Score (T-023) =====

func (s *Service) UpdateCreditScore(supplierID int64, fulfillRate, slaRate float64, violations int) error {
	return s.repo.UpsertCreditScore(supplierID, fulfillRate, slaRate, violations)
}

func (s *Service) GetCreditScore(supplierID int64) (*CreditScore, error) {
	return s.repo.GetCreditScore(supplierID)
}

// ===== Admin =====

func adminOrderActions(order *Order) []string {
	actions := make([]string, 0, 2)
	switch order.Status {
	case "pending_payment", "paid", "provisioning", "active", "frozen":
		if order.StockReserved != nil {
			actions = append(actions, "cancelled")
		}
		if order.Status != "frozen" {
			actions = append(actions, "frozen")
		}
	}
	return actions
}

func (s *Service) ListAllOrders(status string, page, pageSize int) ([]AdminOrder, int64, error) {
	orders, total, err := s.repo.ListAllOrders(status, page, pageSize)
	if err != nil {
		return nil, 0, err
	}
	for i := range orders {
		orders[i].AllowedActions = adminOrderActions(&orders[i].Order)
	}
	return orders, total, nil
}

func (s *Service) ListAllProducts(status string, page, pageSize int) ([]AdminProduct, int64, error) {
	return s.repo.ListAllProducts(status, page, pageSize)
}

// AdminUpdateOrderStatus never substitutes for payment, delivery or refund events.
// The order family, inventory, credentials and operator audit commit together.
func (s *Service) AdminUpdateOrderStatus(operatorID int64, orderNo, status, ip string) error {
	if operatorID <= 0 {
		return fmt.Errorf("无权操作订单")
	}
	if status != "cancelled" && status != "frozen" {
		return fmt.Errorf("运营仅支持关闭订单或冻结订单")
	}
	managed, err := s.orderIsManaged(orderNo)
	if err != nil {
		return err
	}
	tx, err := s.beginManagedAware(managed)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	order, _, renewal, err := s.repo.LockOrderFamilyTx(tx, orderNo)
	if err != nil {
		return err
	}
	if order == nil {
		return fmt.Errorf("order not found")
	}
	if order.Status == status {
		return nil
	}
	if status == "cancelled" && order.StockReserved == nil {
		return fmt.Errorf("历史订单库存占用尚未核对，无法关闭")
	}
	if !slices.Contains(adminOrderActions(order), status) {
		return fmt.Errorf("order not active")
	}
	if status == "frozen" {
		if _, err := s.FreezeOrderTx(tx, orderNo); err != nil {
			return err
		}
	} else {
		// 守卫式流转(与 releaseStock 同一判定): 订单行已锁, 但仍以条件 UPDATE 确保只从读到的状态关闭一次。
		moved, err := s.repo.TransitionOrderStatusTx(tx, orderNo, []string{order.Status}, "cancelled")
		if err != nil {
			return err
		}
		if !moved {
			return fmt.Errorf("order not active")
		}
		if err := s.releaseHoldTx(tx, order, "cancelled"); err != nil {
			return err
		}
		if renewal == nil {
			if err := s.cancelPendingRenewalsTx(tx, order.ID); err != nil {
				return err
			}
		}
		if err := s.repo.RevokeAccessByOrderTx(tx, order.ID); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`INSERT INTO audit_logs
		(operator_id,action,target_type,target_id,before_value,after_value,ip)
		VALUES (?,'update_order_status','order',?,?,?,?)`, operatorID, order.ID, order.Status, status, ip); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if status == "frozen" {
		s.AttestOrderFreeze(orderNo)
	} else {
		s.notifyOrderEvent(orderNo, "订单已取消", fmt.Sprintf("您的订单 %s 已取消, 占用资源已释放。", orderNo))
	}
	return nil
}

func (s *Service) GetTradingConfig() (trading.Config, error) {
	return trading.ReadConfig(s.db)
}
