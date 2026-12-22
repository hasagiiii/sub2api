package service

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"math/rand/v2"
	"strconv"
	"strings"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/config"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
	"github.com/dgraph-io/ristretto"
	"golang.org/x/sync/singleflight"
)

// MaxExpiresAt is the maximum allowed expiration date (year 2099)
// This prevents time.Time JSON serialization errors (RFC 3339 requires year <= 9999)
var MaxExpiresAt = time.Date(2099, 12, 31, 23, 59, 59, 0, time.UTC)

// MaxValidityDays is the maximum allowed validity days for subscriptions (100 years)
const MaxValidityDays = 36500

var (
	ErrSubscriptionNotFound         = infraerrors.NotFound("SUBSCRIPTION_NOT_FOUND", "subscription not found")
	ErrSubscriptionExpired          = infraerrors.Forbidden("SUBSCRIPTION_EXPIRED", "subscription has expired")
	ErrSubscriptionSuspended        = infraerrors.Forbidden("SUBSCRIPTION_SUSPENDED", "subscription is suspended")
	ErrSubscriptionAlreadyExists    = infraerrors.Conflict("SUBSCRIPTION_ALREADY_EXISTS", "subscription already exists for this user and group")
	ErrSubscriptionAssignConflict   = infraerrors.Conflict("SUBSCRIPTION_ASSIGN_CONFLICT", "subscription exists but request conflicts with existing assignment semantics")
	ErrSubscriptionNotRevoked       = infraerrors.Conflict("SUBSCRIPTION_NOT_REVOKED", "subscription is not revoked")
	ErrSubscriptionRestoreConflict  = infraerrors.Conflict("SUBSCRIPTION_RESTORE_CONFLICT", "subscription already exists for this user and group")
	ErrGroupNotSubscriptionType     = infraerrors.BadRequest("GROUP_NOT_SUBSCRIPTION_TYPE", "group is not a subscription type")
	ErrSubscriptionGroupRequired    = infraerrors.BadRequest("SUBSCRIPTION_GROUP_REQUIRED", "subscription assignment requires at least one group")
	ErrSubscriptionPlanNotFound     = infraerrors.NotFound("SUBSCRIPTION_PLAN_NOT_FOUND", "subscription plan not found")
	ErrSubscriptionPlanNoGroup      = infraerrors.BadRequest("SUBSCRIPTION_PLAN_NO_GROUP", "subscription plan has no subscription group")
	ErrInvalidInput                 = infraerrors.BadRequest("INVALID_INPUT", "at least one of resetDaily, resetWeekly, or resetMonthly must be true")
	ErrDailyLimitExceeded           = infraerrors.TooManyRequests("DAILY_LIMIT_EXCEEDED", "daily usage limit exceeded")
	ErrWeeklyLimitExceeded          = infraerrors.TooManyRequests("WEEKLY_LIMIT_EXCEEDED", "weekly usage limit exceeded")
	ErrMonthlyLimitExceeded         = infraerrors.TooManyRequests("MONTHLY_LIMIT_EXCEEDED", "monthly usage limit exceeded")
	ErrSubscriptionNilInput         = infraerrors.BadRequest("SUBSCRIPTION_NIL_INPUT", "subscription input cannot be nil")
	ErrAdjustWouldExpire            = infraerrors.BadRequest("ADJUST_WOULD_EXPIRE", "adjustment would result in expired subscription (remaining days must be > 0)")
	ErrSubscriptionUsageAmount      = infraerrors.BadRequest("SUBSCRIPTION_USAGE_AMOUNT_INVALID", "usage adjustment amount must be greater than zero")
	ErrSubscriptionUsagePlanOnly    = infraerrors.BadRequest("SUBSCRIPTION_USAGE_PLAN_REQUIRED", "usage adjustment requires a plan subscription")
	ErrSubscriptionGroupNotCovered  = infraerrors.BadRequest("SUBSCRIPTION_GROUP_NOT_COVERED", "group is not covered by this subscription")
	ErrSubscriptionUsageUnsupported = infraerrors.InternalServer("SUBSCRIPTION_USAGE_UNSUPPORTED", "per-group subscription usage is not supported")
)

// SubscriptionService 订阅服务
type SubscriptionService struct {
	groupRepo           GroupRepository
	userSubRepo         UserSubscriptionRepository
	billingCacheService *BillingCacheService
	entClient           *dbent.Client

	// L1 缓存：加速中间件热路径的订阅查询
	subCacheL1     *ristretto.Cache
	subCacheGroup  singleflight.Group
	subCacheTTL    time.Duration
	subCacheJitter int // 抖动百分比

	maintenanceQueue *SubscriptionMaintenanceQueue
	now              func() time.Time
}

// NewSubscriptionService 创建订阅服务
func NewSubscriptionService(groupRepo GroupRepository, userSubRepo UserSubscriptionRepository, billingCacheService *BillingCacheService, entClient *dbent.Client, cfg *config.Config) *SubscriptionService {
	svc := &SubscriptionService{
		groupRepo:           groupRepo,
		userSubRepo:         userSubRepo,
		billingCacheService: billingCacheService,
		entClient:           entClient,
		now:                 time.Now,
	}
	svc.initSubCache(cfg)
	svc.initMaintenanceQueue(cfg)
	svc.StartSubCacheInvalidationSubscriber(context.Background())
	return svc
}

func (s *SubscriptionService) initMaintenanceQueue(cfg *config.Config) {
	if cfg == nil {
		return
	}
	mc := cfg.SubscriptionMaintenance
	if mc.WorkerCount <= 0 || mc.QueueSize <= 0 {
		return
	}
	s.maintenanceQueue = NewSubscriptionMaintenanceQueue(mc.WorkerCount, mc.QueueSize)
}

// Stop stops the maintenance worker pool.
func (s *SubscriptionService) Stop() {
	if s == nil {
		return
	}
	if s.maintenanceQueue != nil {
		s.maintenanceQueue.Stop()
	}
}

// initSubCache 初始化订阅 L1 缓存
func (s *SubscriptionService) initSubCache(cfg *config.Config) {
	if cfg == nil {
		return
	}
	sc := cfg.SubscriptionCache
	if sc.L1Size <= 0 || sc.L1TTLSeconds <= 0 {
		return
	}
	cache, err := ristretto.NewCache(&ristretto.Config{
		NumCounters: int64(sc.L1Size) * 10,
		MaxCost:     int64(sc.L1Size),
		BufferItems: 64,
	})
	if err != nil {
		log.Printf("Warning: failed to init subscription L1 cache: %v", err)
		return
	}
	s.subCacheL1 = cache
	s.subCacheTTL = time.Duration(sc.L1TTLSeconds) * time.Second
	s.subCacheJitter = sc.JitterPercent
}

// subCacheKey 生成订阅缓存 key（热路径，避免 fmt.Sprintf 开销）
func subCacheKey(userID, groupID int64) string {
	return "sub:" + strconv.FormatInt(userID, 10) + ":" + strconv.FormatInt(groupID, 10)
}

// jitteredTTL 为 TTL 添加抖动，避免集中过期
func (s *SubscriptionService) jitteredTTL(ttl time.Duration) time.Duration {
	if ttl <= 0 || s.subCacheJitter <= 0 {
		return ttl
	}
	pct := s.subCacheJitter
	if pct > 100 {
		pct = 100
	}
	delta := float64(pct) / 100
	factor := 1 - delta + rand.Float64()*(2*delta)
	if factor <= 0 {
		return ttl
	}
	return time.Duration(float64(ttl) * factor)
}

// InvalidateSubCache 失效指定用户+分组的订阅 L1 缓存
func (s *SubscriptionService) InvalidateSubCache(userID, groupID int64) {
	if s.subCacheL1 == nil {
		return
	}
	s.subCacheL1.Del(subCacheKey(userID, groupID))
}

// InvalidateSubCacheSync 失效订阅 L1 缓存并等待 Ristretto 删除操作生效。
func (s *SubscriptionService) InvalidateSubCacheSync(userID, groupID int64) {
	s.invalidateSubCacheKeySync(subCacheKey(userID, groupID))
}

func (s *SubscriptionService) invalidateSubCacheKeySync(key string) {
	if s.subCacheL1 == nil {
		return
	}
	s.subCacheL1.Del(key)
	s.subCacheL1.Wait()
}

// StartSubCacheInvalidationSubscriber 启动跨实例订阅 L1 缓存失效订阅。
func (s *SubscriptionService) StartSubCacheInvalidationSubscriber(ctx context.Context) {
	if s.billingCacheService == nil || s.subCacheL1 == nil {
		return
	}
	if err := s.billingCacheService.SubscribeSubscriptionCacheInvalidation(ctx, func(cacheKey string) {
		s.invalidateSubCacheKeySync(cacheKey)
	}); err != nil {
		log.Printf("Warning: failed to start subscription cache invalidation subscriber: %v", err)
	}
}

// invalidateSubscriptionCaches 失效一条订阅涉及的所有缓存。
//
// 两类缓存的键维度不同，必须区别对待：
//   - L1 查找索引 sub:{uid}:{gid} 是"由用户+分组找订阅"的索引，订阅覆盖几个分
//     组就有几个入口，必须逐个失效，漏掉任何一个都会让该分组继续命中旧订阅。
//   - 额度池计数器按订阅 ID 寻址，只有一份。
func (s *SubscriptionService) invalidateSubscriptionCaches(sub *UserSubscription) error {
	if sub == nil {
		return nil
	}
	for _, groupID := range sub.CoveredGroupIDs() {
		s.InvalidateSubCacheSync(sub.UserID, groupID)
	}
	if s.billingCacheService == nil {
		return nil
	}

	cacheCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.billingCacheService.InvalidateSubscription(cacheCtx, sub.UserID, sub.ID); err != nil {
		return fmt.Errorf("invalidate billing subscription cache: %w", err)
	}
	for _, groupID := range sub.CoveredGroupIDs() {
		if err := s.billingCacheService.PublishSubscriptionCacheInvalidation(cacheCtx, subCacheKey(sub.UserID, groupID)); err != nil {
			return fmt.Errorf("publish subscription cache invalidation: %w", err)
		}
	}
	return nil
}

// invalidateCoveredGroupLookups 只清理 L1 的 (用户, 分组) → 订阅 查找入口。
//
// 用于"发放已由他处完成"的场景：额度池计数器由完成方负责失效，本进程只需确保
// 自己的查找索引不再返回过期结果，因此不查库。
func (s *SubscriptionService) invalidateCoveredGroupLookups(userID int64, groupIDs []int64) {
	for _, groupID := range groupIDs {
		if groupID > 0 {
			s.InvalidateSubCacheSync(userID, groupID)
		}
	}
}

// AssignSubscriptionInput 分配订阅输入
type AssignSubscriptionInput struct {
	UserID int64
	// GroupID 是主分组（展示用代表分组）。
	GroupID int64
	// GroupIDs 是订阅要覆盖的全部分组，它们共享这条订阅的一份额度池。
	// 为空时视为只覆盖 GroupID，对应后台手动分配单分组订阅的场景。
	GroupIDs []int64
	// PlanID 是来源套餐；限额从它实时读取。nil 表示手动分配，按分组限额走。
	PlanID       *int64
	ValidityDays int
	AssignedBy   int64
	Notes        string
}

// coveredGroupIDs 返回本次分配要覆盖的分组，主分组置首位并去重。
func (in *AssignSubscriptionInput) coveredGroupIDs() []int64 {
	if in == nil {
		return nil
	}
	ordered := make([]int64, 0, len(in.GroupIDs)+1)
	if in.GroupID > 0 {
		ordered = append(ordered, in.GroupID)
	}
	ordered = append(ordered, in.GroupIDs...)

	seen := make(map[int64]struct{}, len(ordered))
	out := make([]int64, 0, len(ordered))
	for _, id := range ordered {
		if id <= 0 {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

// resolvePlanAssignment 把"只指定了套餐"的分配输入补全为完整的分配参数。
//
// 管理员分配套餐时只选套餐，分组集合与有效期都从套餐读取：
//   - 覆盖分组取套餐的分组列表（空数组的存量套餐回退主分组），它决定这份额度池
//     可以用在哪些分组上；
//   - 有效期未显式填写时取套餐自身时长，使"管理员分配套餐"与"用户自行购买"拿到
//     一致的权益。
//
// 限额刻意不在此处快照，订阅只记 plan_id：判定时实时回查套餐，管理员之后调整套餐
// 限额会立即对已分配的订阅生效。
func (s *SubscriptionService) resolvePlanAssignment(ctx context.Context, input *AssignSubscriptionInput) error {
	if input == nil || input.PlanID == nil || *input.PlanID <= 0 {
		return nil
	}
	// 调用方已给出覆盖集合时不要覆写：支付履约按订单下单时的分组快照发放，套餐
	// 之后被改绑不能改变已付款订单的履约范围。
	if len(input.GroupIDs) > 0 {
		return nil
	}
	if s.entClient == nil {
		return ErrSubscriptionPlanNotFound
	}
	plan, err := s.entClient.SubscriptionPlan.Get(ctx, *input.PlanID)
	if err != nil {
		return ErrSubscriptionPlanNotFound
	}
	return applyPlanAssignment(input, plan)
}

// applyPlanAssignment 把套餐的分组与时长写入分配输入。
func applyPlanAssignment(input *AssignSubscriptionInput, plan *dbent.SubscriptionPlan) error {
	groupIDs := PlanGroupIDs(plan)
	if len(groupIDs) == 0 {
		return ErrSubscriptionPlanNoGroup
	}
	input.GroupID = groupIDs[0]
	input.GroupIDs = groupIDs
	if input.ValidityDays <= 0 {
		input.ValidityDays = psComputeValidityDays(plan.ValidityDays, plan.ValidityUnit)
	}
	return nil
}

// validateAssignGroups 校验本次分配覆盖的每个分组都存在且为订阅型。
//
// 必须逐个校验而非只看主分组：套餐打包的分组里只要有一个不是订阅型，这条订阅就会
// 在那个分组上放出没有限额依据的流量。
func (s *SubscriptionService) validateAssignGroups(ctx context.Context, input *AssignSubscriptionInput) error {
	groupIDs := input.coveredGroupIDs()
	if len(groupIDs) == 0 {
		return ErrSubscriptionGroupRequired
	}
	for _, groupID := range groupIDs {
		group, err := s.groupRepo.GetByID(ctx, groupID)
		if err != nil {
			return fmt.Errorf("group not found: %w", err)
		}
		if !group.IsSubscriptionType() {
			return ErrGroupNotSubscriptionType
		}
	}
	return nil
}

// findAssignTargetSubscription 定位本次分配可以复用的订阅，找不到时返回 (nil, nil)。
//
// 查找维度必须与迁移 245 的两个部分唯一索引一致：
//   - 按套餐分配用 (user, plan)。若误按分组查找，"另一个也覆盖该分组的套餐订阅"
//     会被当成同一条而被错误续期，管理员想分配的那个套餐反而没发出去。
//   - 手动分配用 (user, group) 且限定 plan_id IS NULL。若误命中套餐订阅，管理员的
//     手动分配就会去延长一条用户花钱买来的订阅。
func (s *SubscriptionService) findAssignTargetSubscription(ctx context.Context, input *AssignSubscriptionInput) (*UserSubscription, error) {
	var (
		sub *UserSubscription
		err error
	)
	if input.PlanID != nil && *input.PlanID > 0 {
		sub, err = s.userSubRepo.GetByUserIDAndPlanID(ctx, input.UserID, *input.PlanID)
	} else {
		sub, err = s.userSubRepo.GetManualByUserIDAndGroupID(ctx, input.UserID, input.GroupID)
	}
	if err != nil {
		if errors.Is(err, ErrSubscriptionNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return sub, nil
}

// AssignSubscription 分配订阅给用户（不允许重复分配）。
//
// input 可以按分组分配（只给 GroupID），也可以按套餐分配（只给 PlanID，分组与
// 有效期从套餐解析）。按套餐分配出来的订阅与用户自行购买的完全同构：一条订阅覆盖
// 套餐的全部分组、共享套餐的一份限额。
func (s *SubscriptionService) AssignSubscription(ctx context.Context, input *AssignSubscriptionInput) (*UserSubscription, error) {
	if err := s.resolvePlanAssignment(ctx, input); err != nil {
		return nil, err
	}
	sub, _, err := s.assignSubscriptionWithReuse(ctx, input)
	if err != nil {
		return nil, err
	}
	return sub, nil
}

// AssignOrExtendSubscription 分配或续期订阅（用于兑换码等场景）
// 如果用户已有同分组的订阅：
//   - 未过期：从当前过期时间累加天数
//   - 已过期：从当前时间开始计算新的过期时间，并激活订阅
//
// 如果没有订阅：创建新订阅
func (s *SubscriptionService) AssignOrExtendSubscription(ctx context.Context, input *AssignSubscriptionInput) (*UserSubscription, bool, error) {
	return s.assignOrExtendSubscription(ctx, input, false)
}

func (s *SubscriptionService) assignOrExtendSubscription(ctx context.Context, input *AssignSubscriptionInput, deferCacheInvalidation bool) (*UserSubscription, bool, error) {
	if err := s.resolvePlanAssignment(ctx, input); err != nil {
		return nil, false, err
	}
	// 检查覆盖的每个分组都存在且为订阅类型
	if err := s.validateAssignGroups(ctx, input); err != nil {
		return nil, false, err
	}

	// 查询是否已有订阅。查找维度必须与唯一约束一致（见迁移 245），细节见
	// findAssignTargetSubscription。
	existingSub, err := s.findAssignTargetSubscription(ctx, input)
	if err != nil {
		// 查询失败不应阻断发放：按"无既有订阅"继续，唯一索引会兜住重复创建。
		existingSub = nil
	}

	validityDays := input.ValidityDays
	if validityDays <= 0 {
		validityDays = 30
	}
	if validityDays > MaxValidityDays {
		validityDays = MaxValidityDays
	}

	// 已有订阅，执行续期（在事务中完成所有更新）
	if existingSub != nil {
		if err := s.updateExistingSubscriptionTerm(ctx, existingSub.ID, validityDays, input.Notes, false); err != nil {
			return nil, false, err
		}
		// 套餐的分组构成可能在两次购买之间被改过，续期时把覆盖集合同步到最新，
		// 否则续了期却还停留在旧的分组范围上。
		//
		// 仅当调用方显式给出了覆盖集合（即套餐驱动的发放）才同步：手动分配的
		// 覆盖集合本就只有主分组，重写一遍没有意义。
		if len(input.GroupIDs) > 0 {
			if err := s.userSubRepo.ReplaceCoveredGroups(ctx, existingSub.ID, input.coveredGroupIDs()); err != nil {
				return nil, false, fmt.Errorf("sync subscription covered groups: %w", err)
			}
		}

		// 返回更新后的订阅
		sub, err := s.userSubRepo.GetByID(ctx, existingSub.ID)
		if err != nil {
			return nil, false, err
		}
		// 失效缓存需在覆盖集合同步之后：按最新的分组集合清理 L1 索引入口。
		s.maybeInvalidateAssignmentCaches(sub, deferCacheInvalidation)
		return sub, true, nil // true 表示是续期
	}

	// 没有订阅，创建新订阅
	sub, err := s.createSubscription(ctx, input)
	if err != nil {
		return nil, false, err
	}

	// 失效订阅缓存
	s.maybeInvalidateAssignmentCaches(sub, deferCacheInvalidation)

	return sub, false, nil // false 表示是新建
}

// maybeInvalidateAssignmentCaches 分配/续期后失效缓存。
//
// 接收整条订阅而非 (用户, 分组)：额度池计数器按订阅 ID 寻址，而 L1 查找索引要
// 按覆盖的每个分组逐个清理，只有订阅对象同时提供这两项信息。
func (s *SubscriptionService) maybeInvalidateAssignmentCaches(sub *UserSubscription, deferred bool) {
	// Payment fulfillment owns an outer transaction and performs a synchronous
	// invalidation after commit. Invalidating inside that transaction can reload
	// the pre-commit subscription into cache.
	if deferred || sub == nil {
		return
	}

	for _, groupID := range sub.CoveredGroupIDs() {
		s.InvalidateSubCache(sub.UserID, groupID)
	}
	if s.billingCacheService != nil {
		userID, subscriptionID := sub.UserID, sub.ID
		go func() {
			cacheCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = s.billingCacheService.InvalidateSubscription(cacheCtx, userID, subscriptionID)
		}()
	}
}

func (s *SubscriptionService) updateExistingSubscriptionTerm(
	ctx context.Context,
	subscriptionID int64,
	validityDays int,
	notes string,
	assignmentSemantics bool,
) error {
	return s.withSubscriptionUpdateTx(ctx, func(txCtx context.Context) error {
		existingSub, err := s.userSubRepo.GetByIDForUpdate(txCtx, subscriptionID)
		if err != nil {
			return fmt.Errorf("lock subscription for renewal: %w", err)
		}
		if assignmentSemantics && existingSub.Status == SubscriptionStatusSuspended {
			return nil
		}

		now := time.Now()
		if s.now != nil {
			now = s.now()
		}
		isExpired := !existingSub.ExpiresAt.After(now)
		if assignmentSemantics {
			isExpired = existingSub.Status == SubscriptionStatusExpired ||
				(existingSub.Status != SubscriptionStatusSuspended && !existingSub.ExpiresAt.After(now))
		}
		newExpiresAt := existingSub.ExpiresAt.AddDate(0, 0, validityDays)
		if isExpired {
			newExpiresAt = now.AddDate(0, 0, validityDays)
		}
		if newExpiresAt.After(MaxExpiresAt) {
			newExpiresAt = MaxExpiresAt
		}
		if assignmentSemantics && strings.TrimSpace(existingSub.Notes) == strings.TrimSpace(notes) {
			notes = ""
		}

		if isExpired {
			renewed := renewedSubscriptionTerm(existingSub, notes, now, newExpiresAt)
			if err := s.userSubRepo.Update(txCtx, renewed); err != nil {
				return fmt.Errorf("renew expired subscription: %w", err)
			}
			return nil
		}

		// 更新过期时间
		if err := s.userSubRepo.ExtendExpiry(txCtx, existingSub.ID, newExpiresAt); err != nil {
			return fmt.Errorf("extend subscription: %w", err)
		}

		// 如果订阅被暂停，恢复为 active 状态
		if existingSub.Status != SubscriptionStatusActive {
			if err := s.userSubRepo.UpdateStatus(txCtx, existingSub.ID, SubscriptionStatusActive); err != nil {
				return fmt.Errorf("update subscription status: %w", err)
			}
		}

		// 追加备注
		if notes != "" {
			if err := s.userSubRepo.UpdateNotes(txCtx, existingSub.ID, appendSubscriptionNotes(existingSub.Notes, notes)); err != nil {
				return fmt.Errorf("update subscription notes: %w", err)
			}
		}

		return nil
	})
}

func (s *SubscriptionService) withSubscriptionUpdateTx(ctx context.Context, fn func(context.Context) error) error {
	if dbent.TxFromContext(ctx) != nil {
		return fn(ctx)
	}
	if s.entClient == nil {
		return fn(ctx)
	}

	tx, err := s.entClient.Tx(ctx)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	txCtx := dbent.NewTxContext(ctx, tx)

	if err := fn(txCtx); err != nil {
		_ = tx.Rollback()
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit transaction: %w", err)
	}
	return nil
}

func renewedSubscriptionTerm(existingSub *UserSubscription, notes string, startsAt, expiresAt time.Time) *UserSubscription {
	renewed := *existingSub
	// 日/周/月窗口都从新周期起点滚动（日窗口每 24 小时在购买时刻刷新）。
	dailyWindowStart := startsAt
	periodicWindowStart := startsAt
	renewed.StartsAt = startsAt
	renewed.ExpiresAt = expiresAt
	renewed.Status = SubscriptionStatusActive
	renewed.DailyWindowStart = &dailyWindowStart
	renewed.WeeklyWindowStart = &periodicWindowStart
	renewed.MonthlyWindowStart = &periodicWindowStart
	renewed.DailyUsageUSD = 0
	renewed.WeeklyUsageUSD = 0
	renewed.MonthlyUsageUSD = 0
	renewed.Notes = appendSubscriptionNotes(existingSub.Notes, notes)
	return &renewed
}

func appendSubscriptionNotes(existingNotes, newNotes string) string {
	if newNotes == "" {
		return existingNotes
	}
	if existingNotes == "" {
		return newNotes
	}
	return existingNotes + "\n" + newNotes
}

// createSubscription 创建新订阅（内部方法）
func (s *SubscriptionService) createSubscription(ctx context.Context, input *AssignSubscriptionInput) (*UserSubscription, error) {
	validityDays := input.ValidityDays
	if validityDays <= 0 {
		validityDays = 30
	}
	if validityDays > MaxValidityDays {
		validityDays = MaxValidityDays
	}

	now := time.Now()
	expiresAt := now.AddDate(0, 0, validityDays)
	if expiresAt.After(MaxExpiresAt) {
		expiresAt = MaxExpiresAt
	}

	sub := &UserSubscription{
		UserID:  input.UserID,
		GroupID: input.GroupID,
		PlanID:  input.PlanID,
		// 覆盖分组决定这份额度池能用在哪些分组上，必须随订阅一起落库。
		GroupIDs:   input.coveredGroupIDs(),
		StartsAt:   now,
		ExpiresAt:  expiresAt,
		Status:     SubscriptionStatusActive,
		AssignedAt: now,
		Notes:      input.Notes,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	// 只有当 AssignedBy > 0 时才设置（0 表示系统分配，如兑换码）
	if input.AssignedBy > 0 {
		sub.AssignedBy = &input.AssignedBy
	}

	if err := s.userSubRepo.Create(ctx, sub); err != nil {
		return nil, err
	}

	// 重新获取完整订阅信息（包含关联）
	return s.userSubRepo.GetByID(ctx, sub.ID)
}

// BulkAssignSubscriptionInput 批量分配订阅输入
type BulkAssignSubscriptionInput struct {
	UserIDs []int64
	// GroupID 是按分组分配时的目标分组；按套餐分配时留空，由 PlanID 解析得出。
	GroupID int64
	// PlanID 非空表示按套餐分配：每个用户各得一条覆盖该套餐全部分组的订阅。
	PlanID       *int64
	ValidityDays int
	AssignedBy   int64
	Notes        string
}

// BulkAssignResult 批量分配结果
type BulkAssignResult struct {
	SuccessCount  int
	CreatedCount  int
	ReusedCount   int
	FailedCount   int
	Subscriptions []UserSubscription
	Errors        []string
	Statuses      map[int64]string
}

// BulkAssignSubscription 批量分配订阅
func (s *SubscriptionService) BulkAssignSubscription(ctx context.Context, input *BulkAssignSubscriptionInput) (*BulkAssignResult, error) {
	result := &BulkAssignResult{
		Subscriptions: make([]UserSubscription, 0),
		Errors:        make([]string, 0),
		Statuses:      make(map[int64]string),
	}

	// 套餐只解析一次：既省掉每个用户一次套餐查询，也保证这一批用户拿到的分组集合
	// 与有效期完全一致——中途有人改了套餐也不会让同一批分配出现两种权益。
	resolved := &AssignSubscriptionInput{
		GroupID:      input.GroupID,
		PlanID:       input.PlanID,
		ValidityDays: input.ValidityDays,
	}
	if err := s.resolvePlanAssignment(ctx, resolved); err != nil {
		return nil, err
	}

	for _, userID := range input.UserIDs {
		sub, reused, err := s.assignSubscriptionWithReuse(ctx, &AssignSubscriptionInput{
			UserID:       userID,
			GroupID:      resolved.GroupID,
			GroupIDs:     resolved.GroupIDs,
			PlanID:       resolved.PlanID,
			ValidityDays: resolved.ValidityDays,
			AssignedBy:   input.AssignedBy,
			Notes:        input.Notes,
		})
		if err != nil {
			result.FailedCount++
			result.Errors = append(result.Errors, fmt.Sprintf("user %d: %v", userID, err))
			result.Statuses[userID] = "failed"
		} else {
			result.SuccessCount++
			result.Subscriptions = append(result.Subscriptions, *sub)
			if reused {
				result.ReusedCount++
				result.Statuses[userID] = "reused"
			} else {
				result.CreatedCount++
				result.Statuses[userID] = "created"
			}
		}
	}

	return result, nil
}

func (s *SubscriptionService) assignSubscriptionWithReuse(ctx context.Context, input *AssignSubscriptionInput) (*UserSubscription, bool, error) {
	// 检查覆盖的每个分组都存在且为订阅类型
	if err := s.validateAssignGroups(ctx, input); err != nil {
		return nil, false, err
	}

	// 检查是否已存在同来源的订阅；若已存在，则按幂等成功返回现有订阅
	sub, err := s.findAssignTargetSubscription(ctx, input)
	if err != nil {
		return nil, false, err
	}
	if sub != nil {
		now := time.Now()
		if sub.Status == SubscriptionStatusExpired ||
			(sub.Status != SubscriptionStatusSuspended && !sub.ExpiresAt.After(now)) {
			validityDays := normalizeAssignValidityDays(input.ValidityDays)
			if err := s.updateExistingSubscriptionTerm(ctx, sub.ID, validityDays, input.Notes, true); err != nil {
				return nil, false, err
			}
			// 套餐的分组构成可能在两次分配之间被改过，续期时把覆盖集合同步到最新，
			// 否则续了期却还停留在旧的分组范围上。手动分配的覆盖集合本就只有主分组，
			// 调用方不会给出集合，这里也就不重写。
			if len(input.GroupIDs) > 0 {
				if err := s.userSubRepo.ReplaceCoveredGroups(ctx, sub.ID, input.coveredGroupIDs()); err != nil {
					return nil, false, fmt.Errorf("sync subscription covered groups: %w", err)
				}
			}
			renewed, getErr := s.userSubRepo.GetByID(ctx, sub.ID)
			if getErr != nil {
				return nil, false, getErr
			}
			s.maybeInvalidateAssignmentCaches(renewed, false)
			return renewed, true, nil
		}
		if conflictReason, conflict := detectAssignSemanticConflict(sub, input); conflict {
			return nil, false, ErrSubscriptionAssignConflict.WithMetadata(map[string]string{
				"conflict_reason": conflictReason,
			})
		}
		return sub, true, nil
	}

	created, err := s.createSubscription(ctx, input)
	if err != nil {
		return nil, false, err
	}

	// 失效订阅缓存。必须按整条订阅失效：额度池计数器按订阅 ID 寻址，而 L1 查找索引
	// 要按覆盖的每个分组逐个清理，只传主分组会漏掉套餐里的其余分组。
	s.maybeInvalidateAssignmentCaches(created, false)

	return created, false, nil
}

func detectAssignSemanticConflict(existing *UserSubscription, input *AssignSubscriptionInput) (string, bool) {
	if existing == nil || input == nil {
		return "", false
	}

	normalizedDays := normalizeAssignValidityDays(input.ValidityDays)
	if !existing.StartsAt.IsZero() {
		expectedExpiresAt := existing.StartsAt.AddDate(0, 0, normalizedDays)
		if expectedExpiresAt.After(MaxExpiresAt) {
			expectedExpiresAt = MaxExpiresAt
		}
		if !existing.ExpiresAt.Equal(expectedExpiresAt) {
			return "validity_days_mismatch", true
		}
	}

	existingNotes := strings.TrimSpace(existing.Notes)
	inputNotes := strings.TrimSpace(input.Notes)
	if existingNotes != inputNotes {
		return "notes_mismatch", true
	}

	return "", false
}

func normalizeAssignValidityDays(days int) int {
	if days <= 0 {
		days = 30
	}
	if days > MaxValidityDays {
		days = MaxValidityDays
	}
	return days
}

// RevokeSubscription 撤销订阅
func (s *SubscriptionService) RevokeSubscription(ctx context.Context, subscriptionID int64) error {
	// 先获取订阅信息用于失效缓存
	sub, err := s.userSubRepo.GetByID(ctx, subscriptionID)
	if err != nil {
		return err
	}

	if err := s.userSubRepo.Delete(ctx, subscriptionID); err != nil {
		return err
	}

	if err := s.invalidateSubscriptionCaches(sub); err != nil {
		return err
	}

	return nil
}

// RestoreSubscription 恢复已撤销订阅
func (s *SubscriptionService) RestoreSubscription(ctx context.Context, subscriptionID int64) (*UserSubscription, error) {
	sub, err := s.userSubRepo.GetByIDIncludeDeleted(ctx, subscriptionID)
	if err != nil {
		return nil, err
	}
	if sub.DeletedAt == nil {
		return nil, ErrSubscriptionNotRevoked
	}

	// 恢复会把这一行重新变回未删除，因此冲突判定必须与迁移 245 的两个部分唯一索引
	// 对齐：套餐订阅按 (user, plan)、手动分配按 (user, group) 且 plan_id IS NULL。
	//
	// 一律按分组判断会误拦：允许两个都覆盖同一分组的套餐并存后，"另一个套餐的订阅"
	// 与本行并不冲突，却会让恢复失败。
	conflicting, err := s.findAssignTargetSubscription(ctx, &AssignSubscriptionInput{
		UserID:  sub.UserID,
		GroupID: sub.GroupID,
		PlanID:  sub.PlanID,
	})
	if err != nil {
		return nil, err
	}
	if conflicting != nil && conflicting.ID != sub.ID {
		return nil, ErrSubscriptionRestoreConflict
	}

	restoredStatus := sub.Status
	now := time.Now()
	if restoredStatus == SubscriptionStatusActive && !sub.ExpiresAt.After(now) {
		restoredStatus = SubscriptionStatusExpired
	}

	restored, err := s.userSubRepo.Restore(ctx, subscriptionID, restoredStatus)
	if err != nil {
		return nil, err
	}

	if err := s.invalidateSubscriptionCaches(restored); err != nil {
		return nil, err
	}
	return restored, nil
}

// ExtendSubscription 调整订阅时长（正数延长，负数缩短）
func (s *SubscriptionService) ExtendSubscription(ctx context.Context, subscriptionID int64, days int) (*UserSubscription, error) {
	err := s.withSubscriptionUpdateTx(ctx, func(txCtx context.Context) error {
		// Lock the row before reading its expiry. Without this lock, concurrent
		// adjustments can both calculate from the same stale expiry and lose one
		// of the updates when they write the absolute timestamp.
		sub, err := s.userSubRepo.GetByIDForUpdate(txCtx, subscriptionID)
		if err != nil {
			return ErrSubscriptionNotFound
		}

		// 限制调整天数范围
		if days > MaxValidityDays {
			days = MaxValidityDays
		}
		if days < -MaxValidityDays {
			days = -MaxValidityDays
		}

		now := time.Now()
		if s.now != nil {
			now = s.now()
		}
		isExpired := !sub.ExpiresAt.After(now)

		// 如果订阅已过期，不允许负向调整
		if isExpired && days < 0 {
			return infraerrors.BadRequest("CANNOT_SHORTEN_EXPIRED", "cannot shorten an expired subscription")
		}

		// 计算新的过期时间
		var newExpiresAt time.Time
		if isExpired {
			// 已过期：从当前时间开始增加天数
			newExpiresAt = now.AddDate(0, 0, days)
		} else {
			// 未过期：从原过期时间增加/减少天数
			newExpiresAt = sub.ExpiresAt.AddDate(0, 0, days)
		}

		if newExpiresAt.After(MaxExpiresAt) {
			newExpiresAt = MaxExpiresAt
		}

		// 检查新的过期时间必须大于当前时间
		if !newExpiresAt.After(now) {
			return ErrAdjustWouldExpire
		}

		if err := s.userSubRepo.ExtendExpiry(txCtx, subscriptionID, newExpiresAt); err != nil {
			return err
		}

		// 如果订阅已过期，恢复为active状态
		if sub.Status == SubscriptionStatusExpired {
			if err := s.userSubRepo.UpdateStatus(txCtx, subscriptionID, SubscriptionStatusActive); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	sub, err := s.userSubRepo.GetByID(ctx, subscriptionID)
	if err != nil {
		return nil, err
	}

	// 失效订阅缓存
	s.InvalidateSubCache(sub.UserID, sub.GroupID)
	if s.billingCacheService != nil {
		userID, groupID := sub.UserID, sub.GroupID
		go func() {
			cacheCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = s.billingCacheService.InvalidateSubscription(cacheCtx, userID, groupID)
		}()
	}

	return sub, nil
}

// GetByID 根据ID获取订阅
func (s *SubscriptionService) GetByID(ctx context.Context, id int64) (*UserSubscription, error) {
	return s.userSubRepo.GetByID(ctx, id)
}

// GetActiveSubscription 获取用户对特定分组的有效订阅
// 使用 L1 缓存 + singleflight 加速中间件热路径。
// 返回缓存对象的浅拷贝，调用方可安全修改字段而不会污染缓存或触发 data race。
func (s *SubscriptionService) GetActiveSubscription(ctx context.Context, userID, groupID int64) (*UserSubscription, error) {
	key := subCacheKey(userID, groupID)

	// L1 缓存命中：返回浅拷贝
	if s.subCacheL1 != nil {
		if v, ok := s.subCacheL1.Get(key); ok {
			if sub, ok := v.(*UserSubscription); ok {
				return s.refreshCachedSubscriptionPlan(ctx, cloneUserSubscription(sub)), nil
			}
		}
	}

	// singleflight 防止并发击穿
	value, err, _ := s.subCacheGroup.Do(key, func() (any, error) {
		sub, err := s.userSubRepo.GetActiveByUserIDAndGroupID(ctx, userID, groupID)
		if err != nil {
			return nil, err // 直接透传 repo 已翻译的错误（NotFound → ErrSubscriptionNotFound，其他错误原样返回）
		}
		// 写入 L1 缓存
		if s.subCacheL1 != nil {
			_ = s.subCacheL1.SetWithTTL(key, sub, 1, s.jitteredTTL(s.subCacheTTL))
		}
		return sub, nil
	})
	if err != nil {
		return nil, err
	}
	// singleflight 返回的也是缓存指针，需要浅拷贝
	sub, ok := value.(*UserSubscription)
	if !ok || sub == nil {
		return nil, ErrSubscriptionNotFound
	}
	return cloneUserSubscription(sub), nil
}

// refreshCachedSubscriptionPlan keeps package limits live even while the
// user/group lookup remains in the L1 cache. Administrators can change a plan
// limit after a subscription was issued, and the next request must observe it
// without waiting for the lookup TTL to expire.
func (s *SubscriptionService) refreshCachedSubscriptionPlan(ctx context.Context, sub *UserSubscription) *UserSubscription {
	if s == nil || sub == nil || sub.PlanID == nil || *sub.PlanID <= 0 || s.entClient == nil {
		return sub
	}
	plan, err := s.entClient.SubscriptionPlan.Get(ctx, *sub.PlanID)
	if err != nil {
		return sub
	}
	sub.PlanName = plan.Name
	sub.PlanLimits = SubscriptionLimits{
		DailyLimitUSD:   plan.DailyLimitUsd,
		WeeklyLimitUSD:  plan.WeeklyLimitUsd,
		MonthlyLimitUSD: plan.MonthlyLimitUsd,
	}
	return sub
}

func cloneUserSubscription(sub *UserSubscription) *UserSubscription {
	if sub == nil {
		return nil
	}
	cp := *sub
	cp.GroupIDs = append([]int64(nil), sub.GroupIDs...)
	cp.GroupNames = append([]string(nil), sub.GroupNames...)
	cp.GroupLimits = append([]SubscriptionGroupLimit(nil), sub.GroupLimits...)
	if sub.GroupUsages != nil {
		cp.GroupUsages = make(map[int64]SubscriptionGroupUsage, len(sub.GroupUsages))
		for groupID, usage := range sub.GroupUsages {
			cp.GroupUsages[groupID] = usage
		}
	}
	return &cp
}

// ListUserSubscriptions 获取用户的所有订阅
func (s *SubscriptionService) ListUserSubscriptions(ctx context.Context, userID int64) ([]UserSubscription, error) {
	subs, err := s.userSubRepo.ListByUserID(ctx, userID)
	if err != nil {
		return nil, err
	}
	normalizeExpiredWindows(subs)
	normalizeSubscriptionStatus(subs)
	return subs, nil
}

// ListActiveUserSubscriptions 获取用户的所有有效订阅
func (s *SubscriptionService) ListActiveUserSubscriptions(ctx context.Context, userID int64) ([]UserSubscription, error) {
	subs, err := s.userSubRepo.ListActiveByUserID(ctx, userID)
	if err != nil {
		return nil, err
	}
	normalizeExpiredWindows(subs)
	return subs, nil
}

// ListGroupSubscriptions 获取分组的所有订阅
func (s *SubscriptionService) ListGroupSubscriptions(ctx context.Context, groupID int64, page, pageSize int) ([]UserSubscription, *pagination.PaginationResult, error) {
	params := pagination.PaginationParams{Page: page, PageSize: pageSize}
	subs, pag, err := s.userSubRepo.ListByGroupID(ctx, groupID, params)
	if err != nil {
		return nil, nil, err
	}
	normalizeExpiredWindows(subs)
	normalizeSubscriptionStatus(subs)
	return subs, pag, nil
}

// List 获取所有订阅（分页，支持筛选和排序）
func (s *SubscriptionService) List(ctx context.Context, page, pageSize int, userID, groupID *int64, status, platform, sortBy, sortOrder string) ([]UserSubscription, *pagination.PaginationResult, error) {
	params := pagination.PaginationParams{Page: page, PageSize: pageSize}
	subs, pag, err := s.userSubRepo.List(ctx, params, userID, groupID, status, platform, sortBy, sortOrder)
	if err != nil {
		return nil, nil, err
	}
	normalizeExpiredWindows(subs)
	normalizeSubscriptionStatus(subs)
	return subs, pag, nil
}

// normalizeExpiredWindows 将已过期窗口的数据清零（仅影响返回数据，不影响数据库）
// 这确保前端显示正确的当前窗口状态，而不是过期窗口的历史数据
func normalizeExpiredWindows(subs []UserSubscription) {
	normalizeExpiredWindowsAt(subs, time.Now())
}

func normalizeExpiredWindowsAt(subs []UserSubscription, now time.Time) {
	for i := range subs {
		normalizeSubscriptionWindowsAt(&subs[i], now)
	}
}

func normalizeSubscriptionWindowsAt(sub *UserSubscription, now time.Time) {
	// 日窗口过期：清零展示数据；未过期时把锚点换算为当前窗口起点，
	// 保证前端按“起点+24h”展示的重置时间与实际刷新时刻一致。
	if sub.canAutomaticallyResetDailyAt(now) {
		sub.DailyWindowStart = nil
		sub.DailyUsageUSD = 0
	} else {
		sub.DailyWindowStart = sub.canonicalDailyWindowStart(sub.DailyWindowStart)
	}
	// 周窗口过期：清零展示数据
	if sub.canAutomaticallyResetWeeklyAt(now) {
		sub.WeeklyWindowStart = nil
		sub.WeeklyUsageUSD = 0
	}
	// 月窗口过期：清零展示数据
	if sub.canAutomaticallyResetMonthlyAt(now) {
		sub.MonthlyWindowStart = nil
		sub.MonthlyUsageUSD = 0
	}
	for groupID, usage := range sub.GroupUsages {
		if !sub.HasOneTimeDailyQuota() && automaticGroupDailyWindowExpired(sub, usage.DailyWindowStart, now) {
			usage.DailyWindowStart = nil
			usage.DailyUsageUSD = 0
		} else {
			usage.DailyWindowStart = sub.canonicalDailyWindowStart(usage.DailyWindowStart)
		}
		if groupWindowNeedsReset(sub, usage.WeeklyWindowStart, 7*24*time.Hour, now) {
			usage.WeeklyWindowStart = nil
			usage.WeeklyUsageUSD = 0
		}
		if groupWindowNeedsReset(sub, usage.MonthlyWindowStart, 30*24*time.Hour, now) {
			usage.MonthlyWindowStart = nil
			usage.MonthlyUsageUSD = 0
		}
		sub.GroupUsages[groupID] = usage
	}
}

// normalizeSubscriptionStatus 根据实际过期时间修正状态（仅影响返回数据，不影响数据库）
// 这确保前端显示正确的状态，即使定时任务尚未更新数据库
func normalizeSubscriptionStatus(subs []UserSubscription) {
	now := time.Now()
	for i := range subs {
		sub := &subs[i]
		if sub.Status == SubscriptionStatusActive && !sub.ExpiresAt.After(now) {
			sub.Status = SubscriptionStatusExpired
		}
	}
}

// startOfDay 返回给定时间所在日期的零点（保持原时区）
func startOfDay(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
}

// automaticGroupDailyWindowStart 分组级日窗口与订阅级使用同一滚动规则
// （从购买时刻起每 24 小时刷新）。
func automaticGroupDailyWindowStart(sub *UserSubscription, previous *time.Time, now time.Time) (time.Time, bool) {
	return sub.automaticDailyWindowStartFrom(previous, now)
}

func automaticGroupDailyWindowExpired(sub *UserSubscription, previous *time.Time, now time.Time) bool {
	_, ok := automaticGroupDailyWindowStart(sub, previous, now)
	return ok
}

func groupWindowNeedsReset(sub *UserSubscription, previous *time.Time, period time.Duration, now time.Time) bool {
	_, ok := sub.automaticWindowStartAt(previous, period, now)
	return ok
}

// CheckAndActivateWindow 检查并激活窗口（首次使用时）
func (s *SubscriptionService) CheckAndActivateWindow(ctx context.Context, sub *UserSubscription) error {
	return s.CheckAndActivateWindowForGroup(ctx, sub, 0)
}

func (s *SubscriptionService) checkAndActivateWindowAt(ctx context.Context, sub *UserSubscription, now time.Time) error {
	if sub.IsWindowActivated() {
		return nil
	}

	// 日窗口锚定当前日窗口起点（StartsAt + N*24h，按购买时刻滚动）；周/月窗口锚定
	// 首次使用时刻（期限对齐语义，锚点不得早于 StartsAt，否则最后一个不完整周期会
	// 重复发放额度，见 issue #5051）。
	return s.userSubRepo.ActivateWindows(ctx, sub.ID, sub.dailyWindowStartAt(now), now)
}

// CheckAndActivateWindowForGroup activates both the package window and the
// concrete group's usage window. Package usage is always recorded, while the
// group row is retained for independent no-plan limits and future plan edits.
func (s *SubscriptionService) CheckAndActivateWindowForGroup(ctx context.Context, sub *UserSubscription, groupID int64) error {
	now := s.now()
	if err := s.checkAndActivateWindowAt(ctx, sub, now); err != nil {
		return err
	}
	_, groupUsageExists := sub.GroupUsages[groupID]
	needsGroupWindow := groupID > 0 && sub.GroupUsages != nil
	if !needsGroupWindow || (groupUsageExists && sub.GroupWindowActivated(&Group{ID: groupID})) {
		return nil
	}
	if repo, ok := s.userSubRepo.(UserSubscriptionGroupUsageRepository); ok {
		return repo.ActivateGroupWindows(ctx, sub.ID, groupID, sub.dailyWindowStartAt(now), now)
	}
	return nil
}

// AdminResetQuota manually resets the daily, weekly, and/or monthly usage windows.
func (s *SubscriptionService) AdminResetQuota(ctx context.Context, subscriptionID int64, resetDaily, resetWeekly, resetMonthly bool) (*UserSubscription, error) {
	if !resetDaily && !resetWeekly && !resetMonthly {
		return nil, ErrInvalidInput
	}
	sub, err := s.userSubRepo.GetByID(ctx, subscriptionID)
	if err != nil {
		return nil, err
	}
	now := s.now()
	// 日窗口锚点取当前日窗口起点：手动重置只清空用量，不改变“按购买时刻每 24 小时
	// 刷新”的节奏。周/月窗口保持锚定重置时刻（期限对齐滚动窗口语义）。
	dailyStart := sub.dailyWindowStartAt(now)
	if err := s.userSubRepo.ResetUsageWindows(ctx, sub.ID, resetDaily, resetWeekly, resetMonthly, dailyStart, now); err != nil {
		return nil, err
	}
	if groupRepo, ok := s.userSubRepo.(UserSubscriptionGroupUsageRepository); ok {
		for _, groupID := range sub.CoveredGroupIDs() {
			if err := groupRepo.ResetGroupUsageWindows(ctx, sub.ID, groupID, resetDaily, resetWeekly, resetMonthly, dailyStart, now); err != nil {
				return nil, err
			}
		}
	}
	// Invalidate L1 ristretto cache. Ristretto's Del() is asynchronous by design,
	// so call Wait() immediately after to flush pending operations and guarantee
	// the deleted key is not returned on the very next Get() call.
	s.InvalidateSubCacheSync(sub.UserID, sub.GroupID)
	if s.billingCacheService != nil {
		_ = s.billingCacheService.InvalidateSubscription(ctx, sub.UserID, sub.GroupID)
	}
	// Return the refreshed subscription from DB
	return s.userSubRepo.GetByID(ctx, subscriptionID)
}

// AdminAdjustUsage increases the consumed amount for one group in a plan
// subscription. The repository updates the package-level counters and the
// selected group's counters together, so the package shared total stays in
// sync with the group usage shown in the admin UI.
func (s *SubscriptionService) AdminAdjustUsage(ctx context.Context, subscriptionID, groupID int64, amount float64) (*UserSubscription, error) {
	if subscriptionID <= 0 || groupID <= 0 || amount <= 0 || math.IsNaN(amount) || math.IsInf(amount, 0) {
		return nil, ErrSubscriptionUsageAmount
	}

	sub, err := s.userSubRepo.GetByID(ctx, subscriptionID)
	if err != nil {
		return nil, err
	}
	if sub.PlanID == nil || *sub.PlanID <= 0 {
		return nil, ErrSubscriptionUsagePlanOnly
	}
	if !sub.CoversGroup(groupID) {
		return nil, ErrSubscriptionGroupNotCovered
	}

	groupRepo, ok := s.userSubRepo.(UserSubscriptionGroupUsageRepository)
	if !ok {
		return nil, ErrSubscriptionUsageUnsupported
	}
	now := s.now()
	if err := s.withSubscriptionUpdateTx(ctx, func(txCtx context.Context) error {
		dailyStart := sub.dailyWindowStartAt(now)
		if err := s.userSubRepo.ActivateWindows(txCtx, subscriptionID, dailyStart, now); err != nil {
			return err
		}
		if err := groupRepo.ActivateGroupWindows(txCtx, subscriptionID, groupID, dailyStart, now); err != nil {
			return err
		}
		return groupRepo.IncrementUsageForGroup(txCtx, subscriptionID, groupID, amount)
	}); err != nil {
		return nil, err
	}

	if err := s.invalidateSubscriptionCaches(sub); err != nil {
		return nil, err
	}
	return s.userSubRepo.GetByID(ctx, subscriptionID)
}

// CheckAndResetWindows 检查并重置过期的窗口
func (s *SubscriptionService) CheckAndResetWindows(ctx context.Context, sub *UserSubscription) error {
	return s.CheckAndResetWindowsForGroup(ctx, sub, 0)
}

// CheckAndResetWindowsForGroup advances package windows and, when requested,
// the independent usage window for the actual routed group.
func (s *SubscriptionService) CheckAndResetWindowsForGroup(ctx context.Context, sub *UserSubscription, groupID int64) error {
	now := s.now()
	needsInvalidateCache := false
	groupUsage := sub.GroupUsage(&Group{ID: groupID})
	groupRepo, hasGroupRepo := s.userSubRepo.(UserSubscriptionGroupUsageRepository)

	// 日窗口重置（从购买时刻起每 24 小时滚动）
	if windowStart, ok := sub.automaticDailyWindowStartAt(now); ok {
		expectedWindowStart := sub.DailyWindowStart
		if err := s.userSubRepo.ResetDailyUsage(ctx, sub.ID, expectedWindowStart, windowStart); err != nil {
			return err
		}
		sub.DailyWindowStart = &windowStart
		sub.DailyUsageUSD = 0
		needsInvalidateCache = true
	}
	if hasGroupRepo && groupID > 0 && sub.GroupUsages != nil {
		if !sub.HasOneTimeDailyQuota() {
			if windowStart, ok := automaticGroupDailyWindowStart(sub, groupUsage.DailyWindowStart, now); ok {
				if err := groupRepo.ResetGroupDailyUsage(ctx, sub.ID, groupID, groupUsage.DailyWindowStart, windowStart); err != nil {
					return err
				}
				groupUsage.DailyWindowStart = &windowStart
				groupUsage.DailyUsageUSD = 0
				needsInvalidateCache = true
			}
		}
	}

	// 周窗口重置（7天）
	if windowStart, ok := sub.automaticWindowStartAt(sub.WeeklyWindowStart, 7*24*time.Hour, now); ok {
		expectedWindowStart := sub.WeeklyWindowStart
		if err := s.userSubRepo.ResetWeeklyUsage(ctx, sub.ID, expectedWindowStart, windowStart); err != nil {
			return err
		}
		sub.WeeklyWindowStart = &windowStart
		sub.WeeklyUsageUSD = 0
		needsInvalidateCache = true
	}
	if hasGroupRepo && groupID > 0 && sub.GroupUsages != nil {
		if windowStart, ok := sub.automaticWindowStartAt(groupUsage.WeeklyWindowStart, 7*24*time.Hour, now); ok {
			if err := groupRepo.ResetGroupWeeklyUsage(ctx, sub.ID, groupID, groupUsage.WeeklyWindowStart, windowStart); err != nil {
				return err
			}
			groupUsage.WeeklyWindowStart = &windowStart
			groupUsage.WeeklyUsageUSD = 0
			needsInvalidateCache = true
		}
	}

	// 月窗口重置（30天）
	if windowStart, ok := sub.automaticWindowStartAt(sub.MonthlyWindowStart, 30*24*time.Hour, now); ok {
		expectedWindowStart := sub.MonthlyWindowStart
		if err := s.userSubRepo.ResetMonthlyUsage(ctx, sub.ID, expectedWindowStart, windowStart); err != nil {
			return err
		}
		sub.MonthlyWindowStart = &windowStart
		sub.MonthlyUsageUSD = 0
		needsInvalidateCache = true
	}
	if hasGroupRepo && groupID > 0 && sub.GroupUsages != nil {
		if windowStart, ok := sub.automaticWindowStartAt(groupUsage.MonthlyWindowStart, 30*24*time.Hour, now); ok {
			if err := groupRepo.ResetGroupMonthlyUsage(ctx, sub.ID, groupID, groupUsage.MonthlyWindowStart, windowStart); err != nil {
				return err
			}
			groupUsage.MonthlyWindowStart = &windowStart
			groupUsage.MonthlyUsageUSD = 0
			needsInvalidateCache = true
		}
	}
	if groupID > 0 {
		if sub.GroupUsages == nil {
			sub.GroupUsages = make(map[int64]SubscriptionGroupUsage)
		}
		sub.GroupUsages[groupID] = groupUsage
	}

	// 如果有窗口被重置，失效缓存以保持一致性
	if needsInvalidateCache {
		s.InvalidateSubCache(sub.UserID, sub.GroupID)
		if s.billingCacheService != nil {
			_ = s.billingCacheService.InvalidateSubscription(ctx, sub.UserID, sub.GroupID)
		}
	}

	return nil
}

// EnsureWindowMaintenance advances expired usage windows before a request is
// allowed to proceed. It returns a fresh database snapshot because a competing
// request may have won one of the conditional resets.
func (s *SubscriptionService) EnsureWindowMaintenance(ctx context.Context, sub *UserSubscription) (*UserSubscription, error) {
	return s.EnsureWindowMaintenanceForGroup(ctx, sub, 0)
}

func (s *SubscriptionService) EnsureWindowMaintenanceForGroup(ctx context.Context, sub *UserSubscription, groupID int64) (*UserSubscription, error) {
	if sub == nil {
		return nil, ErrSubscriptionNilInput
	}
	_, groupUsageExists := sub.GroupUsages[groupID]
	needsGroupWindow := groupID > 0 && sub.GroupUsages != nil
	if !sub.IsWindowActivated() || (needsGroupWindow && (!groupUsageExists || !sub.GroupWindowActivated(&Group{ID: groupID}))) {
		if err := s.CheckAndActivateWindowForGroup(ctx, sub, groupID); err != nil {
			return nil, err
		}
	}
	if err := s.CheckAndResetWindowsForGroup(ctx, sub, groupID); err != nil {
		return nil, err
	}

	// GetByID bypasses the service caches. This prevents a stale loser of the
	// CAS from validating limits against zeroed in-memory usage.
	refreshed, err := s.userSubRepo.GetByID(ctx, sub.ID)
	if err != nil {
		return nil, err
	}
	s.InvalidateSubCacheSync(sub.UserID, sub.GroupID)
	return refreshed, nil
}

// CheckUsageLimits 检查使用限额（返回错误如果超限）
// 用于中间件的快速预检查，additionalCost 通常为 0
func (s *SubscriptionService) CheckUsageLimits(ctx context.Context, sub *UserSubscription, group *Group, additionalCost float64) error {
	if !sub.CheckDailyLimit(group, additionalCost) {
		return ErrDailyLimitExceeded
	}
	if !sub.CheckWeeklyLimit(group, additionalCost) {
		return ErrWeeklyLimitExceeded
	}
	if !sub.CheckMonthlyLimit(group, additionalCost) {
		return ErrMonthlyLimitExceeded
	}
	return nil
}

// ValidateAndCheckLimits 合并验证+限额检查（中间件热路径专用）
// 仅做内存检查，不触发 DB 写入。调用方必须在放行请求前同步完成窗口维护。
// 返回 needsMaintenance 表示是否需要执行窗口维护并回读数据库快照。
func (s *SubscriptionService) ValidateAndCheckLimits(sub *UserSubscription, group *Group) (needsMaintenance bool, err error) {
	now := s.now()
	// 1. 验证订阅状态
	if sub.Status == SubscriptionStatusExpired {
		return false, ErrSubscriptionExpired
	}
	if sub.Status == SubscriptionStatusSuspended {
		return false, ErrSubscriptionSuspended
	}
	if !sub.ExpiresAt.After(now) {
		return false, ErrSubscriptionExpired
	}

	// 2. 内存中修正过期窗口的用量，确保预检查不会误拒绝用户。
	//    调用方随后同步推进 DB 窗口，并用回读快照重新校验。
	if sub.canAutomaticallyResetDailyAt(now) {
		sub.DailyUsageUSD = 0
		needsMaintenance = true
	}
	if sub.canAutomaticallyResetWeeklyAt(now) {
		sub.WeeklyUsageUSD = 0
		needsMaintenance = true
	}
	if sub.canAutomaticallyResetMonthlyAt(now) {
		sub.MonthlyUsageUSD = 0
		needsMaintenance = true
	}
	if !sub.IsWindowActivated() {
		needsMaintenance = true
	}
	groupUsage := sub.GroupUsage(group)
	groupUsageExists := false
	if group != nil {
		_, groupUsageExists = sub.GroupUsages[group.ID]
	}
	if group != nil && sub.GroupUsages != nil && !groupUsageExists {
		needsMaintenance = true
	}
	// Group counters are maintained even in package mode so a later plan-limit
	// change can use a current per-group snapshot immediately. They only affect
	// enforcement when the subscription has no package limit at all.
	if sub.GroupUsages != nil {
		if !sub.HasOneTimeDailyQuota() && (groupUsage.DailyWindowStart == nil || automaticGroupDailyWindowExpired(sub, groupUsage.DailyWindowStart, now)) {
			groupUsage.DailyUsageUSD = 0
			needsMaintenance = true
		}
		if groupUsage.WeeklyWindowStart == nil || groupWindowNeedsReset(sub, groupUsage.WeeklyWindowStart, 7*24*time.Hour, now) {
			groupUsage.WeeklyUsageUSD = 0
			needsMaintenance = true
		}
		if groupUsage.MonthlyWindowStart == nil || groupWindowNeedsReset(sub, groupUsage.MonthlyWindowStart, 30*24*time.Hour, now) {
			groupUsage.MonthlyUsageUSD = 0
			needsMaintenance = true
		}
		if group != nil {
			sub.GroupUsages[group.ID] = groupUsage
		}
	}

	// 3. 检查用量限额
	if !sub.CheckDailyLimit(group, 0) {
		return needsMaintenance, ErrDailyLimitExceeded
	}
	if !sub.CheckWeeklyLimit(group, 0) {
		return needsMaintenance, ErrWeeklyLimitExceeded
	}
	if !sub.CheckMonthlyLimit(group, 0) {
		return needsMaintenance, ErrMonthlyLimitExceeded
	}

	return needsMaintenance, nil
}

// DoWindowMaintenance 异步执行窗口维护（激活+重置）
// 使用独立 context，不受请求取消影响。
// 注意：此方法仅在 ValidateAndCheckLimits 返回 needsMaintenance=true 时调用，
// 而 IsExpired()=true 的订阅在 ValidateAndCheckLimits 中已被拦截返回错误，
// 因此进入此方法的订阅一定未过期，无需处理过期状态同步。
func (s *SubscriptionService) DoWindowMaintenance(sub *UserSubscription) {
	if s == nil {
		return
	}
	if s.maintenanceQueue != nil {
		err := s.maintenanceQueue.TryEnqueue(func() {
			s.doWindowMaintenance(sub)
		})
		if err != nil {
			log.Printf("Subscription maintenance enqueue failed: %v", err)
		}
		return
	}

	s.doWindowMaintenance(sub)
}

func (s *SubscriptionService) doWindowMaintenance(sub *UserSubscription) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 激活窗口（首次使用时）
	if !sub.IsWindowActivated() {
		if err := s.CheckAndActivateWindow(ctx, sub); err != nil {
			log.Printf("Failed to activate subscription windows: %v", err)
		}
	}

	// 重置过期窗口
	if err := s.CheckAndResetWindows(ctx, sub); err != nil {
		log.Printf("Failed to reset subscription windows: %v", err)
	}

	// 失效 L1 缓存，确保后续请求拿到更新后的数据
	s.InvalidateSubCache(sub.UserID, sub.GroupID)
}

// RecordUsage 记录使用量到订阅
func (s *SubscriptionService) RecordUsage(ctx context.Context, subscriptionID int64, costUSD float64) error {
	return s.userSubRepo.IncrementUsage(ctx, subscriptionID, costUSD)
}

// SubscriptionProgress 订阅进度
type SubscriptionProgress struct {
	ID            int64                `json:"id"`
	GroupName     string               `json:"group_name"`
	ExpiresAt     time.Time            `json:"expires_at"`
	ExpiresInDays int                  `json:"expires_in_days"`
	Daily         *UsageWindowProgress `json:"daily,omitempty"`
	Weekly        *UsageWindowProgress `json:"weekly,omitempty"`
	Monthly       *UsageWindowProgress `json:"monthly,omitempty"`
}

// UsageWindowProgress 使用窗口进度
type UsageWindowProgress struct {
	LimitUSD        float64   `json:"limit_usd"`
	UsedUSD         float64   `json:"used_usd"`
	RemainingUSD    float64   `json:"remaining_usd"`
	Percentage      float64   `json:"percentage"`
	WindowStart     time.Time `json:"window_start"`
	ResetsAt        time.Time `json:"resets_at"`
	ResetsInSeconds int64     `json:"resets_in_seconds"`
}

// GetSubscriptionProgress 获取订阅使用进度
func (s *SubscriptionService) GetSubscriptionProgress(ctx context.Context, subscriptionID int64) (*SubscriptionProgress, error) {
	sub, err := s.userSubRepo.GetByID(ctx, subscriptionID)
	if err != nil || sub == nil {
		return nil, ErrSubscriptionNotFound
	}
	// 与列表使用相同的展示窗口，但不修改仓库返回的对象。
	// 深拷贝 GroupUsages 等引用字段，避免归一化分组窗口时写回仓库缓存对象。
	snapshot := cloneUserSubscription(sub)
	normalizeSubscriptionWindowsAt(snapshot, time.Now())
	return s.ProgressForSubscription(ctx, snapshot)
}

// ProgressForSubscription 根据传入的订阅快照计算进度。列表已处理过期窗口并预加载分组，
// 不能再次读取原始订阅，否则进度会展示上个窗口的用量。
func (s *SubscriptionService) ProgressForSubscription(ctx context.Context, sub *UserSubscription) (*SubscriptionProgress, error) {
	if sub == nil {
		return nil, ErrSubscriptionNotFound
	}
	group := sub.Group
	if group == nil {
		var err error
		group, err = s.groupRepo.GetByID(ctx, sub.GroupID)
		if err != nil {
			return nil, err
		}
		if group == nil {
			return nil, ErrGroupNotFound
		}
	}
	return s.calculateProgress(sub, group), nil
}

// calculateProgress 根据已加载的订阅和分组数据计算使用进度（纯内存计算，无 DB 查询）
func (s *SubscriptionService) calculateProgress(sub *UserSubscription, group *Group) *SubscriptionProgress {
	progress := &SubscriptionProgress{
		ID:            sub.ID,
		GroupName:     group.Name,
		ExpiresAt:     sub.ExpiresAt,
		ExpiresInDays: sub.DaysRemaining(),
	}

	limits := sub.EffectiveLimits(group)
	usage := sub.DailyUsageUSD
	if sub.UsesIndependentGroupUsage() {
		usage = sub.GroupUsage(group).DailyUsageUSD
	}

	// 日进度
	if limits.HasDailyLimit() && sub.DailyWindowStart != nil {
		limit := *limits.DailyLimitUSD
		resetsAt := sub.DailyWindowStart.Add(24 * time.Hour)
		if dailyResetTime := sub.DailyResetTime(); dailyResetTime != nil {
			resetsAt = *dailyResetTime
		}
		progress.Daily = &UsageWindowProgress{
			LimitUSD:        limit,
			UsedUSD:         usage,
			RemainingUSD:    limit - usage,
			Percentage:      (usage / limit) * 100,
			WindowStart:     *sub.DailyWindowStart,
			ResetsAt:        resetsAt,
			ResetsInSeconds: int64(time.Until(resetsAt).Seconds()),
		}
		if progress.Daily.RemainingUSD < 0 {
			progress.Daily.RemainingUSD = 0
		}
		if progress.Daily.Percentage > 100 {
			progress.Daily.Percentage = 100
		}
		if progress.Daily.ResetsInSeconds < 0 {
			progress.Daily.ResetsInSeconds = 0
		}
	}

	usage = sub.WeeklyUsageUSD
	if sub.UsesIndependentGroupUsage() {
		usage = sub.GroupUsage(group).WeeklyUsageUSD
	}

	// 周进度
	if limits.HasWeeklyLimit() && sub.WeeklyWindowStart != nil {
		limit := *limits.WeeklyLimitUSD
		resetsAt := sub.WeeklyWindowStart.Add(7 * 24 * time.Hour)
		if weeklyResetTime := sub.WeeklyResetTime(); weeklyResetTime != nil {
			resetsAt = *weeklyResetTime
		}
		progress.Weekly = &UsageWindowProgress{
			LimitUSD:        limit,
			UsedUSD:         usage,
			RemainingUSD:    limit - usage,
			Percentage:      (usage / limit) * 100,
			WindowStart:     *sub.WeeklyWindowStart,
			ResetsAt:        resetsAt,
			ResetsInSeconds: int64(time.Until(resetsAt).Seconds()),
		}
		if progress.Weekly.RemainingUSD < 0 {
			progress.Weekly.RemainingUSD = 0
		}
		if progress.Weekly.Percentage > 100 {
			progress.Weekly.Percentage = 100
		}
		if progress.Weekly.ResetsInSeconds < 0 {
			progress.Weekly.ResetsInSeconds = 0
		}
	}

	usage = sub.MonthlyUsageUSD
	if sub.UsesIndependentGroupUsage() {
		usage = sub.GroupUsage(group).MonthlyUsageUSD
	}

	// 月进度
	if limits.HasMonthlyLimit() && sub.MonthlyWindowStart != nil {
		limit := *limits.MonthlyLimitUSD
		resetsAt := sub.MonthlyWindowStart.Add(30 * 24 * time.Hour)
		if monthlyResetTime := sub.MonthlyResetTime(); monthlyResetTime != nil {
			resetsAt = *monthlyResetTime
		}
		progress.Monthly = &UsageWindowProgress{
			LimitUSD:        limit,
			UsedUSD:         usage,
			RemainingUSD:    limit - usage,
			Percentage:      (usage / limit) * 100,
			WindowStart:     *sub.MonthlyWindowStart,
			ResetsAt:        resetsAt,
			ResetsInSeconds: int64(time.Until(resetsAt).Seconds()),
		}
		if progress.Monthly.RemainingUSD < 0 {
			progress.Monthly.RemainingUSD = 0
		}
		if progress.Monthly.Percentage > 100 {
			progress.Monthly.Percentage = 100
		}
		if progress.Monthly.ResetsInSeconds < 0 {
			progress.Monthly.ResetsInSeconds = 0
		}
	}

	return progress
}

// GetUserSubscriptionsWithProgress 获取用户所有订阅及进度
func (s *SubscriptionService) GetUserSubscriptionsWithProgress(ctx context.Context, userID int64) ([]SubscriptionProgress, error) {
	subs, err := s.ListActiveUserSubscriptions(ctx, userID)
	if err != nil {
		return nil, err
	}

	progresses := make([]SubscriptionProgress, 0, len(subs))
	for i := range subs {
		sub := &subs[i]
		group := sub.Group
		if group == nil {
			continue
		}
		progresses = append(progresses, *s.calculateProgress(sub, group))
	}

	return progresses, nil
}

// ValidateSubscription 验证订阅是否有效
func (s *SubscriptionService) ValidateSubscription(ctx context.Context, sub *UserSubscription) error {
	if sub.Status == SubscriptionStatusExpired {
		return ErrSubscriptionExpired
	}
	if sub.Status == SubscriptionStatusSuspended {
		return ErrSubscriptionSuspended
	}
	if sub.IsExpired() {
		// 更新状态
		_ = s.userSubRepo.UpdateStatus(ctx, sub.ID, SubscriptionStatusExpired)
		return ErrSubscriptionExpired
	}
	return nil
}
