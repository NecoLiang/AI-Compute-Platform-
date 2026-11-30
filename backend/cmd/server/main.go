package main

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
	"tokenfactory/internal/admin"
	"tokenfactory/internal/agentsearch"
	"tokenfactory/internal/auth"
	"tokenfactory/internal/blockchain"
	"tokenfactory/internal/catalog"
	"tokenfactory/internal/compute"
	"tokenfactory/internal/equipment"
	"tokenfactory/internal/fleet"
	"tokenfactory/internal/intermediary"
	"tokenfactory/internal/invoice"
	"tokenfactory/internal/modeldeploy"
	"tokenfactory/internal/notification"
	"tokenfactory/internal/opsmail"
	"tokenfactory/internal/payment"
	"tokenfactory/internal/scheduler"
	"tokenfactory/internal/sms"
	"tokenfactory/internal/ticket"
	"tokenfactory/internal/user"
	"tokenfactory/pkg/config"
	tfcrypto "tokenfactory/pkg/crypto"
	"tokenfactory/pkg/db"
	mw "tokenfactory/pkg/middleware"
	"tokenfactory/pkg/redis"
	"tokenfactory/pkg/response"

	"github.com/gin-gonic/gin"
)

func main() {
	cfg, err := config.Load("config.yaml")
	if err != nil {
		slog.Error("load config", "error", err)
		os.Exit(1)
	}

	if cfg.Server.Mode == "release" {
		gin.SetMode(gin.ReleaseMode)
	}

	// Database
	sqlDB, err := db.NewMySQL(cfg.Database.DSN)
	if err != nil {
		slog.Error("connect mysql", "error", err)
		os.Exit(1)
	}
	defer sqlDB.Close()

	// Redis
	rdb := redis.NewRedis(cfg.Redis.Addr, cfg.Redis.Password, cfg.Redis.DB)
	defer rdb.Close()
	redisCtx, cancelRedisPing := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelRedisPing()
	if err := rdb.Ping(redisCtx).Err(); err != nil {
		slog.Error("connect redis", "error", err)
		os.Exit(1)
	}

	// Repositories
	authRepo := auth.NewRepository(sqlDB)
	userRepo := user.NewRepository(sqlDB)

	// Services
	var smsSender auth.SMSSender
	if cfg.SMS.LocalPreview {
		smsSender = sms.NewPreviewSender()
		slog.Warn("local SMS preview is enabled")
	} else if cfg.SMS.Enabled {
		smsSender, err = sms.NewAliyunSender(cfg.SMS.SignName, cfg.SMS.LoginTemplateCode, cfg.SMS.RegisterTemplateCode, cfg.SMS.Endpoint)
		if err != nil {
			slog.Error("configure Alibaba Cloud SMS", "error", err)
			os.Exit(1)
		}
	} else {
		slog.Warn("SMS login is disabled; configure SMS sign and templates to enable it")
	}
	authSvc := auth.NewService(authRepo, userRepo, rdb, smsSender, time.Duration(cfg.SMS.CodeTTL)*time.Second, cfg.JWT.AccessSecret, cfg.JWT.RefreshSecret, cfg.JWT.AccessTTL, cfg.JWT.RefreshTTL)
	authSvc.ConfigureWeChat(cfg.WeChat, authRepo)
	capVerifier := auth.NewCapVerifier(cfg.Security.CapSiteVerifyURL, cfg.Security.CapSecret, cfg.Security.CapTestToken)
	userSvc := user.NewService(userRepo)
	computeRepo := compute.NewRepository(sqlDB)
	computeSvc := compute.NewService(computeRepo, sqlDB, cfg.Security.CredentialKey)
	if cfg.Security.CredentialKey == "" {
		slog.Warn("security.credential_key 未配置: 交付访问凭证(C-06)将返回明确错误而非降级存明文",
			"补充方式", "config.yaml 配置 64 位 hex(32字节)密钥, 生产环境应从 KMS 注入")
	}
	paymentRepo := payment.NewRepository(sqlDB)
	yeepay, err := payment.NewYeepayClient(payment.YeepayConfig(cfg.Yeepay))
	if err != nil {
		slog.Error("configure Yeepay", "error", err)
		os.Exit(1)
	}
	if !yeepay.Configured() {
		slog.Warn("易宝支付未接入: 支付下单与支付通知将一律拒绝", "补充方式", "配置 yeepay.* / YEEPAY_* 环境变量")
	}
	paymentSvc := payment.NewService(paymentRepo, sqlDB, yeepay)
	paymentSvc.SetRefundHook(computeSvc.CompleteRefund)
	// 续租收款经 compute.Service: 人工订单与包级函数等价; 托管原订单走租约钩子(fleet 未启用时 50000)。
	paymentSvc.SetRenewalHooks(computeSvc.ValidateRenewalPaymentTx, computeSvc.ApplyRenewalPaymentTx)
	intermediaryRepo := intermediary.NewRepository(sqlDB)
	intermediarySvc := intermediary.NewService(intermediaryRepo)
	equipmentRepo := equipment.NewRepository(sqlDB)
	equipmentSvc := equipment.NewService(equipmentRepo, intermediaryRepo)
	invoiceRepo := invoice.NewRepository(sqlDB)
	invoiceSvc := invoice.NewService(invoiceRepo, sqlDB)
	ticketRepo := ticket.NewRepository(sqlDB)
	ticketSvc := ticket.NewService(ticketRepo, sqlDB)

	notificationRepo := notification.NewRepository(sqlDB)
	notificationSvc := notification.NewService(notificationRepo)
	computeSvc.SetNotifier(notificationSvc)
	// GET /products/:id/availability 每用户每分钟 30 次(docs/26 §26.9)。
	computeSvc.SetRateLimiter(rdb)
	invoiceSvc.SetNotifier(notificationSvc)
	ticketSvc.SetNotifier(notificationSvc)
	// 算力评估 agent (工作台首页智能入口): LLM 做算力推定与机器方案建议, 商品匹配由平台代码确定性完成。
	llmClient := agentsearch.NewLLMClient(agentsearch.LLMConfig{
		BaseURL: cfg.AI.BaseURL, APIKey: cfg.AI.APIKey, Model: cfg.AI.Model, TimeoutSeconds: cfg.AI.TimeoutSeconds,
	})
	agentSearchSvc := agentsearch.NewService(llmClient, computeSvc)
	if !llmClient.Configured() {
		slog.Warn("智能搜索未接入: 配置 ai.base_url + ai.api_key + ai.model 后启用")
	}

	// 节点探活与容量调度 (docs/23): 心跳 → 健康聚合 → 商品下单闸门 + 调度建议。
	schedulerRepo := scheduler.NewRepository(sqlDB)
	schedulerSvc := scheduler.NewService(schedulerRepo)
	schedulerSvc.SetNotifier(notificationSvc)

	// 托管零租 S1 节点接入与探活 (docs/25 §25.4)。fleet.enabled=false(默认)时不装配,
	// 现有行为不变: 添加 ssh 托管节点返回明确错误, 托管商品提交审核被拒。
	var fleetSvc *fleet.Service
	var internalSrv *http.Server
	if cfg.Fleet.Enabled {
		credKey, kerr := tfcrypto.ParseKeyHex(cfg.Security.CredentialKey)
		if kerr != nil {
			// config.Load 已校验; 这里兜底: 托管履约依赖它加密节点管理私钥, 不可用即启动失败, 不降级运行。
			slog.Error("fleet.enabled=true 但 security.credential_key 不可用", "error", kerr)
			os.Exit(1)
		}
		fleetSvc = fleet.NewService(fleet.NewRepository(sqlDB),
			fleet.Deps{Products: computeSvc, Health: schedulerSvc, Notifier: notificationSvc},
			cfg.Fleet, cfg.AccessGW, credKey)
		computeSvc.SetManagedGate(fleetSvc)
		computeSvc.SetLeaseHooks(fleetSvc.LeaseHooks())
		fleetSvc.SetRedis(rdb)
		paymentSvc.SetPaidHook(computeSvc.OnOrderPaidTx)
		schedulerSvc.SetManagedNodes(fleetSvc)
		// 停机补偿部分退款(T-106): 仅在易宝书面确认部分退款能力后打开; 未打开时选退费返回 50000、只做顺延。
		if cfg.Fleet.Outage.YeepayPartialRefundConfirmed {
			if perr := paymentSvc.EnablePartialRefunds(); perr != nil {
				slog.Error("fleet.outage.yeepay_partial_refund_confirmed=true 但易宝未接入", "error", perr)
				os.Exit(1)
			}
			fleetSvc.SetOutageRefunder(paymentSvc)
			fleetSvc.SetBreachRefunder(paymentSvc)
		}

		// 访问网关 (docs/25 §25.6, T-085): 仅 fleet.access_mode=gateway 时装配。系统自检身份 + 内部接口(独立监听,
		// 不挂公网路由), 任一环节不可用即启动失败, 不降级为"跳过自检"。直连模式(缺省)买家直连节点映射端口,
		// 平台在节点 Docker 层断连, 不需要网关。
		if cfg.Fleet.GatewayMode() {
			signer, serr := fleet.LoadSelftestSigner(cfg.Fleet.SelftestKeyFile)
			if serr != nil {
				slog.Error("fleet.enabled=true 但系统自检私钥不可用", "error", serr)
				os.Exit(1)
			}
			gwClient, gerr := fleet.NewGatewayClient(cfg.AccessGW, signer, rdb)
			if gerr != nil {
				slog.Error("fleet.enabled=true 但访问网关自检客户端配置不完整", "error", gerr)
				os.Exit(1)
			}
			fleetSvc.SetGateway(gwClient)
			gwAPI, aerr := fleet.NewGatewayAPI(fleetSvc, rdb, cfg.AccessGW.HMACSecret, gwClient.SelftestFingerprint())
			if aerr != nil {
				slog.Error("访问网关内部接口无法初始化", "error", aerr)
				os.Exit(1)
			}
			internalSrv = &http.Server{Addr: cfg.AccessGW.InternalListen, Handler: gwAPI.Router(),
				ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second}
		}
	}

	catalogSvc := catalog.NewService(catalog.NewRepository(sqlDB))
	// 模型一键部署目录(docs/27, S5): 型号算力架构取自 GPU 型号库。
	modelDeploySvc := modeldeploy.NewService(modeldeploy.NewRepository(sqlDB), catalogSvc)
	// 托管租约数据源由 S2 internal/fleet 提供, 仅 fleet.enabled=true 时注入。未启用时不注入:
	// deploy-plans 明确返回 50000, 不使用任何假数据。尚未采集的实时输入(按卡显存占用、近 1h Xid、
	// 缓存区剩余空间、逐对 NVLink)由数据源标为未知, 判定结果写明"无法判定"(docs/api/model-deploy-api.md)。
	if fleetSvc != nil {
		modelDeploySvc.SetLeaseSource(fleetSvc.ModelDeployLeaseSource())
		// 一键部署运行期(T-098/T-099): 注册 deploy_model/pull_model/stop_model 执行器、租约钩子与健康轮询, 须在 RunWorkers 之前。
		modelDeploySvc.SetDeployRuntime(fleetSvc.AttachModelDeploy(modelDeploySvc), notificationSvc, rdb)
	}

	collateralRepo := intermediary.NewCollateralRepository(sqlDB)
	collateralSvc := intermediary.NewCollateralService(collateralRepo)
	adminRepo := admin.NewRepository(sqlDB)
	adminSvc := admin.NewService(adminRepo, computeSvc)
	adminSvc.SetSessionRevoker(rdb)
	// 区块链存证 (T-057/T-058/T-059, docs/14)。BSN 未配置时存证照常落库为 pending,
	// worker 待命, 配置上线后自动补推 —— 不阻塞业务。
	blockchainRepo := blockchain.NewRepository(sqlDB)
	bsnClient, err := blockchain.NewBSNClient(blockchain.BSNConfig{
		GatewayURL:  cfg.Blockchain.GatewayURL,
		ProjectID:   cfg.Blockchain.ProjectID,
		ProjectKey:  cfg.Blockchain.ProjectKey,
		ChainID:     cfg.Blockchain.ChainID,
		AccountKey:  cfg.Blockchain.AccountKey,
		Denom:       cfg.Blockchain.Denom,
		GasLimit:    cfg.Blockchain.GasLimit,
		GasPrice:    cfg.Blockchain.GasPrice,
		ExplorerURL: cfg.Blockchain.ExplorerURL,
	})
	if err != nil {
		slog.Error("装配文昌链客户端失败", "error", err)
		os.Exit(1)
	}
	if bsnClient.Configured() {
		slog.Info("文昌链存证已接入", "链账户", bsnClient.Address())
	}
	blockchainSvc, err := blockchain.NewService(blockchainRepo, bsnClient, cfg.Blockchain.SignKeySeed)
	if err != nil {
		slog.Error("装配存证服务失败", "error", err)
		os.Exit(1)
	}
	if cfg.Blockchain.SignKeySeed == "" {
		slog.Warn("blockchain.sign_key_seed 未配置: 存证暂无平台见证签名 (docs/14 §14.4)")
	}
	// 验证接口(REQ-H-030)从业务库重建载荷重算 hash, 与发事件共用同一构建函数。
	blockchainSvc.RegisterSource("order", func(id string) (any, error) { return computeSvc.BuildOrderAttestPayload(id) })
	blockchainSvc.RegisterSource("delivery", func(id string) (any, error) { return computeSvc.BuildDeliveryAttestPayload(id) })
	computeSvc.SetAttester(blockchainSvc)

	// Router
	r := gin.New()
	r.Use(mw.RequestID(), mw.Logger(), gin.Recovery())

	// Health
	r.GET("/health", func(c *gin.Context) {
		response.Success(c, gin.H{"status": "ok"})
	})

	// Public API —— 只保留三类无法要求用户登录的入口:
	// ① 注册/登录等认证入口; ② 区块链存证第三方查验(产品承诺"不依赖平台自说自话");
	// ③ 节点心跳(机器上报, 走自有签名)。业务数据读接口一律收口到登录后, 防匿名爬取。
	authHandler := auth.NewHandler(authSvc, capVerifier)
	public := r.Group("/api/v1")
	authHandler.RegisterPublicRoutes(public)
	blockchain.NewHandler(blockchainSvc).RegisterRoutes(public)
	scheduler.NewHandler(schedulerSvc).RegisterNodeRoutes(public)

	// Authenticated API
	protected := r.Group("/api/v1")
	protected.Use(mw.AuthRequired(cfg.JWT.AccessSecret, rdb, userRepo))
	authHandler.RegisterProtectedRoutes(protected)
	user.NewHandler(userSvc).RegisterRoutes(protected)
	// 留资与中登网查询需登录: 防匿名刷留资, 敏感登记信息不对游客开放 (Q-CR-06)。
	intermediary.NewHandler(intermediarySvc).RegisterAuthenticatedRoutes(protected)
	intermediary.NewCollateralHandler(collateralSvc).RegisterAuthenticatedRoutes(protected)
	compute.NewHandler(computeSvc).RegisterAuthenticatedRoutes(protected)
	// 市场浏览(算力/设备)与基础数据需登录: 与前端 middleware 门禁双层, 接口层防匿名爬取
	compute.NewHandler(computeSvc).RegisterMarketRoutes(protected)
	equipment.NewHandler(equipmentSvc).RegisterMarketRoutes(protected)
	catalog.NewHandler(catalogSvc).RegisterCatalogRoutes(protected)
	modeldeploy.NewHandler(modelDeploySvc).RegisterMarketRoutes(protected)

	// Buyer API
	buyer := r.Group("/api/v1")
	buyer.Use(mw.AuthRequired(cfg.JWT.AccessSecret, rdb, userRepo))
	compute.NewHandler(computeSvc).RegisterBuyerRoutes(buyer)
	agentsearch.NewHandler(agentSearchSvc).RegisterBuyerRoutes(buyer)
	invoice.NewHandler(invoiceSvc).RegisterBuyerRoutes(buyer)
	ticket.NewHandler(ticketSvc).RegisterBuyerRoutes(buyer)
	notification.NewHandler(notificationSvc).RegisterBuyerRoutes(buyer)
	equipment.NewHandler(equipmentSvc).RegisterBuyerRoutes(buyer)
	payment.NewHandler(paymentSvc).RegisterBuyerRoutes(buyer)
	if fleetSvc != nil {
		fleet.NewHandler(fleetSvc).RegisterBuyerRoutes(buyer)
		// 部署接口只在 fleet 启用时注册: fleet.enabled=false 时行为与之前一致(路由不存在)。
		modeldeploy.NewHandler(modelDeploySvc).RegisterDeployRoutes(buyer)
	}
	modeldeploy.NewHandler(modelDeploySvc).RegisterBuyerRoutes(buyer)
	if cfg.Server.Mode != "release" {
		dev := r.Group("/api/v1/dev")
		dev.Use(mw.AuthRequired(cfg.JWT.AccessSecret, rdb, userRepo))
		compute.NewHandler(computeSvc).RegisterDevRoutes(dev)
	}

	// Supplier API
	supplier := r.Group("/api/v1")
	supplier.Use(mw.AuthRequired(cfg.JWT.AccessSecret, rdb, userRepo), mw.RBAC("supplier"))
	compute.NewHandler(computeSvc).RegisterSupplierRoutes(supplier)
	payment.NewHandler(paymentSvc).RegisterSupplierRoutes(supplier)
	scheduler.NewHandler(schedulerSvc).RegisterSupplierRoutes(supplier)
	if fleetSvc != nil {
		fleet.NewHandler(fleetSvc).RegisterSupplierRoutes(supplier)
	}

	// Vendor API
	// 平台实际只有三种业务角色(供应方 supplier / 采购方 buyer / 运营方 operator|admin)。
	// vendor 是 v1.0 需求稿"设备厂商"的遗留枚举, 无入驻通道也不再参与鉴权——
	// 设备发布/居间线索跟进统一归 supplier。
	vendor := r.Group("/api/v1")
	vendor.Use(mw.AuthRequired(cfg.JWT.AccessSecret, rdb, userRepo), mw.RBAC("supplier"))
	intermediary.NewHandler(intermediarySvc).RegisterVendorRoutes(vendor)
	equipment.NewHandler(equipmentSvc).RegisterVendorRoutes(vendor)

	// Admin API
	adminRoute := r.Group("/api/v1")
	adminRoute.Use(mw.AuthRequired(cfg.JWT.AccessSecret, rdb, userRepo), mw.RBAC("operator", "admin"))
	compute.NewHandler(computeSvc).RegisterAdminRoutes(adminRoute)
	invoice.NewHandler(invoiceSvc).RegisterAdminRoutes(adminRoute)
	ticket.NewHandler(ticketSvc).RegisterAdminRoutes(adminRoute)
	payment.NewHandler(paymentSvc).RegisterAdminRoutes(adminRoute)
	intermediary.NewHandler(intermediarySvc).RegisterAdminRoutes(adminRoute)
	equipment.NewHandler(equipmentSvc).RegisterAdminRoutes(adminRoute)
	intermediary.NewCollateralHandler(collateralSvc).RegisterAdminRoutes(adminRoute)
	admin.NewHandler(adminSvc).RegisterRoutes(adminRoute)
	blockchain.NewHandler(blockchainSvc).RegisterAdminRoutes(adminRoute)
	scheduler.NewHandler(schedulerSvc).RegisterAdminRoutes(adminRoute)
	if fleetSvc != nil {
		fleet.NewHandler(fleetSvc).RegisterAdminRoutes(adminRoute)
		modeldeploy.NewHandler(modelDeploySvc).RegisterAdminDeployRoutes(adminRoute)
	}
	catalog.NewHandler(catalogSvc).RegisterAdminRoutes(adminRoute)
	modeldeploy.NewHandler(modelDeploySvc).RegisterAdminRoutes(adminRoute)

	// Payment callback (no auth, signature verification)
	payment.NewHandler(paymentSvc).RegisterCallbackRoutes(r.Group("/api/v1"))

	// Server
	srv := &http.Server{
		Addr:    ":" + cfg.Server.Port,
		Handler: r,
	}

	// 定时任务。只定义方法不接线等于没做, 因此这里统一装配:
	//   C-06      吊销过期访问凭证        —— 否则凭证永不过期
	//   REQ-A-023 关闭超时未支付订单并释放余量 —— 否则余量被永久锁死
	//   REQ-A-043 租期到期置完成并释放余量     —— 否则卡永远不回到可售池
	opsMail, err := opsmail.New(opsmail.Config(cfg.Mail))
	if err != nil {
		slog.Error("configure ops mail", "error", err)
		os.Exit(1)
	}
	if opsMail == nil {
		slog.Warn("运营待办邮件提醒未启用", "补充方式", "配置 mail.* / MAIL_* 环境变量")
	}
	stopJobs := make(chan struct{})
	runJobs := func() {
		if n, err := computeSvc.ProcessQualificationExpiries(); err != nil {
			slog.Error("处理资质到期失败", "error", err)
		} else if n > 0 {
			slog.Info("已发送资质到期通知", "count", n)
		}
		if n, err := computeSvc.RevokeExpiredAccess(); err != nil {
			slog.Error("吊销过期访问凭证失败", "error", err)
		} else if n > 0 {
			slog.Info("已吊销过期访问凭证", "count", n)
		}
		// 先向易宝补查支付结果, 再关单: 通知延迟时不至于把已付款的订单误关。
		if err := paymentSvc.RunJobs(); err != nil {
			slog.Error("易宝支付/分账/退款同步失败", "error", err)
		}
		if n, err := computeSvc.CloseExpiredUnpaidOrders(); err != nil {
			slog.Error("关闭超时未支付订单失败", "error", err)
		} else if n > 0 {
			slog.Info("已关闭超时未支付订单并释放余量", "count", n)
		}
		if n, err := opsMail.Run(sqlDB); err != nil {
			slog.Error("运营待办邮件发送失败, 下一轮重试", "error", err)
		} else if n > 0 {
			slog.Info("已发送运营待办邮件", "items", n)
		}
		if n, err := computeSvc.AutoConfirmDeliveries(); err != nil {
			slog.Error("自动确认超期未签收订单失败", "error", err)
		} else if n > 0 {
			slog.Info("已自动确认超期未签收订单", "count", n)
		}
		if n, err := computeSvc.CompleteExpiredLeases(); err != nil {
			slog.Error("处理到期租约失败", "error", err)
		} else if n > 0 {
			slog.Info("已完成到期租约并释放余量", "count", n)
		}
	}
	go func() {
		// 支付超时为 15 分钟, 用 5 分钟粒度扫描, 保证超时后最迟 5 分钟内释放余量。
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		runJobs() // 启动即跑一次: 进程重启期间到期的订单不至于要等一个周期
		for {
			select {
			case <-stopJobs:
				return
			case <-ticker.C:
				runJobs()
			}
		}
	}()

	// 存证上链 worker (T-058) 与节点探活 sweep (docs/23)。
	workerCtx, cancelWorker := context.WithCancel(context.Background())
	go blockchainSvc.RunWorker(workerCtx)
	go schedulerSvc.RunLivenessSweep(workerCtx)
	if fleetSvc != nil {
		fleetSvc.RunWorkers(workerCtx)
		go fleetSvc.RunPeriodic(workerCtx)
		// 托管到期/宽限清除(30s)、到期提醒、在租容器对账(T-087)。停机认定(T-105)未接入前观测只写日志。
		go fleetSvc.RunLeaseJobs(workerCtx)
	}

	if internalSrv != nil {
		go func() {
			slog.Info("访问网关内部接口监听", "addr", internalSrv.Addr)
			if err := internalSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				slog.Error("访问网关内部接口监听失败", "error", err)
				os.Exit(1)
			}
		}()
	}

	go func() {
		slog.Info("server starting", "port", cfg.Server.Port)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Error("server error", "error", err)
			os.Exit(1)
		}
	}()

	// Graceful shutdown
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit
	slog.Info("shutting down...")
	close(stopJobs)
	cancelWorker()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	srv.Shutdown(ctx)
	if internalSrv != nil {
		internalSrv.Shutdown(ctx)
	}
}
