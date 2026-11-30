package compute

import (
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"tokenfactory/pkg/errcode"
	"tokenfactory/pkg/middleware"
	"tokenfactory/pkg/response"

	"github.com/gin-gonic/gin"
)

type Handler struct {
	svc *Service
}

func NewHandler(svc *Service) *Handler {
	return &Handler{svc: svc}
}

// RegisterMarketRoutes 算力市场浏览与交易配置。
// 2026-09-21 起注册到需登录路由组: 商品/价格/库存是核心业务数据, 接口层收口防匿名爬取,
// 与前端 /market 的 middleware 门禁构成双层(前端经 BFF /api/market-proxy 代理取数)。
func (h *Handler) RegisterMarketRoutes(r *gin.RouterGroup) {
	r.GET("/products", h.ListProducts)
	r.GET("/trading-config", h.GetTradingConfig)
	r.GET("/products/:id", h.GetProduct)
	r.GET("/products/:id/availability", h.ProductAvailability)
	r.GET("/products/:id/night-calendar", h.ProductNightCalendar)
}

func (h *Handler) RegisterAuthenticatedRoutes(r *gin.RouterGroup) {
	r.GET("/supplier-applications", h.GetSupplierApplications)
	r.POST("/supplier-applications", h.SubmitSupplierApplication)
}

func (h *Handler) RegisterSupplierRoutes(r *gin.RouterGroup) {
	r.GET("/supplier/qualifications", h.GetMyQualifications)
	r.POST("/supplier/qualifications", h.SubmitQualification)
	r.GET("/supplier/products", h.GetMyProducts)
	r.GET("/supplier/products/summary", h.GetMyProductsGrouped)
	r.POST("/supplier/products", h.CreateProduct)
	r.PUT("/supplier/products/:id", h.ResubmitProduct)
	r.PATCH("/supplier/products/:id/offline", h.SupplierOfflineProduct)
	r.GET("/supplier/orders", h.ListSupplierOrders)
	r.GET("/supplier/resource-syncs", h.ListResourceSyncs)
	r.POST("/supplier/resource-syncs/passive", h.PassiveResourceSync)
	r.POST("/orders/:id/deliver", h.Deliver)
}

func (h *Handler) RegisterBuyerRoutes(r *gin.RouterGroup) {
	r.POST("/products/:id/inquiries", h.CreateProductInquiry)
	r.POST("/orders", h.PlaceOrder)
	r.GET("/orders", h.ListBuyerOrders)
	r.GET("/orders/:id", h.GetOrder)
	r.POST("/orders/:id/confirm", h.ConfirmDelivery)
	r.POST("/orders/:id/renew", h.RenewOrder)
	r.POST("/orders/:id/cancel", h.CancelBuyerOrder)
	r.GET("/orders/:id/renewal-quote", h.RenewalQuote)
	r.POST("/orders/:id/refund", h.RequestRefund)
	r.GET("/orders/:id/access-credential", h.GetAccessCredential)
	r.POST("/orders/:id/access-credential/reveal", h.RevealAccessCredential)
}

func (h *Handler) RegisterDevRoutes(r *gin.RouterGroup) {
	r.POST("/fixtures/buyer-orders", h.SeedBuyerOrders)
}

func (h *Handler) RegisterAdminRoutes(r *gin.RouterGroup) {
	r.GET("/admin/audits/qualifications", h.ListPendingQualifications)
	r.GET("/admin/audits/qualifications/:id/document", h.GetQualificationDocument)
	r.POST("/admin/audits/qualifications/:id/approve", h.ApproveQualification)
	r.POST("/admin/audits/qualifications/:id/reject", h.RejectQualification)
	r.POST("/admin/audits/products/:id/approve", h.ApproveProduct)
	r.POST("/admin/audits/products/:id/reject", h.RejectProduct)
	r.GET("/admin/products", h.AdminListProducts)
	r.PATCH("/admin/products/:id/offline", h.OfflineProduct)
	r.GET("/admin/orders", h.AdminListOrders)
	r.PATCH("/admin/orders/:id/status", h.AdminUpdateOrderStatus)
	r.POST("/admin/orders/:id/unfreeze", h.AdminUnfreezeOrder)
	r.POST("/admin/orders/:id/refund/reject", h.AdminRejectRefund)
	r.POST("/admin/resource-syncs/active", h.ActiveResourceSync)
}

// ---- Products ----

func (h *Handler) ListProducts(c *gin.Context) {
	f := ProductFilter{
		Query:          c.Query("q"),
		ProductType:    c.Query("product_type"),
		GpuModel:       c.Query("gpu_model"),
		Region:         c.Query("region"),
		DeliveryMode:   c.Query("delivery_mode"),
		PricingMode:    c.Query("pricing_mode"),
		AvailableHours: c.Query("available_hours"),
		Sort:           c.DefaultQuery("sort", "created_at_desc"),
	}
	var err error
	if f.Page, err = positiveIntQuery(c, "page", 1); err != nil {
		response.Error(c, errcode.ParamInvalid, err.Error())
		return
	}
	if f.PageSize, err = positiveIntQuery(c, "page_size", 20); err != nil {
		response.Error(c, errcode.ParamInvalid, err.Error())
		return
	}
	if f.PriceMin, err = nonNegativeInt64Query(c, "price_min"); err != nil {
		response.Error(c, errcode.ParamInvalid, err.Error())
		return
	}
	if f.PriceMax, err = nonNegativeInt64Query(c, "price_max"); err != nil {
		response.Error(c, errcode.ParamInvalid, err.Error())
		return
	}
	if f.CardCountMin, err = nonNegativeIntQuery(c, "card_count_min"); err != nil {
		response.Error(c, errcode.ParamInvalid, err.Error())
		return
	}
	if f.MinCards, err = nonNegativeIntQuery(c, "min_cards"); err != nil {
		response.Error(c, errcode.ParamInvalid, err.Error())
		return
	}
	f.IncludeSoldOut = true
	f.Normalize()
	list, total, err := h.svc.ListProducts(f)
	if err != nil {
		response.Error(c, errcode.ParamInvalid, err.Error())
		return
	}
	var result []gin.H
	for _, p := range list {
		result = append(result, productToJSON(&p))
	}
	response.SuccessPage(c, result, total, f.Page, f.PageSize)
}

func positiveIntQuery(c *gin.Context, name string, fallback int) (int, error) {
	raw := strings.TrimSpace(c.Query(name))
	if raw == "" {
		return fallback, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value <= 0 {
		return 0, fmt.Errorf("%s 必须为正整数", name)
	}
	return value, nil
}

func nonNegativeIntQuery(c *gin.Context, name string) (int, error) {
	value, err := nonNegativeInt64Query(c, name)
	if err != nil {
		return 0, err
	}
	if int64(int(value)) != value {
		return 0, fmt.Errorf("%s 超出范围", name)
	}
	return int(value), nil
}

func nonNegativeInt64Query(c *gin.Context, name string) (int64, error) {
	raw := strings.TrimSpace(c.Query(name))
	if raw == "" {
		return 0, nil
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || value < 0 {
		return 0, fmt.Errorf("%s 必须为非负整数", name)
	}
	return value, nil
}

func (h *Handler) GetProduct(c *gin.Context) {
	id, _ := strconv.ParseInt(c.Param("id"), 10, 64)
	p, credit, err := h.svc.GetProduct(id)
	if err != nil {
		response.Error(c, errcode.NotFound, "商品不存在")
		return
	}
	// 公开详情附带脱敏供给方名称: 买家可感知主体地域与资质, 不暴露全名(信息隔离)。
	supplierName, err := h.svc.SupplierDisplayName(p.SupplierID, p.SelfOperated)
	if err != nil {
		supplierName = ""
	}
	p.SupplierName = supplierName
	response.Success(c, gin.H{
		"product":       productToJSON(p),
		"credit":        credit,
		"supplier_name": supplierName,
	})
}

// ProductNightCalendar GET /products/:id/night-calendar?cards=&from=&days= (docs/26 §26.9): 包夜每晚单节点最多可订卡数。
func (h *Handler) ProductNightCalendar(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		response.Error(c, errcode.NotFound, "商品不存在")
		return
	}
	cards, err := nonNegativeIntQuery(c, "cards")
	if err != nil {
		response.Error(c, errcode.ParamInvalid, err.Error())
		return
	}
	days, err := positiveIntQuery(c, "days", 0)
	if err != nil {
		response.Error(c, errcode.ParamInvalid, err.Error())
		return
	}
	out, err := h.svc.NightCalendar(c.Request.Context(), c.GetInt64("user_id"), id, cards, strings.TrimSpace(c.Query("from")), days)
	if err != nil {
		code := ErrToCode(err)
		msg := err.Error()
		if code == errcode.NotFound {
			msg = "商品不存在"
		}
		response.Error(c, code, msg)
		return
	}
	response.Success(c, out)
}

// ProductAvailability GET /products/:id/availability (docs/26 §26.9): 报价 + 可租性, 只计算不预留。
func (h *Handler) ProductAvailability(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		response.Error(c, errcode.NotFound, "商品不存在")
		return
	}
	req := AvailabilityReq{PricingMode: c.Query("pricing_mode"), NightStartDate: c.Query("night_start_date")}
	if req.Cards, err = positiveIntQuery(c, "cards", 0); err != nil {
		response.Error(c, errcode.ParamInvalid, err.Error())
		return
	}
	if req.Duration, err = nonNegativeIntQuery(c, "duration"); err != nil {
		response.Error(c, errcode.ParamInvalid, err.Error())
		return
	}
	out, err := h.svc.ProductAvailability(c.Request.Context(), c.GetInt64("user_id"), id, req)
	if err != nil {
		code := ErrToCode(err)
		msg := err.Error()
		if code == errcode.NotFound {
			msg = "商品不存在"
		}
		response.Error(c, code, msg)
		return
	}
	response.Success(c, out)
}

// CreateProduct 发布商品。差异化校验在 service 层做 (C-02), 校验失败回 40001 + 中文原因。
func (h *Handler) CreateProduct(c *gin.Context) {
	var req CreateProductReq
	if err := c.ShouldBindJSON(&req); err != nil {
		response.Error(c, errcode.ParamInvalid, err.Error())
		return
	}
	id, warnings, err := h.svc.CreateProduct(c.GetInt64("user_id"), req)
	if err != nil {
		response.Error(c, ErrToCode(err), err.Error())
		return
	}
	response.Success(c, gin.H{"id": id, "warnings": warnings})
}

func (h *Handler) GetMyProducts(c *gin.Context) {
	list, err := h.svc.GetSupplierProducts(c.GetInt64("user_id"))
	if err != nil {
		response.Error(c, errcode.InternalError, err.Error())
		return
	}
	var result []gin.H
	for _, p := range list {
		item := productToJSON(&p)
		item["rejected_reason"] = p.RejectedReason
		result = append(result, item)
	}
	response.Success(c, result)
}

// GetMyProductsGrouped 供给方工作台: 按 product_type 分组 + 每组统计 (C-03)。
// GET /supplier/products/summary
func (h *Handler) GetMyProductsGrouped(c *gin.Context) {
	groups, err := h.svc.GetSupplierProductsGrouped(c.GetInt64("user_id"))
	if err != nil {
		response.Error(c, errcode.InternalError, err.Error())
		return
	}
	result := make([]gin.H, 0, len(groups))
	for _, g := range groups {
		items := make([]gin.H, 0, len(g.Products))
		for i := range g.Products {
			item := productToJSON(&g.Products[i])
			item["rejected_reason"] = g.Products[i].RejectedReason
			items = append(items, item)
		}
		result = append(result, gin.H{
			"product_type": g.ProductType, "label": g.Label,
			"count": g.Count, "active_count": g.ActiveCount,
			"total_machine": g.TotalMachine, "total_card": g.TotalCard, "total_stock": g.TotalStock,
			"products": items,
		})
	}
	response.Success(c, result)
}

// ---- Qualifications ----

func (h *Handler) SubmitSupplierApplication(c *gin.Context) {
	req, err := readSupplierApplication(c)
	if err != nil {
		response.Error(c, errcode.ParamInvalid, err.Error())
		return
	}
	application, err := h.svc.SubmitSupplierApplication(c.GetInt64("user_id"), req)
	if err != nil {
		response.Error(c, ErrToCode(err), err.Error())
		return
	}
	response.Success(c, application)
}

const maxSupplierDocumentBytes = 5 << 20

func readSupplierApplication(c *gin.Context) (SupplierOnboardingReq, error) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxSupplierDocumentBytes+(64<<10))
	fileHeader, err := c.FormFile("business_license")
	if err != nil {
		return SupplierOnboardingReq{}, fmt.Errorf("请选择营业执照文件")
	}
	if fileHeader.Size <= 0 || fileHeader.Size > maxSupplierDocumentBytes {
		return SupplierOnboardingReq{}, fmt.Errorf("营业执照文件需小于 5MB")
	}
	file, err := fileHeader.Open()
	if err != nil {
		return SupplierOnboardingReq{}, fmt.Errorf("营业执照文件读取失败")
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxSupplierDocumentBytes+1))
	if err != nil || len(data) == 0 || len(data) > maxSupplierDocumentBytes {
		return SupplierOnboardingReq{}, fmt.Errorf("营业执照文件读取失败")
	}
	contentType := http.DetectContentType(data)
	if contentType != "application/pdf" && contentType != "image/jpeg" && contentType != "image/png" {
		return SupplierOnboardingReq{}, fmt.Errorf("营业执照仅支持 PDF、JPG 或 PNG")
	}
	fileName := filepath.Base(strings.TrimSpace(fileHeader.Filename))
	if fileName == "." || len(fileName) > 255 {
		return SupplierOnboardingReq{}, fmt.Errorf("营业执照文件名无效")
	}
	return SupplierOnboardingReq{
		CompanyName: strings.TrimSpace(c.PostForm("company_name")), CreditCode: strings.ToUpper(strings.TrimSpace(c.PostForm("credit_code"))),
		Representative: strings.TrimSpace(c.PostForm("representative")), RepresentativeIDNumber: strings.TrimSpace(c.PostForm("representative_id_number")),
		BusinessLicenseFileName: fileName, BusinessLicenseType: contentType, BusinessLicenseData: data,
		ContactMethod: strings.TrimSpace(c.PostForm("contact_method")), BankName: strings.TrimSpace(c.PostForm("bank_name")),
		AccountName: strings.TrimSpace(c.PostForm("account_name")), AccountNumber: strings.TrimSpace(c.PostForm("account_number")),
	}, nil
}

func (h *Handler) GetSupplierApplications(c *gin.Context) {
	list, err := h.svc.GetSupplierApplications(c.GetInt64("user_id"))
	if err != nil {
		response.Error(c, errcode.InternalError, "供给方申请读取失败")
		return
	}
	response.Success(c, list)
}

func (h *Handler) SubmitQualification(c *gin.Context) {
	var req struct {
		QualType   string  `json:"qual_type"`
		CertName   string  `json:"cert_name"`
		CertNumber string  `json:"cert_number"`
		CertURL    string  `json:"cert_url"`
		ExpiresAt  *string `json:"expires_at"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.Error(c, errcode.ParamInvalid, err.Error())
		return
	}
	var expiresAt *time.Time
	if req.ExpiresAt != nil && *req.ExpiresAt != "" {
		parsed, err := time.Parse(time.DateOnly, *req.ExpiresAt)
		if err != nil {
			response.Error(c, errcode.ParamInvalid, "有效期请使用 YYYY-MM-DD 格式的有效日期")
			return
		}
		expiresAt = &parsed
	}
	id, err := h.svc.SubmitQualification(c.GetInt64("user_id"), req.QualType, req.CertName, req.CertNumber, req.CertURL, expiresAt)
	if err != nil {
		response.Error(c, ErrToCode(err), err.Error())
		return
	}
	response.Success(c, gin.H{"id": id})
}

func (h *Handler) GetMyQualifications(c *gin.Context) {
	list, err := h.svc.GetMyQualifications(c.GetInt64("user_id"))
	if err != nil {
		response.Error(c, errcode.InternalError, "资质读取失败")
		return
	}
	response.Success(c, list)
}

// ---- Orders ----

func (h *Handler) PlaceOrder(c *gin.Context) {
	var req PlaceOrderReq
	if err := c.ShouldBindJSON(&req); err != nil {
		response.Error(c, errcode.ParamInvalid, err.Error())
		return
	}
	o, err := h.svc.PlaceOrder(c.GetInt64("user_id"), req)
	if err != nil {
		response.Error(c, ErrToCode(err), err.Error())
		return
	}
	response.Success(c, gin.H{
		"order_no": o.OrderNo, "total_amount": o.TotalAmount,
		"platform_fee": o.PlatformFee, "status": o.Status,
		"payment_expires_at": o.PaymentExpires,
	})
}

func (h *Handler) GetOrder(c *gin.Context) {
	orderNo := c.Param("id")
	if !validOrderNo(orderNo) {
		response.Error(c, errcode.ParamInvalid, "订单编号无效")
		return
	}
	detail, err := h.svc.GetBuyerOrderDetail(c.GetInt64("user_id"), orderNo)
	if err != nil {
		if ErrToCode(err) == errcode.NotFound {
			response.Error(c, errcode.NotFound, "订单不存在")
			return
		}
		response.Error(c, errcode.InternalError, err.Error())
		return
	}
	response.Success(c, detail)
}

var orderNoPattern = regexp.MustCompile(`^(?:ORD|REN)[A-Za-z0-9-]{6,29}$`)

func validOrderNo(orderNo string) bool {
	return orderNoPattern.MatchString(orderNo)
}

func (h *Handler) SeedBuyerOrders(c *gin.Context) {
	orders, err := h.svc.SeedBuyerOrders(c.GetInt64("user_id"))
	if err != nil {
		response.Error(c, errcode.InternalError, err.Error())
		return
	}
	response.Success(c, gin.H{"orders": orders, "count": len(orders)})
}

func (h *Handler) ListBuyerOrders(c *gin.Context) {
	page, err := positiveIntQuery(c, "page", 1)
	if err != nil {
		response.Error(c, errcode.ParamInvalid, err.Error())
		return
	}
	pageSize, err := positiveIntQuery(c, "page_size", 20)
	if err != nil {
		response.Error(c, errcode.ParamInvalid, err.Error())
		return
	}
	f := OrderListFilter{
		BuyerID: c.GetInt64("user_id"), Status: c.Query("status"), OrderNo: c.Query("order_no"),
		Page: page, PageSize: pageSize,
	}
	f.Normalize()
	list, total, err := h.svc.ListBuyerOrders(f)
	if err != nil {
		response.Error(c, errcode.InternalError, err.Error())
		return
	}
	response.SuccessPage(c, list, total, f.Page, f.PageSize)
}

func (h *Handler) ListSupplierOrders(c *gin.Context) {
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	pageSize, _ := strconv.Atoi(c.DefaultQuery("page_size", "20"))
	list, total, counts, err := h.svc.ListSupplierOrders(c.GetInt64("user_id"), c.Query("status"), page, pageSize)
	if err != nil {
		response.Error(c, errcode.InternalError, err.Error())
		return
	}
	response.Success(c, gin.H{
		"list": list, "total": total, "status_counts": counts,
		"page": page, "page_size": pageSize,
	})
}

// Deliver 供给方回填交付信息, 平台随即生成并加密存储访问凭证 (C-06)。
// 未配置 security.credential_key 时返回明确错误, 不会降级存明文。
func (h *Handler) Deliver(c *gin.Context) {
	idOrNo := c.Param("id")
	var req DeliverInfo
	if err := c.ShouldBindJSON(&req); err != nil {
		response.Error(c, errcode.ParamInvalid, err.Error())
		return
	}
	ac, err := h.svc.DeliverWithAccess(c.GetInt64("user_id"), idOrNo, req, false)
	if err != nil {
		response.Error(c, ErrToCode(err), err.Error())
		return
	}
	response.Success(c, ac)
}

// GetAccessCredential 买家/供给方查看访问凭证, access_value 脱敏(前4后4) (C-06)。
// GET /orders/:id/access-credential
func (h *Handler) GetAccessCredential(c *gin.Context) {
	ac, err := h.svc.GetAccessCredentialMasked(c.GetInt64("user_id"), c.Param("id"))
	if err != nil {
		response.Error(c, ErrToCode(err), err.Error())
		return
	}
	response.Success(c, ac)
}

// RevealAccessCredential 返回完整访问凭证明文, 强制写 audit_logs (C-06)。
// POST /orders/:id/access-credential/reveal
func (h *Handler) RevealAccessCredential(c *gin.Context) {
	ac, err := h.svc.RevealAccessCredential(c.GetInt64("user_id"), c.Param("id"), c.ClientIP())
	if err != nil {
		response.Error(c, ErrToCode(err), err.Error())
		return
	}
	response.Success(c, ac)
}

// ---- 资源同步与盘点 (C-05) ----

// ListResourceSyncs GET /supplier/resource-syncs?product_id=
func (h *Handler) ListResourceSyncs(c *gin.Context) {
	productID, _ := strconv.ParseInt(c.Query("product_id"), 10, 64)
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	pageSize, _ := strconv.Atoi(c.DefaultQuery("page_size", "20"))
	list, total, err := h.svc.ListResourceSyncs(c.GetInt64("user_id"), hasAdminRole(c), productID, page, pageSize)
	if err != nil {
		response.Error(c, ErrToCode(err), err.Error())
		return
	}
	response.SuccessPage(c, list, total, page, pageSize)
}

// PassiveResourceSync POST /supplier/resource-syncs/passive 机房被动上报。
func (h *Handler) PassiveResourceSync(c *gin.Context) {
	h.resourceSync(c, "passive")
}

// ActiveResourceSync POST /admin/resource-syncs/active 平台主动盘点。
func (h *Handler) ActiveResourceSync(c *gin.Context) {
	h.resourceSync(c, "active")
}

func (h *Handler) resourceSync(c *gin.Context, syncType string) {
	// 先取原始 body: stock_after 是绝对库存值而非增量, 缺字段时 JSON 零值 0 会被
	// 当成"清空库存", 必须区分"显式传 0"与"没传"。ShouldBindJSON 会消费 body,
	// 所以这里自己读一次再解析。
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		response.Error(c, errcode.ParamInvalid, "读取请求体失败: "+err.Error())
		return
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		response.Error(c, errcode.ParamInvalid, "请求体不是合法 JSON: "+err.Error())
		return
	}
	if _, ok := raw["stock_after"]; !ok {
		response.Error(c, errcode.ParamInvalid, "stock_after 必填: 该字段为盘点后的绝对库存值, 不是增量")
		return
	}

	var req ResourceSyncReq
	if err := json.Unmarshal(body, &req); err != nil {
		response.Error(c, errcode.ParamInvalid, err.Error())
		return
	}

	snap, err := h.svc.SyncResource(c.GetInt64("user_id"), hasAdminRole(c), syncType, req)
	if err != nil {
		response.Error(c, ErrToCode(err), err.Error())
		return
	}
	response.Success(c, snap)
}

// hasAdminRole 判断当前身份是否运营/管理员。盘点归属校验依赖它 (C-05)。
func hasAdminRole(c *gin.Context) bool {
	roles, _ := c.Get("roles")
	list, _ := roles.([]string)
	for _, r := range list {
		if r == "admin" || r == "operator" {
			return true
		}
	}
	return false
}

func (h *Handler) ConfirmDelivery(c *gin.Context) {
	idOrNo := c.Param("id")
	if err := h.svc.ConfirmDelivery(c.GetInt64("user_id"), idOrNo); err != nil {
		response.Error(c, ErrToCode(err), err.Error())
		return
	}
	response.Success(c, nil)
}

func (h *Handler) CancelBuyerOrder(c *gin.Context) {
	if err := h.svc.CancelBuyerOrder(c.GetInt64("user_id"), c.Param("id")); err != nil {
		response.Error(c, ErrToCode(err), err.Error())
		return
	}
	response.Success(c, nil)
}

func (h *Handler) RenewalQuote(c *gin.Context) {
	duration, err := strconv.Atoi(c.Query("duration"))
	if err != nil {
		response.Error(c, errcode.ParamInvalid, "invalid duration")
		return
	}
	quote, err := h.svc.GetRenewalQuote(c.GetInt64("user_id"), c.Param("id"), duration)
	if err != nil {
		response.Error(c, ErrToCode(err), err.Error())
		return
	}
	response.Success(c, quote)
}

func (h *Handler) RenewOrder(c *gin.Context) {
	idOrNo := c.Param("id")
	var req RenewOrderReq
	if err := c.ShouldBindJSON(&req); err != nil {
		response.Error(c, errcode.ParamInvalid, err.Error())
		return
	}
	o, err := h.svc.RenewOrder(c.GetInt64("user_id"), idOrNo, req)
	if err != nil {
		response.Error(c, ErrToCode(err), err.Error())
		return
	}
	response.Success(c, gin.H{"order_no": o.OrderNo, "total_amount": o.TotalAmount, "platform_fee": o.PlatformFee})
}

func (h *Handler) RequestRefund(c *gin.Context) {
	idOrNo := c.Param("id")
	if err := h.svc.RequestRefund(c.GetInt64("user_id"), idOrNo); err != nil {
		response.Error(c, ErrToCode(err), err.Error())
		return
	}
	response.Success(c, nil)
}

// ---- Admin ----

func (h *Handler) ListPendingQualifications(c *gin.Context) {
	status := c.DefaultQuery("status", "pending")
	switch status {
	case "pending", "verified", "rejected", "expired", "all":
	default:
		response.Error(c, errcode.ParamInvalid, "资质状态不正确")
		return
	}
	list, err := h.svc.GetAdminQualifications(status)
	if err != nil {
		response.Error(c, errcode.InternalError, "资质审核列表读取失败")
		return
	}
	response.Success(c, list)
}

func (h *Handler) GetQualificationDocument(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		response.Error(c, errcode.ParamInvalid, "资质编号不正确")
		return
	}
	name, contentType, data, err := h.svc.GetQualificationDocument(id)
	if err != nil {
		response.Error(c, errcode.NotFound, "申请附件不存在")
		return
	}
	c.Header("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	c.Data(http.StatusOK, contentType, data)
}

func (h *Handler) ApproveQualification(c *gin.Context) {
	id, _ := strconv.ParseInt(c.Param("id"), 10, 64)
	if err := h.svc.ApproveQualification(id, c.GetInt64("user_id"), c.ClientIP()); err != nil {
		response.Error(c, ErrToCode(err), err.Error())
		return
	}
	response.Success(c, nil)
}

func (h *Handler) RejectQualification(c *gin.Context) {
	id, _ := strconv.ParseInt(c.Param("id"), 10, 64)
	var req struct {
		Reason string `json:"reason" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.Error(c, errcode.ParamInvalid, err.Error())
		return
	}
	if err := h.svc.RejectQualification(id, c.GetInt64("user_id"), req.Reason, c.ClientIP()); err != nil {
		response.Error(c, errcode.InternalError, err.Error())
		return
	}
	response.Success(c, nil)
}

func (h *Handler) ApproveProduct(c *gin.Context) {
	id, _ := strconv.ParseInt(c.Param("id"), 10, 64)
	if err := h.svc.ApproveProduct(id); err != nil {
		response.Error(c, ErrToCode(err), err.Error())
		return
	}
	response.Success(c, nil)
}

func (h *Handler) RejectProduct(c *gin.Context) {
	id, _ := strconv.ParseInt(c.Param("id"), 10, 64)
	var req struct {
		Reason string `json:"reason"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.Error(c, errcode.ParamInvalid, "请填写驳回原因")
		return
	}
	if err := h.svc.RejectProduct(id, req.Reason); err != nil {
		response.Error(c, ErrToCode(err), err.Error())
		return
	}
	response.Success(c, nil)
}

func (h *Handler) ResubmitProduct(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		response.Error(c, errcode.ParamInvalid, "商品编号无效")
		return
	}
	var req CreateProductReq
	if err := c.ShouldBindJSON(&req); err != nil {
		response.Error(c, errcode.ParamInvalid, err.Error())
		return
	}
	warnings, err := h.svc.ResubmitProduct(c.GetInt64("user_id"), id, req)
	if err != nil {
		response.Error(c, ErrToCode(err), err.Error())
		return
	}
	response.Success(c, gin.H{"id": id, "warnings": warnings})
}

// SupplierOfflineProduct 供给方主动下架自己的商品; 下架后可修改并重提(重新审核)。
func (h *Handler) SupplierOfflineProduct(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		response.Error(c, errcode.ParamInvalid, "商品编号无效")
		return
	}
	if err := h.svc.SupplierOfflineProduct(c.GetInt64("user_id"), id); err != nil {
		response.Error(c, ErrToCode(err), err.Error())
		return
	}
	response.Success(c, nil)
}

func (h *Handler) OfflineProduct(c *gin.Context) {
	id, _ := strconv.ParseInt(c.Param("id"), 10, 64)
	if err := h.svc.OfflineProduct(id); err != nil {
		response.Error(c, errcode.InternalError, err.Error())
		return
	}
	response.Success(c, nil)
}

func (h *Handler) AdminListOrders(c *gin.Context) {
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	pageSize, _ := strconv.Atoi(c.DefaultQuery("page_size", "20"))
	list, total, err := h.svc.ListAllOrders(c.Query("status"), page, pageSize)
	if err != nil {
		response.Error(c, errcode.InternalError, "订单列表读取失败")
		return
	}
	response.SuccessPage(c, list, total, page, pageSize)
}

func (h *Handler) AdminListProducts(c *gin.Context) {
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	pageSize, _ := strconv.Atoi(c.DefaultQuery("page_size", "20"))
	list, total, err := h.svc.ListAllProducts(c.Query("status"), page, pageSize)
	if err != nil {
		response.Error(c, errcode.InternalError, "商品列表读取失败")
		return
	}
	response.SuccessPage(c, list, total, page, pageSize)
}

func (h *Handler) AdminUpdateOrderStatus(c *gin.Context) {
	idOrNo := c.Param("id")
	var req struct {
		Status string `json:"status" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.Error(c, errcode.ParamInvalid, err.Error())
		return
	}
	var order *Order
	var err error
	if id, parseErr := strconv.ParseInt(idOrNo, 10, 64); parseErr == nil && id > 0 {
		order, err = h.svc.GetOrderByID(id)
	} else if validOrderNo(idOrNo) {
		order, err = h.svc.GetOrder(idOrNo)
	} else {
		response.Error(c, errcode.ParamInvalid, "订单编号无效")
		return
	}
	if err != nil {
		response.Error(c, ErrToCode(err), err.Error())
		return
	}
	if order == nil {
		response.Error(c, errcode.NotFound, "order not found")
		return
	}
	if err := h.svc.AdminUpdateOrderStatus(c.GetInt64("user_id"), order.OrderNo, req.Status, c.ClientIP()); err != nil {
		response.Error(c, ErrToCode(err), err.Error())
		return
	}
	response.Success(c, nil)
}

// AdminRejectRefund POST /admin/orders/:order_no/refund/reject {"reason":"…"} 驳回买家退款申请(人工交付订单)。
func (h *Handler) AdminRejectRefund(c *gin.Context) {
	var req struct {
		Reason string `json:"reason"`
	}
	_ = c.ShouldBindJSON(&req)
	no := c.Param("id")
	if !validOrderNo(no) {
		response.Error(c, errcode.ParamInvalid, "订单编号无效")
		return
	}
	if err := h.svc.AdminRejectRefund(c.GetInt64("user_id"), no, req.Reason, c.ClientIP()); err != nil {
		response.Error(c, ErrToCode(err), err.Error())
		return
	}
	response.Success(c, nil)
}

// AdminUnfreezeOrder POST /admin/orders/:id/unfreeze {"wrong_freeze":bool}(托管订单, T-088)。
func (h *Handler) AdminUnfreezeOrder(c *gin.Context) {
	var req struct {
		WrongFreeze bool `json:"wrong_freeze"`
	}
	if c.Request.ContentLength != 0 {
		if err := c.ShouldBindJSON(&req); err != nil {
			response.Error(c, errcode.ParamInvalid, err.Error())
			return
		}
	}
	idOrNo := c.Param("id")
	var order *Order
	var err error
	if id, parseErr := strconv.ParseInt(idOrNo, 10, 64); parseErr == nil && id > 0 {
		order, err = h.svc.GetOrderByID(id)
	} else if validOrderNo(idOrNo) {
		order, err = h.svc.GetOrder(idOrNo)
	} else {
		response.Error(c, errcode.ParamInvalid, "订单编号无效")
		return
	}
	if err != nil {
		response.Error(c, ErrToCode(err), err.Error())
		return
	}
	if order == nil {
		response.Error(c, errcode.NotFound, "order not found")
		return
	}
	out, err := h.svc.AdminUnfreezeOrder(c.GetInt64("user_id"), order.OrderNo, req.WrongFreeze, c.ClientIP())
	if err != nil {
		response.Error(c, ErrToCode(err), err.Error())
		return
	}
	response.Success(c, out)
}

func productToJSON(p *Product) gin.H {
	return gin.H{
		"id": p.ID, "supplier_id": p.SupplierID, "product_type": p.ProductType,
		"gpu_model":  p.GpuModel,
		"card_count": p.CardCount, "machine_count": p.MachineCount,
		"total_pflops_approx": p.TotalPflopsApprox,
		"power_capacity_kw":   p.PowerCapacityKw, "rack_count": p.RackCount,
		"cpu_spec": p.CpuSpec, "memory_spec": p.MemorySpec,
		"storage_spec": p.StorageSpec, "bandwidth_spec": p.BandwidthSpec,
		"delivery_mode": p.DeliveryMode, "pricing_mode": p.PricingMode,
		"unit_price": p.UnitPrice, "price_negotiable": p.PriceNegotiable,
		"available_hours": p.AvailableHours,
		"stock":           p.Stock, "min_order": p.MinOrder, "min_duration": p.MinDuration,
		"region": p.Region, "status": p.Status, "self_operated": p.SelfOperated, "health": p.Health,
		"fulfillment_mode": p.FulfillmentMode, "availability": p.Availability,
		"night_start_min": p.NightStartMin, "night_end_min": p.NightEndMin,
		"prices":             productPricesJSON(p),
		"card_split_options": productSplitOptionsJSON(p),
		"max_free_per_node":  p.MaxFreePerNode,
	}
}

// productSplitOptionsJSON 可选卡数: 托管分卡商品为升序数组(未勾选取默认集合), 其他商品为 null(不可分卡)。
// 当前可整机租用的卡数(max_free_per_node)不在集合内时一并列出, 否则只能整机出租的节点在下单页选不到。
func productSplitOptionsJSON(p *Product) []int {
	opts := p.SplitOptions()
	if opts == nil || p.MaxFreePerNode == nil || *p.MaxFreePerNode <= 0 || containsInt(opts, *p.MaxFreePerNode) {
		return opts
	}
	out := append(append([]int{}, opts...), *p.MaxFreePerNode)
	sort.Ints(out)
	return out
}

// productPricesJSON 价格列表永不为 nil; 非零租商品为空数组(以顶层 pricing_mode/unit_price 为准)。
func productPricesJSON(p *Product) []ProductPrice {
	if p.Prices == nil {
		return []ProductPrice{}
	}
	return p.Prices
}

var _ = middleware.RBAC

func (h *Handler) GetTradingConfig(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	config, err := h.svc.GetTradingConfig()
	if err != nil {
		response.ErrorWithStatus(c, http.StatusServiceUnavailable, errcode.InternalError, "交易配置暂不可用")
		return
	}
	response.Success(c, config)
}
