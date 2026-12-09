package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/Wei-Shaw/sub2api/internal/config"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ip"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	"github.com/dgraph-io/ristretto"
	"golang.org/x/sync/singleflight"
)

var (
	ErrAPIKeyNotFound  = infraerrors.NotFound("API_KEY_NOT_FOUND", "api key not found")
	ErrGroupNotAllowed = infraerrors.Forbidden("GROUP_NOT_ALLOWED", "user is not allowed to bind this group")
	// 指定扣费套餐时必须同时指定分组：没有分组就没有"该扣哪个池"的问题。
	ErrGroupRequiredForSubscription = infraerrors.BadRequest("GROUP_REQUIRED_FOR_SUBSCRIPTION", "a group is required when pinning a subscription plan")
	// 指定的套餐没有覆盖所选分组，这个选择在运行时不会生效。
	ErrSubscriptionGroupMismatch = infraerrors.BadRequest("SUBSCRIPTION_GROUP_MISMATCH", "the selected plan does not cover the selected group")
	ErrAPIKeyExists              = infraerrors.Conflict("API_KEY_EXISTS", "api key already exists")
	ErrAPIKeyTooShort            = infraerrors.BadRequest("API_KEY_TOO_SHORT", "api key must be at least 16 characters")
	ErrAPIKeyInvalidChars        = infraerrors.BadRequest("API_KEY_INVALID_CHARS", "api key can only contain letters, numbers, underscores, and hyphens")
	ErrAPIKeyRateLimited         = infraerrors.TooManyRequests("API_KEY_RATE_LIMITED", "too many failed attempts, please try again later")
	ErrAPIKeyAuthOverloaded      = infraerrors.ServiceUnavailable("API_KEY_AUTH_OVERLOADED", "api key authentication is temporarily overloaded")
	ErrInvalidIPPattern          = infraerrors.BadRequest("INVALID_IP_PATTERN", "invalid IP or CIDR pattern")
	ErrInvalidFallbackGroups     = infraerrors.BadRequest("INVALID_FALLBACK_GROUPS", "invalid fallback group configuration")
	ErrAPIKeyCreateLimited       = infraerrors.TooManyRequests("API_KEY_CREATE_RATE_LIMITED", "too many api keys created recently, please try again later")
	ErrAPIKeyCountExceeded       = infraerrors.Forbidden("API_KEY_COUNT_EXCEEDED", "api key count limit reached, please delete unused keys first")
	ErrAPIKeyUnavailable         = infraerrors.BadRequest("API_KEY_UNAVAILABLE", "unable to use this key, please choose another")
	// ErrAPIKeyExpired        = infraerrors.Forbidden("API_KEY_EXPIRED", "api key has expired")
	ErrAPIKeyExpired = infraerrors.Forbidden("API_KEY_EXPIRED", "api key 已过期")
	// ErrAPIKeyQuotaExhausted = infraerrors.TooManyRequests("API_KEY_QUOTA_EXHAUSTED", "api key quota exhausted")
	ErrAPIKeyQuotaExhausted = infraerrors.TooManyRequests("API_KEY_QUOTA_EXHAUSTED", "api key 额度已用完")

	// Rate limit errors
	ErrAPIKeyRateLimit5hExceeded = infraerrors.TooManyRequests("API_KEY_RATE_5H_EXCEEDED", "api key 5小时限额已用完")
	ErrAPIKeyRateLimit1dExceeded = infraerrors.TooManyRequests("API_KEY_RATE_1D_EXCEEDED", "api key 日限额已用完")
	ErrAPIKeyRateLimit7dExceeded = infraerrors.TooManyRequests("API_KEY_RATE_7D_EXCEEDED", "api key 7天限额已用完")
)

const (
	MaxAPIKeyCredentialBytes     = 128
	defaultAuthLookupConcurrency = 64
	defaultNegativeAuthCacheSize = 16384
	apiKeyMaxErrorsPerHour       = 20
	maxAPIKeyFallbackGroups      = 5
	apiKeyCreateCountWindow      = time.Hour
	apiKeyLastUsedMinTouch       = 30 * time.Second
	apiKeySortCurrentConcurrency = "current_concurrency"
	// DB 写失败后的短退避，避免请求路径持续同步重试造成写风暴与高延迟。
	apiKeyLastUsedFailBackoff = 5 * time.Second
)

// APIKeyUpdateFields 声明 APIKeyRepository.Update 允许写回的列。
//
// 与 UserUpdateFields 同理：api_keys 的用量列由计费热路径原子递增
// （IncrementQuotaUsed / IncrementRateLimitUsage 的 quota_used、usage_5h/1d/7d），
// 若编辑 Key 时无条件整行回写，并发累计的配额与限流计数就会被旧快照覆盖。
// 因此调用方必须显式声明要改的列。
type APIKeyUpdateFields struct {
	Name             bool
	Status           bool
	Quota            bool
	GroupID          bool
	FallbackGroupIDs bool
	ExpiresAt        bool
	// QuotaUsed 仅供"重置配额用量"路径声明；常规计费走 IncrementQuotaUsed。
	QuotaUsed bool
	// RateLimits 覆盖 rate_limit_5h / _1d / _7d 三个阈值。
	RateLimits bool
	// RateLimitUsage 覆盖 usage_5h/_1d/_7d 与三个窗口起点，
	// 仅供"重置限流用量"路径声明；常规计费走 IncrementRateLimitUsage。
	RateLimitUsage bool
	// IPRules 覆盖 ip_whitelist 与 ip_blacklist。
	IPRules              bool
	PreferCompanyBalance bool
}

// IsEmpty 报告该次 Update 是否不写任何列。
func (f APIKeyUpdateFields) IsEmpty() bool {
	return f == APIKeyUpdateFields{}
}

type APIKeyRepository interface {
	Create(ctx context.Context, key *APIKey) error
	GetByID(ctx context.Context, id int64) (*APIKey, error)
	// GetKeyAndOwnerID 仅获取 API Key 的 key 与所有者 ID，用于删除等轻量场景
	GetKeyAndOwnerID(ctx context.Context, id int64) (string, int64, error)
	GetByKey(ctx context.Context, key string) (*APIKey, error)
	// GetByKeyForAuth 认证专用查询，返回最小字段集
	GetByKeyForAuth(ctx context.Context, key string) (*APIKey, error)
	// Update 只写 fields 中显式声明的列，其余列保持库中当前值。
	Update(ctx context.Context, key *APIKey, fields APIKeyUpdateFields) error
	Delete(ctx context.Context, id int64) error
	// DeleteWithAudit keeps the legacy interface name for rolling-upgrade compatibility.
	// Implementations must tombstone the key and soft-delete it atomically without
	// retaining the deleted credential material.
	DeleteWithAudit(ctx context.Context, id int64) error

	ListByUserID(ctx context.Context, userID int64, params pagination.PaginationParams, filters APIKeyListFilters) ([]APIKey, *pagination.PaginationResult, error)
	VerifyOwnership(ctx context.Context, userID int64, apiKeyIDs []int64) ([]int64, error)
	CountByUserID(ctx context.Context, userID int64) (int64, error)
	ExistsByKey(ctx context.Context, key string) (bool, error)
	ListByGroupID(ctx context.Context, groupID int64, params pagination.PaginationParams) ([]APIKey, *pagination.PaginationResult, error)
	SearchAPIKeys(ctx context.Context, userID int64, keyword string, limit int) ([]APIKey, error)
	ClearGroupIDByGroupID(ctx context.Context, groupID int64) (int64, error)
	// UpdateGroupIDByUserAndGroup 将用户下绑定 oldGroupID 的所有 Key 迁移到 newGroupID
	UpdateGroupIDByUserAndGroup(ctx context.Context, userID, oldGroupID, newGroupID int64) (int64, error)
	CountByGroupID(ctx context.Context, groupID int64) (int64, error)
	ListKeysByUserID(ctx context.Context, userID int64) ([]string, error)
	ListKeysByGroupID(ctx context.Context, groupID int64) ([]string, error)

	// Quota methods
	IncrementQuotaUsed(ctx context.Context, id int64, amount float64) (float64, error)
	UpdateLastUsed(ctx context.Context, id int64, usedAt time.Time) error

	// Rate limit methods
	IncrementRateLimitUsage(ctx context.Context, id int64, cost float64) error
	ResetRateLimitWindows(ctx context.Context, id int64) error
	GetRateLimitData(ctx context.Context, id int64) (*APIKeyRateLimitData, error)
}

type apiKeyAllByUserIDLister interface {
	ListAllByUserID(ctx context.Context, userID int64, filters APIKeyListFilters) ([]APIKey, error)
}

// APIKeyRateLimitData holds rate limit usage and window state for an API key.
type APIKeyRateLimitData struct {
	// QuotaUsed 是总额度已用量（quota_used）。
	QuotaUsed     float64
	Usage5h       float64
	Usage1d       float64
	Usage7d       float64
	Window5hStart *time.Time
	Window1dStart *time.Time
	Window7dStart *time.Time
}

// EffectiveUsage5h returns the 5h window usage, or 0 if the window has expired.
func (d *APIKeyRateLimitData) EffectiveUsage5h() float64 {
	if IsWindowExpired(d.Window5hStart, RateLimitWindow5h) {
		return 0
	}
	return d.Usage5h
}

// EffectiveUsage1d returns the 1d window usage, or 0 if the window has expired.
func (d *APIKeyRateLimitData) EffectiveUsage1d() float64 {
	if IsWindowExpired(d.Window1dStart, RateLimitWindow1d) {
		return 0
	}
	return d.Usage1d
}

// EffectiveUsage7d returns the 7d window usage, or 0 if the window has expired.
func (d *APIKeyRateLimitData) EffectiveUsage7d() float64 {
	if IsWindowExpired(d.Window7dStart, RateLimitWindow7d) {
		return 0
	}
	return d.Usage7d
}

// APIKeyQuotaUsageState captures the latest quota fields after an atomic quota update.
// It is intentionally small so repositories can return it from a single SQL statement.
type APIKeyQuotaUsageState struct {
	QuotaUsed float64
	Quota     float64
	Key       string
	Status    string
}

// APIKeyCache defines cache operations for API key service
type APIKeyCache interface {
	GetCreateAttemptCount(ctx context.Context, userID int64) (int, error)
	IncrementCreateAttemptCount(ctx context.Context, userID int64) error
	IncrementCreateCount(ctx context.Context, userID int64, window time.Duration) (int64, error)

	IncrementDailyUsage(ctx context.Context, apiKey string) error
	SetDailyUsageExpiry(ctx context.Context, apiKey string, ttl time.Duration) error

	GetAuthCache(ctx context.Context, key string) (*APIKeyAuthCacheEntry, error)
	SetAuthCache(ctx context.Context, key string, entry *APIKeyAuthCacheEntry, ttl time.Duration) error
	DeleteAuthCache(ctx context.Context, key string) error

	// Pub/Sub for L1 cache invalidation across instances
	PublishAuthCacheInvalidation(ctx context.Context, cacheKey string) error
	SubscribeAuthCacheInvalidation(ctx context.Context, handler func(cacheKey string)) error
}

type authCacheSubscriptionReadyKey struct{}

func withAuthCacheSubscriptionReady(ctx context.Context, ready func()) context.Context {
	return context.WithValue(ctx, authCacheSubscriptionReadyKey{}, ready)
}

// NotifyAuthCacheSubscriptionReady lets cache implementations report that the
// server acknowledged the subscription without widening the public cache API.
func NotifyAuthCacheSubscriptionReady(ctx context.Context) {
	if ready, ok := ctx.Value(authCacheSubscriptionReadyKey{}).(func()); ok && ready != nil {
		ready()
	}
}

// APIKeyAuthCacheInvalidator 提供认证缓存失效能力
type APIKeyAuthCacheInvalidator interface {
	InvalidateAuthCacheByKey(ctx context.Context, key string)
	InvalidateAuthCacheByUserID(ctx context.Context, userID int64)
	InvalidateAuthCacheByGroupID(ctx context.Context, groupID int64)
}

// CreateAPIKeyRequest 创建API Key请求
type CreateAPIKeyRequest struct {
	Name             string  `json:"name"`
	GroupID          *int64  `json:"group_id"`
	FallbackGroupIDs []int64 `json:"fallback_group_ids"`
	// OrganizationSubscriptionID, when set, creates an enterprise API key bound
	// to the given company subscription. Plan-backed subscriptions may leave
	// GroupID empty for automatic routing across every covered group.
	OrganizationSubscriptionID *int64 `json:"organization_subscription_id"`
	// UserSubscriptionID, when set, pins which of the owner's subscriptions this
	// key charges. GroupID is still required and still decides routing; the pin
	// must cover it.
	UserSubscriptionID   *int64   `json:"user_subscription_id"`
	PreferCompanyBalance bool     `json:"prefer_company_balance"`
	CustomKey            *string  `json:"custom_key"`   // 可选的自定义key
	IPWhitelist          []string `json:"ip_whitelist"` // IP 白名单
	IPBlacklist          []string `json:"ip_blacklist"` // IP 黑名单

	// Quota fields
	Quota         float64 `json:"quota"`           // Quota limit in USD (0 = unlimited)
	ExpiresInDays *int    `json:"expires_in_days"` // Days until expiry (nil = never expires)

	// Rate limit fields (0 = unlimited)
	RateLimit5h float64 `json:"rate_limit_5h"`
	RateLimit1d float64 `json:"rate_limit_1d"`
	RateLimit7d float64 `json:"rate_limit_7d"`
}

// UpdateAPIKeyRequest 更新API Key请求
type UpdateAPIKeyRequest struct {
	Name             *string  `json:"name"`
	GroupID          *int64   `json:"group_id"`
	GroupIDSet       bool     `json:"-"`
	FallbackGroupIDs *[]int64 `json:"fallback_group_ids"`
	// OrganizationSubscriptionID, when set, re-binds this key to a company
	// subscription (enterprise key). Selecting a normal GroupID clears the
	// enterprise binding.
	OrganizationSubscriptionID *int64 `json:"organization_subscription_id"`
	// UserSubscriptionID pins the quota pool this key charges. It travels with
	// GroupID and is authoritative when GroupID is present: given means pinned,
	// omitted means unpinned. Keeping a stale pin across a group change would
	// leave it silently inapplicable once the new group falls outside its
	// coverage.
	UserSubscriptionID   *int64    `json:"user_subscription_id"`
	PreferCompanyBalance *bool     `json:"prefer_company_balance"`
	Status               *string   `json:"status"`
	IPWhitelist          *[]string `json:"ip_whitelist"` // IP 白名单（nil 不修改，空数组清空）
	IPBlacklist          *[]string `json:"ip_blacklist"` // IP 黑名单（nil 不修改，空数组清空）

	// Quota fields
	Quota           *float64   `json:"quota"`       // Quota limit in USD (nil = no change, 0 = unlimited)
	ExpiresAt       *time.Time `json:"expires_at"`  // Expiration time (nil = no change)
	ClearExpiration bool       `json:"-"`           // Clear expiration (internal use)
	ResetQuota      *bool      `json:"reset_quota"` // Reset quota_used to 0

	// Rate limit fields (nil = no change, 0 = unlimited)
	RateLimit5h         *float64 `json:"rate_limit_5h"`
	RateLimit1d         *float64 `json:"rate_limit_1d"`
	RateLimit7d         *float64 `json:"rate_limit_7d"`
	ResetRateLimitUsage *bool    `json:"reset_rate_limit_usage"` // Reset all usage counters to 0
}

func validateAPIKeyLimit(v float64) error {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return infraerrors.BadRequest("API_KEY_LIMIT_INVALID", "API key limits must be finite and non-negative")
	}
	return nil
}

func validateCreateAPIKeyRequest(req CreateAPIKeyRequest) error {
	for _, v := range []float64{req.Quota, req.RateLimit5h, req.RateLimit1d, req.RateLimit7d} {
		if err := validateAPIKeyLimit(v); err != nil {
			return err
		}
	}
	if req.ExpiresInDays != nil && *req.ExpiresInDays <= 0 {
		return infraerrors.BadRequest("API_KEY_EXPIRY_INVALID", "expires_in_days must be greater than zero")
	}
	return nil
}

func validateUpdateAPIKeyRequest(req UpdateAPIKeyRequest) error {
	for _, v := range []*float64{req.Quota, req.RateLimit5h, req.RateLimit1d, req.RateLimit7d} {
		if v != nil {
			if err := validateAPIKeyLimit(*v); err != nil {
				return err
			}
		}
	}
	return nil
}

// APIKeyService API Key服务
// RateLimitCacheInvalidator invalidates rate limit cache entries on manual reset.
type RateLimitCacheInvalidator interface {
	InvalidateAPIKeyRateLimit(ctx context.Context, keyID int64) error
}

type APIKeyService struct {
	apiKeyRepo                  APIKeyRepository
	userRepo                    UserRepository
	groupRepo                   GroupRepository
	userSubRepo                 UserSubscriptionRepository
	userGroupRateRepo           UserGroupRateRepository
	cache                       APIKeyCache
	rateLimitCacheInvalid       RateLimitCacheInvalidator // optional: invalidate Redis rate limit cache
	concurrencyService          *ConcurrencyService
	cfg                         *config.Config
	authCacheL1                 *ristretto.Cache
	authNegativeCacheL1         *ristretto.Cache
	authCfg                     apiKeyAuthCacheConfig
	authGroup                   singleflight.Group
	authLookupSlots             chan struct{}
	authLookupTotal             atomic.Uint64
	authLookupRejected          atomic.Uint64
	authLookupInFlight          atomic.Int64
	invalidAuthAbuse            *invalidAuthAbuseLimiter
	authInvalidationStart       sync.Once
	authInvalidationStop        sync.Once
	authInvalidationCancel      context.CancelFunc
	authInvalidationWG          sync.WaitGroup
	authInvalidationConnected   atomic.Bool
	authInvalidationFailures    atomic.Uint64
	organizationAuthDBFallbacks atomic.Uint64
	lastUsedTouchL1             sync.Map // keyID -> nextAllowedAt(time.Time)
	lastUsedTouchSF             singleflight.Group
	organizationRepo            OrganizationRepository
}

type APIKeyAuthLookupMetrics struct {
	Total    uint64 `json:"total"`
	Rejected uint64 `json:"rejected"`
	InFlight int64  `json:"in_flight"`
	Capacity int    `json:"capacity"`
}

func (s *APIKeyService) AuthLookupMetrics() APIKeyAuthLookupMetrics {
	if s == nil {
		return APIKeyAuthLookupMetrics{}
	}
	return APIKeyAuthLookupMetrics{
		Total:    s.authLookupTotal.Load(),
		Rejected: s.authLookupRejected.Load(),
		InFlight: s.authLookupInFlight.Load(),
		Capacity: cap(s.authLookupSlots),
	}
}

// NewAPIKeyService 创建API Key服务实例
func NewAPIKeyService(
	apiKeyRepo APIKeyRepository,
	userRepo UserRepository,
	groupRepo GroupRepository,
	userSubRepo UserSubscriptionRepository,
	userGroupRateRepo UserGroupRateRepository,
	cache APIKeyCache,
	cfg *config.Config,
) *APIKeyService {
	svc := &APIKeyService{
		apiKeyRepo:        apiKeyRepo,
		userRepo:          userRepo,
		groupRepo:         groupRepo,
		userSubRepo:       userSubRepo,
		userGroupRateRepo: userGroupRateRepo,
		cache:             cache,
		cfg:               cfg,
	}
	svc.initAuthCache(cfg)
	lookupConcurrency := defaultAuthLookupConcurrency
	if cfg != nil && cfg.APIKeyAuth.LookupConcurrency > 0 {
		lookupConcurrency = cfg.APIKeyAuth.LookupConcurrency
	}
	svc.authLookupSlots = make(chan struct{}, lookupConcurrency)
	svc.invalidAuthAbuse = newInvalidAuthAbuseLimiter(cfg)
	return svc
}

// SetRateLimitCacheInvalidator sets the optional rate limit cache invalidator.
// Called after construction (e.g. in wire) to avoid circular dependencies.
func (s *APIKeyService) SetRateLimitCacheInvalidator(inv RateLimitCacheInvalidator) {
	s.rateLimitCacheInvalid = inv
}

func (s *APIKeyService) SetConcurrencyService(concurrencyService *ConcurrencyService) {
	s.concurrencyService = concurrencyService
}

func (s *APIKeyService) SetOrganizationRepository(repo OrganizationRepository) {
	s.organizationRepo = repo
}

// ResolveBillingContextForUser 供鉴权中间件在 IAM 用户余额已 <=0 时，
// 判断是否可以切换到企业钱包支付。若返回 BillingContext.BalanceSource==
// BalanceSourceCompany，则中间件应放行请求，交给 BillingCacheService 做企业
// 余额预检；否则维持"余额不足"拒绝。
// requiredAmount 传 0：中间件只需要知道支付源，不做实际金额判定。
// 若 organizationRepo 未注入或返回错误，返回 nil，nil，让调用方按 fail-closed
// 走原逻辑（余额不足即拒）。
func (s *APIKeyService) ResolveBillingContextForUser(ctx context.Context, userID int64) *BillingContext {
	if s == nil || s.organizationRepo == nil {
		return nil
	}
	ctxResult, err := s.organizationRepo.ResolveBillingContext(ctx, userID, 0)
	if err != nil {
		return nil
	}
	return ctxResult
}

// ResolveBillingContextForAPIKey is the authentication-time variant that
// preserves API-key wallet preferences for the low-balance gate.
func (s *APIKeyService) ResolveBillingContextForAPIKey(ctx context.Context, apiKey *APIKey) *BillingContext {
	if apiKey == nil {
		return nil
	}
	if s == nil || s.organizationRepo == nil {
		return nil
	}
	ctxResult, err := s.organizationRepo.ResolveBillingContext(WithBillingAPIKey(ctx, apiKey), apiKey.UserID, 0)
	if err != nil {
		return nil
	}
	ctxResult, err = applyCompanyBalancePreference(ctx, s.organizationRepo, apiKey, ctxResult)
	if err != nil {
		return nil
	}
	return ctxResult
}

func (s *APIKeyService) ValidateOrganizationAccess(ctx context.Context, user *User) error {
	if s == nil || s.organizationRepo == nil || user == nil {
		return nil
	}
	if user.IsIAM() && !s.authInvalidationConnected.Load() {
		s.organizationAuthDBFallbacks.Add(1)
	}
	org, err := s.organizationRepo.GetContextForUser(ctx, user.ID)
	if errors.Is(err, ErrCompanyNotFound) && !user.IsIAM() {
		return nil
	}
	if err != nil || org == nil || !org.Active() {
		return ErrOrganizationPermission
	}
	if user.AuthzGeneration != 0 && user.AuthzGeneration != org.AuthzGeneration {
		return ErrOrganizationPermission
	}
	if user.IsIAM() && user.MustChangePassword {
		return ErrOrganizationPermission
	}
	return nil
}

func (s *APIKeyService) compileAPIKeyIPRules(apiKey *APIKey) {
	if apiKey == nil {
		return
	}
	apiKey.CompiledIPWhitelist = ip.CompileIPRules(apiKey.IPWhitelist)
	apiKey.CompiledIPBlacklist = ip.CompileIPRules(apiKey.IPBlacklist)
}

// GenerateKey 生成随机API Key
func (s *APIKeyService) GenerateKey() (string, error) {
	// 生成32字节随机数据
	bytes := make([]byte, 32)
	if _, err := rand.Read(bytes); err != nil {
		return "", fmt.Errorf("generate random bytes: %w", err)
	}

	// 转换为十六进制字符串并添加前缀
	prefix := s.cfg.Default.APIKeyPrefix
	if prefix == "" {
		prefix = "sk-"
	}

	key := prefix + hex.EncodeToString(bytes)
	return key, nil
}

// ValidateCustomKey 验证自定义API Key格式
func (s *APIKeyService) ValidateCustomKey(key string) error {
	// 检查长度
	if len(key) < 16 {
		return ErrAPIKeyTooShort
	}

	// 检查字符：只允许字母、数字、下划线、连字符
	for _, c := range key {
		if (c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') ||
			c == '_' || c == '-' {
			continue
		}
		return ErrAPIKeyInvalidChars
	}

	return nil
}

// checkAPIKeyRateLimit 检查用户创建自定义Key的错误次数是否超限
func (s *APIKeyService) checkAPIKeyRateLimit(ctx context.Context, userID int64) error {
	if s.cache == nil {
		return nil
	}

	count, err := s.cache.GetCreateAttemptCount(ctx, userID)
	if err != nil {
		// Redis 出错时不阻止用户操作
		return nil
	}

	if count >= apiKeyMaxErrorsPerHour {
		return ErrAPIKeyRateLimited
	}

	return nil
}

// checkAPIKeyCreateLimits 校验创建 API Key 的防滥用限制（对自定义与自动生成的 Key 一视同仁）。
// 数量上限按未删除的 Key 计；创建次数按固定窗口累计，删除 Key 不返还次数，
// 以阻断"删除后反复新建"的循环。Redis 出错时与自定义 Key 限流一致，不阻止用户操作。
func (s *APIKeyService) checkAPIKeyCreateLimits(ctx context.Context, userID int64) error {
	if s.cfg == nil {
		return nil
	}
	if maxActive := s.cfg.APIKeyCreate.MaxActivePerUser; maxActive > 0 {
		count, err := s.apiKeyRepo.CountByUserID(ctx, userID)
		if err != nil {
			return fmt.Errorf("count api keys: %w", err)
		}
		if count >= int64(maxActive) {
			return ErrAPIKeyCountExceeded
		}
	}
	if maxPerHour := s.cfg.APIKeyCreate.MaxPerUserPerHour; maxPerHour > 0 && s.cache != nil {
		count, err := s.cache.IncrementCreateCount(ctx, userID, apiKeyCreateCountWindow)
		if err != nil {
			return nil
		}
		if count > int64(maxPerHour) {
			return ErrAPIKeyCreateLimited
		}
	}
	return nil
}

// incrementAPIKeyErrorCount 增加用户创建自定义Key的错误计数
func (s *APIKeyService) incrementAPIKeyErrorCount(ctx context.Context, userID int64) {
	if s.cache == nil {
		return
	}

	_ = s.cache.IncrementCreateAttemptCount(ctx, userID)
}

// canUserBindGroup 检查用户是否可以绑定指定分组
// 对于订阅类型分组：检查用户是否有有效订阅
// 对于标准类型分组：使用原有的 AllowedGroups 和 IsExclusive 逻辑
func (s *APIKeyService) canUserBindGroup(ctx context.Context, user *User, group *Group) bool {
	// 订阅类型分组：需要有效订阅
	if group.IsSubscriptionType() {
		_, err := s.userSubRepo.GetActiveByUserIDAndGroupID(ctx, user.ID, group.ID)
		return err == nil // 有有效订阅则允许
	}
	// 标准类型分组：使用原有逻辑
	return user.CanBindGroup(group.ID, group.IsExclusive)
}

// resolveBindableUserSubscription 校验用户可绑定指定个人订阅并返回它。
//
// 归属校验是硬性的：订阅必须属于该用户，否则一把 Key 就能消费他人的额度池。
// 同时要求订阅活跃未过期，避免绑定一条注定不可用的订阅。
func (s *APIKeyService) resolveBindableUserSubscription(ctx context.Context, userID, subscriptionID int64) (*UserSubscription, error) {
	if subscriptionID <= 0 {
		return nil, ErrSubscriptionNotFound
	}
	sub, err := s.userSubRepo.GetByID(ctx, subscriptionID)
	if err != nil {
		return nil, err
	}
	if sub == nil || sub.UserID != userID {
		return nil, ErrSubscriptionNotFound
	}
	if !sub.IsActive() {
		return nil, ErrSubscriptionInvalid
	}
	// ListActiveByUserID is also the repository's synchronization path for
	// plan coverage rows. GetByID is used by the hot path and may only see the
	// primary group when a plan was recently changed, so refresh plan-backed
	// subscriptions before validating a selected covered group.
	if sub.PlanID != nil {
		active, refreshErr := s.userSubRepo.ListActiveByUserID(ctx, userID)
		if refreshErr != nil {
			return nil, fmt.Errorf("refresh subscription coverage: %w", refreshErr)
		}
		for i := range active {
			if active[i].ID == subscriptionID {
				sub = &active[i]
				break
			}
		}
	}
	return sub, nil
}

// validatePinnedUserSubscription 校验"指定扣费套餐"这一选择本身是自洽的。
//
// 指定的套餐必须覆盖 Key 绑定的分组。若不覆盖，这把 Key 的每个请求都会路由到
// 分组、却试图扣一条没买这个分组的套餐——那条套餐会在运行时被判定为不适用而静默
// 回退到按分组反查，用户以为自己选定了池子，实际并没有生效。在保存时就拒绝，
// 比留到运行时才发现要清楚得多。
//
// subscriptionID 为 nil 表示不指定，由运行时按分组反查，属正常情况。
func (s *APIKeyService) validatePinnedUserSubscription(ctx context.Context, userID int64, groupID, subscriptionID *int64) error {
	if subscriptionID == nil || *subscriptionID <= 0 {
		return nil
	}
	if groupID == nil || *groupID <= 0 {
		// 没有分组就没有"该扣哪个池"的问题，指定套餐无从校验也无意义。
		return ErrGroupRequiredForSubscription
	}
	sub, err := s.resolveBindableUserSubscription(ctx, userID, *subscriptionID)
	if err != nil {
		return err
	}
	if !sub.CoversGroup(*groupID) {
		return ErrSubscriptionGroupMismatch
	}
	return nil
}

// ListBindableUserSubscriptions 返回当前用户可绑定到 API Key 的活跃个人订阅。
func (s *APIKeyService) ListBindableUserSubscriptions(ctx context.Context, userID int64) ([]UserSubscription, error) {
	subs, err := s.userSubRepo.ListActiveByUserID(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("list bindable user subscriptions: %w", err)
	}
	return subs, nil
}

// SubscriptionGroupNames 返回这些订阅覆盖到的分组名（分组 ID → 名称）。
//
// 展示侧需要它是因为订阅覆盖的分组不一定都在"用户可绑定的分组"列表里（例如某个
// 专属分组并未授予该用户），前端拿不到名字就只能显示成 #id。分组去重后一次查完，
// 不按订阅逐个查。
func (s *APIKeyService) SubscriptionGroupNames(ctx context.Context, subs []UserSubscription) map[int64]string {
	names := make(map[int64]string)
	for i := range subs {
		for _, groupID := range subs[i].CoveredGroupIDs() {
			if _, seen := names[groupID]; seen {
				continue
			}
			// 占位，避免同一分组被多条订阅覆盖时重复查询。
			names[groupID] = ""
		}
	}
	for groupID := range names {
		group, err := s.groupRepo.GetByID(ctx, groupID)
		if err != nil || group == nil {
			// 分组已被删除：留空让前端退回 #id，而不是让整个选择器加载失败。
			delete(names, groupID)
			continue
		}
		names[groupID] = group.Name
	}
	return names
}

// resolveBindableOrganizationSubscription 校验用户可绑定指定公司订阅并返回它。
// 用户必须是该订阅所属组织的活跃成员，且订阅处于活跃且未过期状态。
func (s *APIKeyService) resolveBindableOrganizationSubscription(ctx context.Context, userID, subscriptionID int64) (*OrganizationSubscription, error) {
	if s.organizationRepo == nil {
		return nil, ErrGroupNotAllowed
	}
	orgSub, err := s.organizationRepo.GetActiveOrganizationSubscriptionForMember(ctx, userID, subscriptionID)
	if err != nil {
		return nil, err
	}
	return orgSub, nil
}

// validateOrganizationPlanGroup verifies that an explicitly selected route is
// one of the groups covered by the bound enterprise subscription. A regular
// enterprise subscription has only its own group; a plan subscription shares
// the quota pool across all rows with the same plan_id.
func (s *APIKeyService) validateOrganizationPlanGroup(ctx context.Context, userID int64, orgSub *OrganizationSubscription, groupID *int64) error {
	if orgSub == nil || groupID == nil || *groupID <= 0 {
		return ErrSubscriptionGroupMismatch
	}
	if orgSub.PlanID == nil {
		if *groupID != orgSub.GroupID {
			return ErrSubscriptionGroupMismatch
		}
		return nil
	}
	covered, err := s.organizationPlanCoveredGroups(ctx, &APIKey{
		UserID:                     userID,
		OrganizationSubscriptionID: &orgSub.ID,
	})
	if err != nil {
		return err
	}
	for _, group := range covered {
		if group != nil && group.ID == *groupID {
			return nil
		}
	}
	return ErrSubscriptionGroupMismatch
}

// ListBindableOrganizationSubscriptions 返回当前用户（作为组织成员）可绑定的活跃公司订阅。
func (s *APIKeyService) ListBindableOrganizationSubscriptions(ctx context.Context, userID int64) ([]OrganizationSubscription, error) {
	if s.organizationRepo == nil {
		return []OrganizationSubscription{}, nil
	}
	return s.organizationRepo.ListActiveOrganizationSubscriptionsForMember(ctx, userID)
}

// ValidateEnterpriseSubscription 校验企业 API Key 所绑定的公司订阅是否处于活跃且
// 未超限状态。订阅缺失/失效/过期返回 ErrOrgSubscriptionNotFound；命中日/周/月限额
// 分别返回 Err{Daily,Weekly,Monthly}LimitExceeded。非企业 Key 直接返回 nil。
func (s *APIKeyService) ValidateEnterpriseSubscription(ctx context.Context, apiKey *APIKey) error {
	if apiKey == nil || apiKey.OrganizationSubscriptionID == nil {
		return nil
	}
	if s.organizationRepo == nil {
		logger.LegacyPrintf(
			"service.api_key",
			"DIAG_ENTERPRISE_LIMIT stage=repo_nil api_key_id=%d org_sub_id=%d",
			apiKey.ID, *apiKey.OrganizationSubscriptionID,
		)
		return ErrOrgSubscriptionNotFound
	}
	orgSubID := *apiKey.OrganizationSubscriptionID
	rt, err := s.organizationRepo.GetOrganizationSubscriptionForBilling(ctx, orgSubID)
	if err != nil {
		logger.LegacyPrintf(
			"service.api_key",
			"DIAG_ENTERPRISE_LIMIT stage=fetch_failed api_key_id=%d org_sub_id=%d err=%v",
			apiKey.ID, orgSubID, err,
		)
		return err
	}
	// 打印订阅原始快照，覆盖 CheckAllLimits 判定所需的全部输入
	now := time.Now()
	fmtLimit := func(p *float64) string {
		if p == nil {
			return "nil"
		}
		return fmt.Sprintf("%f", *p)
	}
	fmtWin := func(t *time.Time) string {
		if t == nil {
			return "nil"
		}
		return t.Format(time.RFC3339)
	}
	winAge := func(t *time.Time) string {
		if t == nil {
			return "nil"
		}
		return now.Sub(*t).String()
	}
	fmtPlanID := func(p *int64) string {
		if p == nil {
			return "nil"
		}
		return fmt.Sprintf("%d", *p)
	}
	logger.LegacyPrintf(
		"service.api_key",
		"DIAG_ENTERPRISE_LIMIT stage=snapshot api_key_id=%d org_sub_id=%d org_id=%d group_id=%d plan_id=%s status=%s starts_at=%s expires_at=%s now=%s "+
			"daily_usage=%f daily_limit=%s daily_window_start=%s daily_window_age=%s "+
			"weekly_usage=%f weekly_limit=%s weekly_window_start=%s weekly_window_age=%s "+
			"monthly_usage=%f monthly_limit=%s monthly_window_start=%s monthly_window_age=%s "+
			"plan_limits={daily:%s weekly:%s monthly:%s}",
		apiKey.ID, rt.ID, rt.OrganizationID, rt.GroupID, fmtPlanID(rt.PlanID), rt.Status,
		rt.StartsAt.Format(time.RFC3339), rt.ExpiresAt.Format(time.RFC3339), now.Format(time.RFC3339),
		rt.DailyUsageUSD, fmtLimit(rt.DailyLimitUSD), fmtWin(rt.DailyWindowStart), winAge(rt.DailyWindowStart),
		rt.WeeklyUsageUSD, fmtLimit(rt.WeeklyLimitUSD), fmtWin(rt.WeeklyWindowStart), winAge(rt.WeeklyWindowStart),
		rt.MonthlyUsageUSD, fmtLimit(rt.MonthlyLimitUSD), fmtWin(rt.MonthlyWindowStart), winAge(rt.MonthlyWindowStart),
		fmtLimit(rt.PlanLimits.DailyLimitUSD), fmtLimit(rt.PlanLimits.WeeklyLimitUSD), fmtLimit(rt.PlanLimits.MonthlyLimitUSD),
	)
	if !rt.IsActive() {
		logger.LegacyPrintf(
			"service.api_key",
			"DIAG_ENTERPRISE_LIMIT stage=inactive api_key_id=%d org_sub_id=%d status=%s starts_at=%s expires_at=%s now=%s",
			apiKey.ID, rt.ID, rt.Status,
			rt.StartsAt.Format(time.RFC3339), rt.ExpiresAt.Format(time.RFC3339), now.Format(time.RFC3339),
		)
		return ErrOrgSubscriptionNotFound
	}
	daily, weekly, monthly := rt.CheckAllLimits(0)
	logger.LegacyPrintf(
		"service.api_key",
		"DIAG_ENTERPRISE_LIMIT stage=decision api_key_id=%d org_sub_id=%d daily_pass=%v weekly_pass=%v monthly_pass=%v",
		apiKey.ID, rt.ID, daily, weekly, monthly,
	)
	switch {
	case !daily:
		return ErrDailyLimitExceeded
	case !weekly:
		return ErrWeeklyLimitExceeded
	case !monthly:
		return ErrMonthlyLimitExceeded
	}
	return nil
}

func (s *APIKeyService) IncrementEnterpriseSubscriptionUsage(ctx context.Context, subscriptionID int64, costUSD float64) error {
	if s.organizationRepo == nil {
		return ErrOrgSubscriptionNotFound
	}
	return s.organizationRepo.IncrementOrganizationSubscriptionUsage(ctx, subscriptionID, costUSD)
}

// EnterpriseFallbackTarget 描述"自动切换订阅套餐"命中后应改用的目标订阅信息。
// 返回值供中间件在**本次请求内**替换 apiKey.OrganizationSubscriptionID 及
// apiKey.Group 使用，不修改任何数据库记录（C1 语义）。
type EnterpriseFallbackTarget struct {
	SubscriptionID int64
	GroupID        int64
	Group          *Group
}

// ResolveEnterpriseSubscriptionFallback 尝试为已命中 daily/weekly/monthly
// 限额、或订阅已失效/过期（validateErr = ErrOrgSubscriptionNotFound）的企业 API
// Key 查找下一个可用的同平台企业订阅。当以下任一条件成立时返回 (nil,nil)：
//   - 非企业 Key
//   - 组织未开启 auto_switch_subscription
//   - 组织仓库或 GroupRepository 不可用
//   - 没有任何候选订阅可用（此时保留原错误由调用方返回）
//
// 命中候选时会加载目标 group 并回填，供中间件在请求上下文替换分组。
func (s *APIKeyService) ResolveEnterpriseSubscriptionFallback(ctx context.Context, apiKey *APIKey) (*EnterpriseFallbackTarget, error) {
	if apiKey == nil || apiKey.OrganizationSubscriptionID == nil {
		return nil, nil
	}
	if s.organizationRepo == nil {
		return nil, nil
	}
	settingsRepo, ok := s.organizationRepo.(OrganizationSettingsRepository)
	if !ok {
		return nil, nil
	}
	// 先加载当前订阅只是为了拿到 organizationID —— 即使当前订阅已过期/失效也允许
	// 通过它反查所属企业，进而列出候选订阅。
	current, err := s.organizationRepo.GetOrganizationSubscriptionForBilling(ctx, *apiKey.OrganizationSubscriptionID)
	if err != nil {
		return nil, nil
	}
	settings, err := settingsRepo.GetOrganizationSettingsByID(ctx, current.OrganizationID)
	if err != nil || settings == nil || !settings.AutoSwitchSubscription {
		return nil, nil
	}
	next, err := settingsRepo.ResolveNextOrganizationSubscription(ctx, current.OrganizationID, current.ID)
	if err != nil || next == nil {
		return nil, nil
	}
	// G1：切换到目标订阅对应的 group（本次请求内替换 apiKey.Group，不写库）。
	var group *Group
	if s.groupRepo != nil {
		if g, gerr := s.groupRepo.GetByID(ctx, next.GroupID); gerr == nil {
			group = g
		}
	}
	return &EnterpriseFallbackTarget{
		SubscriptionID: next.ID,
		GroupID:        next.GroupID,
		Group:          group,
	}, nil
}

// Create 创建API Key
func (s *APIKeyService) Create(ctx context.Context, userID int64, req CreateAPIKeyRequest) (*APIKey, error) {
	if err := validateCreateAPIKeyRequest(req); err != nil {
		return nil, err
	}
	// 验证用户存在
	user, err := s.userRepo.GetByID(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("get user: %w", err)
	}

	// 验证 IP 白名单格式
	if len(req.IPWhitelist) > 0 {
		if invalid := ip.ValidateIPPatterns(req.IPWhitelist); len(invalid) > 0 {
			return nil, fmt.Errorf("%w: %v", ErrInvalidIPPattern, invalid)
		}
	}

	// 验证 IP 黑名单格式
	if len(req.IPBlacklist) > 0 {
		if invalid := ip.ValidateIPPatterns(req.IPBlacklist); len(invalid) > 0 {
			return nil, fmt.Errorf("%w: %v", ErrInvalidIPPattern, invalid)
		}
	}

	// 企业 API Key：绑定公司订阅。计划型企业订阅允许 group_id 为空，
	// 表示在套餐覆盖的全部分组之间自动路由；非计划型订阅继续使用代表分组。
	if req.OrganizationSubscriptionID != nil {
		orgSub, err := s.resolveBindableOrganizationSubscription(ctx, userID, *req.OrganizationSubscriptionID)
		if err != nil {
			return nil, err
		}
		if orgSub.PlanID == nil {
			gid := orgSub.GroupID
			req.GroupID = &gid
		} else if req.GroupID != nil {
			if err := s.validateOrganizationPlanGroup(ctx, userID, orgSub, req.GroupID); err != nil {
				return nil, err
			}
		}
		// 企业 Key 的额度池来自公司订阅，个人套餐的指定在这里没有意义。
		req.UserSubscriptionID = nil
	} else {
		if req.GroupID != nil {
			// 验证分组权限（个人 Key）
			group, err := s.groupRepo.GetByID(ctx, *req.GroupID)
			if err != nil {
				return nil, fmt.Errorf("get group: %w", err)
			}

			// 检查用户是否可以绑定该分组
			if !s.canUserBindGroup(ctx, user, group) {
				return nil, ErrGroupNotAllowed
			}
		}
		// 指定额度池：分组仍由调用方决定（同一套餐里的两个分组可能提供相同模型，
		// 只有用户知道要用哪个），这里只校验所选套餐确实覆盖了该分组。
		if err := s.validatePinnedUserSubscription(ctx, userID, req.GroupID, req.UserSubscriptionID); err != nil {
			return nil, err
		}
	}
	if err := s.validateAPIKeyFallbackGroups(ctx, user, req.GroupID, req.FallbackGroupIDs); err != nil {
		return nil, err
	}

	var key string
	isCustomKey := req.CustomKey != nil && *req.CustomKey != ""

	// 判断是否使用自定义Key
	if isCustomKey {
		// 检查限流（仅对自定义key进行限流）
		if err := s.checkAPIKeyRateLimit(ctx, userID); err != nil {
			return nil, err
		}

		// 验证自定义Key格式。具体的失败原因只写入服务端日志：
		// 客户端错误必须与"Key 已被占用"完全一致，否则创建接口会变成
		// API Key 存在性探测器。
		if err := s.ValidateCustomKey(*req.CustomKey); err != nil {
			slog.Info("custom_api_key_rejected", "user_id", userID, "reason", "invalid_format", "detail", err)
			return nil, ErrAPIKeyUnavailable
		}

		// 检查Key是否已存在
		exists, err := s.apiKeyRepo.ExistsByKey(ctx, *req.CustomKey)
		if err != nil {
			return nil, fmt.Errorf("check key exists: %w", err)
		}
		if exists {
			// Key已存在，增加错误计数；响应与格式错误保持一致，不暴露存在性。
			s.incrementAPIKeyErrorCount(ctx, userID)
			slog.Warn("custom_api_key_rejected", "user_id", userID, "reason", "already_exists")
			return nil, ErrAPIKeyUnavailable
		}

		key = *req.CustomKey
	} else {
		// 生成随机API Key
		var err error
		key, err = s.GenerateKey()
		if err != nil {
			return nil, fmt.Errorf("generate key: %w", err)
		}
	}

	if err := s.checkAPIKeyCreateLimits(ctx, userID); err != nil {
		return nil, err
	}

	// 创建API Key记录
	apiKey := &APIKey{
		UserID:                     userID,
		Key:                        key,
		Name:                       html.EscapeString(req.Name),
		GroupID:                    req.GroupID,
		FallbackGroupIDs:           append([]int64(nil), req.FallbackGroupIDs...),
		OrganizationSubscriptionID: req.OrganizationSubscriptionID,
		UserSubscriptionID:         req.UserSubscriptionID,
		PreferCompanyBalance:       req.PreferCompanyBalance,
		Status:                     StatusActive,
		IPWhitelist:                req.IPWhitelist,
		IPBlacklist:                req.IPBlacklist,
		Quota:                      req.Quota,
		QuotaUsed:                  0,
		RateLimit5h:                req.RateLimit5h,
		RateLimit1d:                req.RateLimit1d,
		RateLimit7d:                req.RateLimit7d,
	}

	// Set expiration time if specified
	if req.ExpiresInDays != nil && *req.ExpiresInDays > 0 {
		expiresAt := time.Now().AddDate(0, 0, *req.ExpiresInDays)
		apiKey.ExpiresAt = &expiresAt
	}

	if err := s.apiKeyRepo.Create(ctx, apiKey); err != nil {
		// 并发创建可能在校验之后抢到同一个 Key（唯一约束冲突），
		// 对外仍返回同一个通用错误，避免泄露存在性。
		if isCustomKey && errors.Is(err, ErrAPIKeyExists) {
			s.incrementAPIKeyErrorCount(ctx, userID)
			slog.Warn("custom_api_key_rejected", "user_id", userID, "reason", "already_exists")
			return nil, ErrAPIKeyUnavailable
		}
		return nil, fmt.Errorf("create api key: %w", err)
	}

	s.InvalidateAuthCacheByKey(ctx, apiKey.Key)
	s.compileAPIKeyIPRules(apiKey)

	return apiKey, nil
}

// List 获取用户的API Key列表
func (s *APIKeyService) List(ctx context.Context, userID int64, params pagination.PaginationParams, filters APIKeyListFilters) ([]APIKey, *pagination.PaginationResult, error) {
	if normalizedAPIKeySortBy(params.SortBy) == apiKeySortCurrentConcurrency {
		return s.listByCurrentConcurrency(ctx, userID, params, filters)
	}

	keys, pagination, err := s.apiKeyRepo.ListByUserID(ctx, userID, params, filters)
	if err != nil {
		return nil, nil, fmt.Errorf("list api keys: %w", err)
	}
	s.fillCurrentConcurrency(ctx, keys)
	return keys, pagination, nil
}

func (s *APIKeyService) listByCurrentConcurrency(ctx context.Context, userID int64, params pagination.PaginationParams, filters APIKeyListFilters) ([]APIKey, *pagination.PaginationResult, error) {
	repo, ok := s.apiKeyRepo.(apiKeyAllByUserIDLister)
	if !ok {
		return nil, nil, fmt.Errorf("list api keys by current concurrency: repository does not support unpaginated API key listing")
	}

	keys, err := repo.ListAllByUserID(ctx, userID, filters)
	if err != nil {
		return nil, nil, fmt.Errorf("list api keys: %w", err)
	}
	s.fillCurrentConcurrency(ctx, keys)
	sortAPIKeysByCurrentConcurrency(keys, params.NormalizedSortOrder(pagination.SortOrderDesc))
	return paginateAPIKeys(keys, params), apiKeyPaginationResult(int64(len(keys)), params), nil
}

func normalizedAPIKeySortBy(sortBy string) string {
	return strings.ToLower(strings.TrimSpace(sortBy))
}

func sortAPIKeysByCurrentConcurrency(keys []APIKey, sortOrder string) {
	desc := sortOrder != pagination.SortOrderAsc
	sort.SliceStable(keys, func(i, j int) bool {
		if keys[i].CurrentConcurrency == keys[j].CurrentConcurrency {
			if desc {
				return keys[i].ID > keys[j].ID
			}
			return keys[i].ID < keys[j].ID
		}
		if desc {
			return keys[i].CurrentConcurrency > keys[j].CurrentConcurrency
		}
		return keys[i].CurrentConcurrency < keys[j].CurrentConcurrency
	})
}

func paginateAPIKeys(keys []APIKey, params pagination.PaginationParams) []APIKey {
	if len(keys) == 0 {
		return []APIKey{}
	}
	limit := params.Limit()
	offset := params.Offset()
	if offset >= len(keys) {
		return []APIKey{}
	}
	end := offset + limit
	if end > len(keys) {
		end = len(keys)
	}
	return keys[offset:end]
}

func apiKeyPaginationResult(total int64, params pagination.PaginationParams) *pagination.PaginationResult {
	limit := params.Limit()
	pages := int(total) / limit
	if int(total)%limit > 0 {
		pages++
	}
	return &pagination.PaginationResult{
		Total:    total,
		Page:     params.Page,
		PageSize: limit,
		Pages:    pages,
	}
}

func (s *APIKeyService) fillCurrentConcurrency(ctx context.Context, keys []APIKey) {
	if s == nil || s.concurrencyService == nil || len(keys) == 0 {
		return
	}
	ids := make([]int64, 0, len(keys))
	for i := range keys {
		if keys[i].ID > 0 {
			ids = append(ids, keys[i].ID)
		}
	}
	counts, err := s.concurrencyService.GetAPIKeyConcurrencyBatch(ctx, ids)
	if err != nil {
		return
	}
	for i := range keys {
		keys[i].CurrentConcurrency = counts[keys[i].ID]
	}
}

func (s *APIKeyService) currentConcurrencyForAPIKey(ctx context.Context, apiKeyID int64) int {
	if s == nil || s.concurrencyService == nil || apiKeyID <= 0 {
		return 0
	}
	counts, err := s.concurrencyService.GetAPIKeyConcurrencyBatch(ctx, []int64{apiKeyID})
	if err != nil {
		return 0
	}
	return counts[apiKeyID]
}

func (s *APIKeyService) VerifyOwnership(ctx context.Context, userID int64, apiKeyIDs []int64) ([]int64, error) {
	if len(apiKeyIDs) == 0 {
		return []int64{}, nil
	}

	validIDs, err := s.apiKeyRepo.VerifyOwnership(ctx, userID, apiKeyIDs)
	if err != nil {
		return nil, fmt.Errorf("verify api key ownership: %w", err)
	}
	return validIDs, nil
}

// GetByID 根据ID获取API Key
func (s *APIKeyService) GetByID(ctx context.Context, id int64) (*APIKey, error) {
	apiKey, err := s.apiKeyRepo.GetByID(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("get api key: %w", err)
	}
	s.compileAPIKeyIPRules(apiKey)
	if apiKey != nil {
		apiKey.CurrentConcurrency = s.currentConcurrencyForAPIKey(ctx, apiKey.ID)
	}
	return apiKey, nil
}

// GetByKey 根据Key字符串获取API Key（用于认证）
func (s *APIKeyService) GetByKey(ctx context.Context, key string) (*APIKey, error) {
	// 非 UTF-8 的 key 不可能存在（生成和自定义的 key 都是 ASCII），且 Postgres 会以
	// invalid byte sequence 拒绝该参数；直接按不存在处理，避免返回 500。
	if len(key) == 0 || len(key) > MaxAPIKeyCredentialBytes || !utf8.ValidString(key) {
		return nil, ErrAPIKeyNotFound
	}
	cacheKey := s.authCacheKey(key)

	if entry, ok := s.getAuthCacheEntry(ctx, cacheKey); ok {
		if apiKey, used, err := s.applyAuthCacheEntry(key, entry); used {
			if err != nil {
				return nil, fmt.Errorf("get api key: %w", err)
			}
			s.compileAPIKeyIPRules(apiKey)
			return apiKey, nil
		}
	}

	if s.authCfg.singleflight {
		value, err, _ := s.authGroup.Do(cacheKey, func() (any, error) {
			return s.loadAuthCacheEntry(ctx, key, cacheKey)
		})
		if err != nil {
			return nil, err
		}
		entry, _ := value.(*APIKeyAuthCacheEntry)
		if apiKey, used, err := s.applyAuthCacheEntry(key, entry); used {
			if err != nil {
				return nil, fmt.Errorf("get api key: %w", err)
			}
			s.compileAPIKeyIPRules(apiKey)
			return apiKey, nil
		}
	} else {
		entry, err := s.loadAuthCacheEntry(ctx, key, cacheKey)
		if err != nil {
			return nil, err
		}
		if apiKey, used, err := s.applyAuthCacheEntry(key, entry); used {
			if err != nil {
				return nil, fmt.Errorf("get api key: %w", err)
			}
			s.compileAPIKeyIPRules(apiKey)
			return apiKey, nil
		}
	}

	apiKey, err := s.lookupAPIKeyForAuth(ctx, key)
	if err != nil {
		return nil, fmt.Errorf("get api key: %w", err)
	}
	apiKey.Key = key
	s.compileAPIKeyIPRules(apiKey)
	return apiKey, nil
}

// Update 更新API Key
func (s *APIKeyService) Update(ctx context.Context, id int64, userID int64, req UpdateAPIKeyRequest) (*APIKey, error) {
	if err := validateUpdateAPIKeyRequest(req); err != nil {
		return nil, err
	}
	apiKey, err := s.apiKeyRepo.GetByID(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("get api key: %w", err)
	}

	// 验证所有权
	if apiKey.UserID != userID {
		return nil, ErrInsufficientPerms
	}

	// 验证 IP 白名单格式
	if req.IPWhitelist != nil && len(*req.IPWhitelist) > 0 {
		if invalid := ip.ValidateIPPatterns(*req.IPWhitelist); len(invalid) > 0 {
			return nil, fmt.Errorf("%w: %v", ErrInvalidIPPattern, invalid)
		}
	}

	// 验证 IP 黑名单格式
	if req.IPBlacklist != nil && len(*req.IPBlacklist) > 0 {
		if invalid := ip.ValidateIPPatterns(*req.IPBlacklist); len(invalid) > 0 {
			return nil, fmt.Errorf("%w: %v", ErrInvalidIPPattern, invalid)
		}
	}

	// fields 只登记本次请求真正要改的列。quota_used 与 usage_5h/1d/7d 由计费热路径
	// 原子递增，除非用户显式点了"重置"，否则这里不用快照把它们写回去。
	var fields APIKeyUpdateFields
	// 下面若干分支会顺带把 Status 改回 active（配额扩容、清除过期等），
	// 所以用原始值比对来决定是否写 status，而不是只看 req.Status。
	originalStatus := apiKey.Status

	// 更新字段
	if req.Name != nil {
		apiKey.Name = html.EscapeString(*req.Name)
		fields.Name = true
	}

	if req.OrganizationSubscriptionID != nil {
		// 重新绑定为企业 Key
		orgSub, err := s.resolveBindableOrganizationSubscription(ctx, userID, *req.OrganizationSubscriptionID)
		if err != nil {
			return nil, err
		}
		if req.GroupIDSet && req.GroupID == nil {
			if orgSub.PlanID == nil {
				gid := orgSub.GroupID
				apiKey.GroupID = &gid
			} else {
				apiKey.GroupID = nil
			}
		} else if req.GroupID != nil && orgSub.PlanID != nil {
			if err := s.validateOrganizationPlanGroup(ctx, userID, orgSub, req.GroupID); err != nil {
				return nil, err
			}
			apiKey.GroupID = req.GroupID
		} else {
			// Omitted group_id preserves the historical representative-group
			// behavior when rebinding from older clients.
			gid := orgSub.GroupID
			apiKey.GroupID = &gid
		}
		apiKey.OrganizationSubscriptionID = req.OrganizationSubscriptionID
		apiKey.UserSubscriptionID = nil
		fields.GroupID = true
	} else if req.GroupIDSet && req.GroupID == nil {
		// An explicit null group selects automatic routing for a pinned plan.
		// An omitted group_id still means "keep the current route" below.
		if req.UserSubscriptionID != nil {
			if _, err := s.resolveBindableUserSubscription(ctx, userID, *req.UserSubscriptionID); err != nil {
				return nil, err
			}
			apiKey.UserSubscriptionID = req.UserSubscriptionID
		} else {
			apiKey.UserSubscriptionID = nil
		}
		apiKey.GroupID = nil
		apiKey.OrganizationSubscriptionID = nil
		apiKey.FallbackGroupIDs = nil
		fields.GroupID = true
		fields.FallbackGroupIDs = true
	} else if req.GroupID != nil {
		// 验证分组权限（个人 Key），并清除可能存在的企业绑定
		user, err := s.userRepo.GetByID(ctx, userID)
		if err != nil {
			return nil, fmt.Errorf("get user: %w", err)
		}

		group, err := s.groupRepo.GetByID(ctx, *req.GroupID)
		if err != nil {
			return nil, fmt.Errorf("get group: %w", err)
		}

		if !s.canUserBindGroup(ctx, user, group) {
			return nil, ErrGroupNotAllowed
		}

		if err := s.validatePinnedUserSubscription(ctx, userID, req.GroupID, req.UserSubscriptionID); err != nil {
			return nil, err
		}

		apiKey.GroupID = req.GroupID
		apiKey.OrganizationSubscriptionID = nil
		// 分组与扣费套餐一同提交，因此这里的套餐字段是权威的：给出即指定，
		// 省略即不指定。留着上一次的套餐会让它在换组后悄悄失效（新分组不在其
		// 覆盖范围内），用户却仍以为池子是自己选的那个。
		apiKey.UserSubscriptionID = req.UserSubscriptionID
		fields.GroupID = true
	} else if req.UserSubscriptionID != nil {
		// 只改扣费套餐、不动分组：按 Key 现有分组校验覆盖关系。
		if err := s.validatePinnedUserSubscription(ctx, userID, apiKey.GroupID, req.UserSubscriptionID); err != nil {
			return nil, err
		}
		apiKey.UserSubscriptionID = req.UserSubscriptionID
		apiKey.OrganizationSubscriptionID = nil
	}
	if req.PreferCompanyBalance != nil {
		apiKey.PreferCompanyBalance = *req.PreferCompanyBalance
		fields.PreferCompanyBalance = true
	}

	if req.FallbackGroupIDs != nil {
		user := apiKey.User
		if user == nil {
			user, err = s.userRepo.GetByID(ctx, userID)
			if err != nil {
				return nil, fmt.Errorf("get user: %w", err)
			}
		}
		if err := s.validateAPIKeyFallbackGroups(ctx, user, apiKey.GroupID, *req.FallbackGroupIDs); err != nil {
			return nil, err
		}
		apiKey.FallbackGroupIDs = append([]int64(nil), (*req.FallbackGroupIDs)...)
		fields.FallbackGroupIDs = true
	}

	if req.Status != nil {
		apiKey.Status = *req.Status
		fields.Status = true
	}

	// Update quota fields
	if req.Quota != nil {
		apiKey.Quota = *req.Quota
		fields.Quota = true
		// If quota now has room, or is changed to unlimited, reactivate exhausted keys.
		if apiKey.Status == StatusAPIKeyQuotaExhausted && (*req.Quota <= 0 || *req.Quota > apiKey.QuotaUsed) {
			apiKey.Status = StatusActive
		}
	}
	if req.ResetQuota != nil && *req.ResetQuota {
		apiKey.QuotaUsed = 0
		fields.QuotaUsed = true
		// If resetting quota and status was quota_exhausted, reactivate
		if apiKey.Status == StatusAPIKeyQuotaExhausted {
			apiKey.Status = StatusActive
		}
	}
	if req.ClearExpiration {
		apiKey.ExpiresAt = nil
		fields.ExpiresAt = true
		// If clearing expiry and status was expired, reactivate
		if apiKey.Status == StatusAPIKeyExpired {
			apiKey.Status = StatusActive
		}
	} else if req.ExpiresAt != nil {
		apiKey.ExpiresAt = req.ExpiresAt
		fields.ExpiresAt = true
		// If extending expiry and status was expired, reactivate
		if apiKey.Status == StatusAPIKeyExpired && time.Now().Before(*req.ExpiresAt) {
			apiKey.Status = StatusActive
		}
	}

	// 更新 IP 限制（nil 不修改，空数组清空设置）
	if req.IPWhitelist != nil {
		apiKey.IPWhitelist = *req.IPWhitelist
		fields.IPRules = true
	}
	if req.IPBlacklist != nil {
		apiKey.IPBlacklist = *req.IPBlacklist
		fields.IPRules = true
	}

	// Update rate limit configuration
	if req.RateLimit5h != nil {
		apiKey.RateLimit5h = *req.RateLimit5h
		fields.RateLimits = true
	}
	if req.RateLimit1d != nil {
		apiKey.RateLimit1d = *req.RateLimit1d
		fields.RateLimits = true
	}
	if req.RateLimit7d != nil {
		apiKey.RateLimit7d = *req.RateLimit7d
		fields.RateLimits = true
	}
	resetRateLimit := req.ResetRateLimitUsage != nil && *req.ResetRateLimitUsage
	if resetRateLimit {
		apiKey.Usage5h = 0
		apiKey.Usage1d = 0
		apiKey.Usage7d = 0
		apiKey.Window5hStart = nil
		apiKey.Window1dStart = nil
		apiKey.Window7dStart = nil
		fields.RateLimitUsage = true
	}

	// 上面的自动复活分支可能改了 status，这里统一登记。
	if apiKey.Status != originalStatus {
		fields.Status = true
	}

	if err := s.apiKeyRepo.Update(ctx, apiKey, fields); err != nil {
		return nil, fmt.Errorf("update api key: %w", err)
	}

	s.InvalidateAuthCacheByKey(ctx, apiKey.Key)
	s.compileAPIKeyIPRules(apiKey)

	// Invalidate Redis rate limit cache so reset takes effect immediately
	if resetRateLimit && s.rateLimitCacheInvalid != nil {
		_ = s.rateLimitCacheInvalid.InvalidateAPIKeyRateLimit(ctx, apiKey.ID)
	}

	return apiKey, nil
}

// Delete 删除API Key
func (s *APIKeyService) Delete(ctx context.Context, id int64, userID int64) error {
	key, ownerID, err := s.apiKeyRepo.GetKeyAndOwnerID(ctx, id)
	if err != nil {
		return fmt.Errorf("get api key: %w", err)
	}

	// 验证当前用户是否为该 API Key 的所有者
	if ownerID != userID {
		return ErrInsufficientPerms
	}

	// 事务内:写审计 + 软删除(tombstone)。
	if err := s.apiKeyRepo.DeleteWithAudit(ctx, id); err != nil {
		return fmt.Errorf("delete api key: %w", err)
	}

	// 删除成功后再清理缓存,避免"缓存已清但删除失败"的竞态。
	// 注意:不清零创建相关计数,否则"删除后反复新建"即可绕过创建限流。
	s.InvalidateAuthCacheByKey(ctx, key)
	s.lastUsedTouchL1.Delete(id)

	return nil
}

// ValidateKey 验证API Key是否有效（用于认证中间件）
func (s *APIKeyService) ValidateKey(ctx context.Context, key string) (*APIKey, *User, error) {
	// 获取API Key
	apiKey, err := s.GetByKey(ctx, key)
	if err != nil {
		return nil, nil, err
	}

	// 检查API Key状态
	if !apiKey.IsActive() {
		return nil, nil, infraerrors.Unauthorized("API_KEY_INACTIVE", "api key is not active")
	}

	// 获取用户信息
	user, err := s.userRepo.GetByID(ctx, apiKey.UserID)
	if err != nil {
		return nil, nil, fmt.Errorf("get user: %w", err)
	}

	// 检查用户状态
	if !user.IsActive() {
		return nil, nil, ErrUserNotActive
	}

	return apiKey, user, nil
}

// TouchLastUsed 通过防抖更新 api_keys.last_used_at，减少高频写放大。
// 该操作为尽力而为，不应阻塞主请求链路。
func (s *APIKeyService) TouchLastUsed(ctx context.Context, keyID int64) error {
	if keyID <= 0 {
		return nil
	}

	now := time.Now()
	if v, ok := s.lastUsedTouchL1.Load(keyID); ok {
		if nextAllowedAt, ok := v.(time.Time); ok && now.Before(nextAllowedAt) {
			return nil
		}
	}

	_, err, _ := s.lastUsedTouchSF.Do(strconv.FormatInt(keyID, 10), func() (any, error) {
		latest := time.Now()
		if v, ok := s.lastUsedTouchL1.Load(keyID); ok {
			if nextAllowedAt, ok := v.(time.Time); ok && latest.Before(nextAllowedAt) {
				return nil, nil
			}
		}

		if err := s.apiKeyRepo.UpdateLastUsed(ctx, keyID, latest); err != nil {
			s.lastUsedTouchL1.Store(keyID, latest.Add(apiKeyLastUsedFailBackoff))
			return nil, fmt.Errorf("touch api key last used: %w", err)
		}
		s.lastUsedTouchL1.Store(keyID, latest.Add(apiKeyLastUsedMinTouch))
		return nil, nil
	})
	return err
}

// IncrementUsage 增加API Key使用次数（可选：用于统计）
func (s *APIKeyService) IncrementUsage(ctx context.Context, keyID int64) error {
	// 使用Redis计数器
	if s.cache != nil {
		cacheKey := fmt.Sprintf("apikey:usage:%d:%s", keyID, timezone.Now().Format("2006-01-02"))
		if err := s.cache.IncrementDailyUsage(ctx, cacheKey); err != nil {
			return fmt.Errorf("increment usage: %w", err)
		}
		// 设置24小时过期
		_ = s.cache.SetDailyUsageExpiry(ctx, cacheKey, 24*time.Hour)
	}
	return nil
}

// BillingGroupInfo contains the display text for the group bound to an API key.
type BillingGroupInfo struct {
	Name        string `json:"group_name"`
	Description string `json:"group_description"`
}

// GetBillingGroupInfo loads display text only when requested by the billing endpoint.
func (s *APIKeyService) GetBillingGroupInfo(ctx context.Context, groupID int64, language string) (*BillingGroupInfo, error) {
	group, err := s.groupRepo.GetByIDLite(ctx, groupID)
	if err != nil {
		return nil, err
	}
	name, description := group.I18n.Localize(language, group.Name, group.Description)
	return &BillingGroupInfo{Name: name, Description: description}, nil
}

// GetAvailableGroups 获取用户有权限绑定的分组列表
// 返回用户可以选择的分组：
// - 标准类型分组：公开的（非专属）或用户被明确允许的
// - 订阅类型分组：用户有有效订阅的
func (s *APIKeyService) GetAvailableGroups(ctx context.Context, userID int64) ([]Group, error) {
	// 获取用户信息
	user, err := s.userRepo.GetByID(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("get user: %w", err)
	}

	// 获取所有活跃分组
	allGroups, err := s.groupRepo.ListActive(ctx)
	if err != nil {
		return nil, fmt.Errorf("list active groups: %w", err)
	}

	// 获取用户的所有有效订阅
	activeSubscriptions, err := s.userSubRepo.ListActiveByUserID(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("list active subscriptions: %w", err)
	}

	// 构建订阅分组 ID 集合
	subscribedGroupIDs := make(map[int64]bool)
	for _, sub := range activeSubscriptions {
		// 套餐订阅可能覆盖多个分组；不能只登记主分组，否则套餐内的
		// 其它分组不会进入 API Key 的可选列表。
		for _, groupID := range sub.CoveredGroupIDs() {
			subscribedGroupIDs[groupID] = true
		}
	}

	// 过滤出用户有权限的分组
	availableGroups := make([]Group, 0)
	for _, group := range allGroups {
		if s.canUserBindGroupInternal(user, &group, subscribedGroupIDs) {
			availableGroups = append(availableGroups, group)
		}
	}

	return availableGroups, nil
}

// canUserBindGroupInternal 内部方法，检查用户是否可以绑定分组（使用预加载的订阅数据）
func (s *APIKeyService) canUserBindGroupInternal(user *User, group *Group, subscribedGroupIDs map[int64]bool) bool {
	// 订阅类型分组：需要有效订阅
	if group.IsSubscriptionType() {
		return subscribedGroupIDs[group.ID]
	}
	// 标准类型分组：使用原有逻辑
	return user.CanBindGroup(group.ID, group.IsExclusive)
}

func (s *APIKeyService) validateAPIKeyFallbackGroups(ctx context.Context, user *User, primaryGroupID *int64, fallbackGroupIDs []int64) error {
	if len(fallbackGroupIDs) > maxAPIKeyFallbackGroups {
		return ErrInvalidFallbackGroups
	}
	if len(fallbackGroupIDs) == 0 {
		return nil
	}
	if primaryGroupID == nil || *primaryGroupID <= 0 {
		return ErrInvalidFallbackGroups
	}
	primaryGroup, err := s.groupRepo.GetByID(ctx, *primaryGroupID)
	if err != nil {
		return fmt.Errorf("get primary group: %w", err)
	}
	if primaryGroup == nil || !primaryGroup.IsActive() {
		return ErrGroupNotAllowed
	}
	seen := make(map[int64]struct{}, len(fallbackGroupIDs))
	for _, groupID := range fallbackGroupIDs {
		if groupID <= 0 || primaryGroupID != nil && groupID == *primaryGroupID {
			return ErrInvalidFallbackGroups
		}
		if _, exists := seen[groupID]; exists {
			return ErrInvalidFallbackGroups
		}
		seen[groupID] = struct{}{}

		group, err := s.groupRepo.GetByID(ctx, groupID)
		if err != nil {
			return fmt.Errorf("get fallback group: %w", err)
		}
		if group == nil || !group.IsActive() || !s.canUserBindGroup(ctx, user, group) {
			return ErrGroupNotAllowed
		}
		if group.Platform != primaryGroup.Platform {
			return ErrInvalidFallbackGroups
		}
	}
	return nil
}

// SelectPlanRouteGroup chooses the request group for a plan-bound API key.
// A key with an explicit group stays on that group. Auto mode has no saved
// group and selects the cheapest covered group that can serve the model.
func (s *APIKeyService) SelectPlanRouteGroup(ctx context.Context, apiKey *APIKey, requestedModel string) (*Group, error) {
	if apiKey == nil {
		return nil, nil
	}
	if (apiKey.UserSubscriptionID == nil || *apiKey.UserSubscriptionID <= 0) &&
		(apiKey.OrganizationSubscriptionID == nil || *apiKey.OrganizationSubscriptionID <= 0) {
		return apiKey.Group, nil
	}
	if apiKey.GroupID != nil && *apiKey.GroupID > 0 {
		return apiKey.Group, nil
	}
	groups, err := s.PlanCoveredGroups(ctx, apiKey)
	if err != nil {
		return nil, err
	}
	model := strings.ToLower(strings.TrimSpace(requestedModel))
	selected := selectCheapestGroup(groups, model)
	if selected == nil {
		return nil, fmt.Errorf("%w: %s", ErrNoAvailableAccounts, model)
	}
	return selected, nil
}

// PlanCoveredGroups returns the active groups covered by the subscription
// pinned to an API key. It is used by Auto model listing to expose the union
// of every covered group's models instead of only the group selected for one
// request.
func (s *APIKeyService) PlanCoveredGroups(ctx context.Context, apiKey *APIKey) ([]*Group, error) {
	if apiKey == nil {
		return nil, nil
	}
	if apiKey.OrganizationSubscriptionID != nil && *apiKey.OrganizationSubscriptionID > 0 {
		return s.organizationPlanCoveredGroups(ctx, apiKey)
	}
	if apiKey.UserSubscriptionID == nil || *apiKey.UserSubscriptionID <= 0 {
		return nil, nil
	}
	sub, err := s.resolveBindableUserSubscription(ctx, apiKey.UserID, *apiKey.UserSubscriptionID)
	if err != nil {
		return nil, err
	}
	groups := make([]*Group, 0, len(sub.CoveredGroupIDs()))
	for _, groupID := range sub.CoveredGroupIDs() {
		group, getErr := s.groupRepo.GetByID(ctx, groupID)
		if getErr != nil || group == nil || !group.IsActive() {
			continue
		}
		groups = append(groups, group)
	}
	return groups, nil
}

func (s *APIKeyService) organizationPlanCoveredGroups(ctx context.Context, apiKey *APIKey) ([]*Group, error) {
	if s.organizationRepo == nil || apiKey == nil || apiKey.OrganizationSubscriptionID == nil {
		return nil, ErrOrgSubscriptionNotFound
	}
	current, err := s.resolveBindableOrganizationSubscription(ctx, apiKey.UserID, *apiKey.OrganizationSubscriptionID)
	if err != nil {
		return nil, err
	}
	rows := []OrganizationSubscription{*current}
	if current.PlanID != nil {
		active, listErr := s.organizationRepo.ListActiveOrganizationSubscriptionsForMember(ctx, apiKey.UserID)
		if listErr != nil {
			return nil, listErr
		}
		rows = rows[:0]
		for _, row := range active {
			if row.OrganizationID == current.OrganizationID && row.PlanID != nil && *row.PlanID == *current.PlanID {
				rows = append(rows, row)
			}
		}
	}
	groups := make([]*Group, 0, len(rows))
	seen := make(map[int64]struct{}, len(rows))
	for _, row := range rows {
		if _, exists := seen[row.GroupID]; exists {
			continue
		}
		group, getErr := s.groupRepo.GetByID(ctx, row.GroupID)
		if getErr != nil || group == nil || !group.IsActive() {
			continue
		}
		seen[row.GroupID] = struct{}{}
		groups = append(groups, group)
	}
	return groups, nil
}

func selectCheapestGroup(groups []*Group, model string) *Group {
	var selected *Group
	selectedPrice := 0.0
	for _, group := range groups {
		if group == nil || !group.IsActive() || !groupSupportsModel(group, model) {
			continue
		}
		price := group.RateMultiplier * modelUnitPrice(model)
		if selected == nil || price < selectedPrice {
			selected = group
			selectedPrice = price
		}
	}
	return selected
}

func groupSupportsModel(group *Group, model string) bool {
	if group == nil {
		return false
	}
	// Model-list requests such as GET /v1/models do not carry a model name.
	// They still need a concrete group so the handler can enumerate models;
	// defer model-specific filtering until a request includes the model.
	if model == "" {
		return true
	}
	// A plan may cover groups from several providers. Public model IDs with a
	// known provider prefix must stay on that provider's group; otherwise Auto
	// mode can pick a cheaper unrelated group (for example a Grok group for a
	// gpt-* request) and only fail later inside the account scheduler.
	if targetPlatform, detected := DetectModelPlatform(model); detected &&
		group.Platform != targetPlatform && group.Platform != PlatformComposite {
		return false
	}
	if len(group.SupportedModelScopes) == 0 {
		return true
	}
	for _, scope := range group.SupportedModelScopes {
		scope = strings.ToLower(strings.TrimSpace(scope))
		if scope == "" || scope == "*" || scope == model || strings.HasPrefix(model, strings.TrimSuffix(scope, "*")) {
			return true
		}
	}
	return false
}

func modelUnitPrice(model string) float64 {
	switch {
	case strings.Contains(model, "opus"):
		return 15
	case strings.Contains(model, "sonnet"), strings.Contains(model, "gpt-4"), strings.Contains(model, "gemini-2.5-pro"):
		return 3
	default:
		return 1
	}
}

// ResolveAPIKeyRoutingCandidates returns the preferred group followed by the
// remaining groups covered by a plan and any configured fallback groups.
// Runtime-invalid candidates remain in the result with Unavailable set so
// routing can preserve order and diagnostics.
//
// Routing is decided by the group alone, including for a key that pins a
// subscription: two groups in one plan may serve the same models, so the group
// is what picks the upstream pool and the caller must stay in control of it.
// A pinned subscription only says which quota pool to charge (see
// PinnedSubscriptionForGroup), never which group to route to.
func (s *APIKeyService) ResolveAPIKeyRoutingCandidates(ctx context.Context, apiKey *APIKey) []APIKeyRoutingCandidate {
	if apiKey == nil {
		return nil
	}
	groupIDs := make([]int64, 0, 1+len(apiKey.FallbackGroupIDs))
	// An unassigned plan key is in Auto mode: its covered groups may span
	// platforms and all of them remain candidates until a request model picks
	// one. A plan-bound key with a saved primary group also needs the complete
	// plan coverage here: the saved group is only the preferred first candidate,
	// not a reason to reject a model that another covered group can serve.
	autoPlan := apiKey.GroupID == nil && ((apiKey.UserSubscriptionID != nil && *apiKey.UserSubscriptionID > 0) ||
		(apiKey.OrganizationSubscriptionID != nil && *apiKey.OrganizationSubscriptionID > 0))
	var userSubscription *UserSubscription
	if apiKey.UserSubscriptionID != nil && *apiKey.UserSubscriptionID > 0 && s.userSubRepo != nil {
		sub, err := s.userSubRepo.GetByID(ctx, *apiKey.UserSubscriptionID)
		if err != nil {
			return []APIKeyRoutingCandidate{{Unavailable: err}}
		}
		if sub == nil {
			// A legacy key without a group has no independent routing identity;
			// never let it fall through to an arbitrary group-based subscription.
			return []APIKeyRoutingCandidate{{Unavailable: ErrSubscriptionNotFound}}
		}
		if sub.UserID != apiKey.UserID {
			// The key cannot consume another user's quota pool.
			return []APIKeyRoutingCandidate{{Unavailable: ErrSubscriptionInvalid}}
		}
		userSubscription = sub
		// A multi-group subscription is a plan-style quota pool even for
		// legacy rows whose plan_id is missing. Do not collapse it to the
		// saved primary group, otherwise a model available only in another
		// covered group is rejected before that group is tried.
		if sub.PlanID != nil || len(sub.CoveredGroupIDs()) > 1 {
			autoPlan = true
		}
	}

	appendGroupID := func(groupID int64) {
		if groupID <= 0 {
			return
		}
		for _, existing := range groupIDs {
			if existing == groupID {
				return
			}
		}
		groupIDs = append(groupIDs, groupID)
	}
	if apiKey.GroupID != nil && *apiKey.GroupID > 0 {
		appendGroupID(*apiKey.GroupID)
	}
	if userSubscription != nil && (apiKey.GroupID == nil || userSubscription.PlanID != nil || len(userSubscription.CoveredGroupIDs()) > 1) {
		// A plan subscription covers multiple upstream groups. Keep the saved
		// group first when present, then let model/account selection try every
		// other covered group before reporting the model as unsupported.
		for _, groupID := range userSubscription.CoveredGroupIDs() {
			appendGroupID(groupID)
		}
	}
	if apiKey.GroupID == nil && apiKey.OrganizationSubscriptionID != nil && *apiKey.OrganizationSubscriptionID > 0 {
		groups, err := s.organizationPlanCoveredGroups(ctx, apiKey)
		if err != nil {
			return []APIKeyRoutingCandidate{{Unavailable: err}}
		}
		if len(groups) > 1 {
			// A multi-row organization plan can route across providers even when
			// the key has a saved primary group; the primary remains only the
			// first candidate.
			autoPlan = true
		}
		for _, group := range groups {
			if group != nil {
				appendGroupID(group.ID)
			}
		}
	}
	for _, groupID := range apiKey.FallbackGroupIDs {
		appendGroupID(groupID)
	}
	if len(groupIDs) == 0 && apiKey.UserSubscriptionID != nil && *apiKey.UserSubscriptionID > 0 {
		// Keep the failure actionable when a legacy subscription row has no
		// usable primary/covered group instead of returning a generic group error.
		return []APIKeyRoutingCandidate{{Unavailable: ErrSubscriptionNotFound}}
	}
	candidates := make([]APIKeyRoutingCandidate, 0, len(groupIDs))
	primaryPlatform := ""
	for index, groupID := range groupIDs {
		var group *Group
		if index == 0 && apiKey.Group != nil && apiKey.Group.ID == groupID {
			group = apiKey.Group
		} else {
			loaded, err := s.groupRepo.GetByID(ctx, groupID)
			if err != nil {
				candidates = append(candidates, APIKeyRoutingCandidate{Unavailable: err})
				continue
			}
			group = loaded
		}
		candidate := APIKeyRoutingCandidate{Group: group}
		if index == 0 && group != nil {
			primaryPlatform = group.Platform
		}
		if group == nil || !group.IsActive() {
			candidate.Unavailable = ErrGroupNotFound
		} else if index > 0 && !autoPlan && (primaryPlatform == "" || group.Platform != primaryPlatform) {
			candidate.Unavailable = ErrGroupNotAllowed
		} else if !group.IsSubscriptionType() && apiKey.User != nil && !apiKey.User.CanBindGroup(group.ID, group.IsExclusive) {
			candidate.Unavailable = ErrGroupNotAllowed
		}
		candidates = append(candidates, candidate)
	}
	return candidates
}

// PinnedSubscriptionForGroup returns the subscription the key pinned as its
// quota pool, but only when that subscription still covers the group the
// request actually routed to.
//
// The pin exists because a user may hold several plans that all cover one
// group; without it the pool would be chosen by a tie-break the user cannot
// see or control. It is deliberately scoped to the routed group: a fallback
// may land on a group the pinned plan does not cover, and charging that plan
// anyway would bill a group it never paid for. Returning nil there lets the
// caller fall back to resolving the pool from the group.
//
// nil is also returned when the pin no longer resolves (revoked, expired or
// belonging to someone else) so the request degrades to group-based resolution
// instead of failing outright — the group binding alone is still valid.
func (s *APIKeyService) PinnedSubscriptionForGroup(ctx context.Context, apiKey *APIKey, groupID int64) *UserSubscription {
	if apiKey == nil || apiKey.UserSubscriptionID == nil || *apiKey.UserSubscriptionID <= 0 || groupID <= 0 {
		return nil
	}
	sub, err := s.userSubRepo.GetByID(ctx, *apiKey.UserSubscriptionID)
	if err != nil || sub == nil {
		return nil
	}
	// 越权防线：Key 的持有者与订阅归属不一致时绝不能扣那条订阅。
	if sub.UserID != apiKey.UserID {
		return nil
	}
	if !sub.IsActive() || !sub.CoversGroup(groupID) {
		return nil
	}
	return sub
}

func (s *APIKeyService) SearchAPIKeys(ctx context.Context, userID int64, keyword string, limit int) ([]APIKey, error) {
	keys, err := s.apiKeyRepo.SearchAPIKeys(ctx, userID, keyword, limit)
	if err != nil {
		return nil, fmt.Errorf("search api keys: %w", err)
	}
	return keys, nil
}

// GetUserGroupVisibility 返回 user_allowed_groups 授权及有效订阅的分组 ID 集合，
// 以及该用户是否开启了公开分组限制。开启时公开分组的可见性也要落在该集合内。
//
// 与 GetAvailableGroups 的区别：这里保留普通授权分组的「橱窗」语义，不检查
// 分组是否活跃；有效订阅也授予对应分组的可见性。返回值恒非 nil。
func (s *APIKeyService) GetUserGroupVisibility(ctx context.Context, userID int64) (map[int64]struct{}, bool, error) {
	user, err := s.userRepo.GetByID(ctx, userID)
	if err != nil {
		return nil, false, fmt.Errorf("get user: %w", err)
	}
	allowed := make(map[int64]struct{}, len(user.AllowedGroups))
	for _, id := range user.AllowedGroups {
		allowed[id] = struct{}{}
	}
	subscriptions, err := s.userSubRepo.ListActiveByUserID(ctx, userID)
	if err != nil {
		return nil, false, fmt.Errorf("list active subscriptions: %w", err)
	}
	for _, sub := range subscriptions {
		for _, groupID := range sub.CoveredGroupIDs() {
			allowed[groupID] = struct{}{}
		}
	}
	return allowed, user.RestrictPublicGroups, nil
}

// GetUserGroupRates 获取用户的专属分组倍率配置
// 返回 map[groupID]rateMultiplier
func (s *APIKeyService) GetUserGroupRates(ctx context.Context, userID int64) (map[int64]float64, error) {
	if s.userGroupRateRepo == nil {
		return nil, nil
	}
	rates, err := s.userGroupRateRepo.GetByUserID(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("get user group rates: %w", err)
	}
	return rates, nil
}

// GetUserGroupDeniedModels 获取用户在各分组被禁用的模型，返回 map[groupID]models。
func (s *APIKeyService) GetUserGroupDeniedModels(ctx context.Context, userID int64) (map[int64][]string, error) {
	if s.userGroupRateRepo == nil {
		return nil, nil
	}
	denied, err := s.userGroupRateRepo.GetDeniedModelsByUserID(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("get user group denied models: %w", err)
	}
	return denied, nil
}

// CheckAPIKeyQuotaAndExpiry checks if the API key is valid for use (not expired, quota not exhausted)
// Returns nil if valid, error if invalid
func (s *APIKeyService) CheckAPIKeyQuotaAndExpiry(apiKey *APIKey) error {
	// Check expiration
	if apiKey.IsExpired() {
		return ErrAPIKeyExpired
	}

	// Check quota
	if apiKey.IsQuotaExhausted() {
		return ErrAPIKeyQuotaExhausted
	}

	return nil
}

// UpdateQuotaUsed updates the quota_used field after a request
// Also checks if quota is exhausted and updates status accordingly
func (s *APIKeyService) UpdateQuotaUsed(ctx context.Context, apiKeyID int64, cost float64) error {
	if cost <= 0 {
		return nil
	}

	type quotaStateReader interface {
		IncrementQuotaUsedAndGetState(ctx context.Context, id int64, amount float64) (*APIKeyQuotaUsageState, error)
	}

	if repo, ok := s.apiKeyRepo.(quotaStateReader); ok {
		state, err := repo.IncrementQuotaUsedAndGetState(ctx, apiKeyID, cost)
		if err != nil {
			return fmt.Errorf("increment quota used: %w", err)
		}
		if state != nil && state.Status == StatusAPIKeyQuotaExhausted && strings.TrimSpace(state.Key) != "" {
			s.InvalidateAuthCacheByKey(ctx, state.Key)
		}
		return nil
	}

	// Use repository to atomically increment quota_used
	newQuotaUsed, err := s.apiKeyRepo.IncrementQuotaUsed(ctx, apiKeyID, cost)
	if err != nil {
		return fmt.Errorf("increment quota used: %w", err)
	}

	// Check if quota is now exhausted and update status if needed
	apiKey, err := s.apiKeyRepo.GetByID(ctx, apiKeyID)
	if err != nil {
		return nil // Don't fail the request, just log
	}

	// If quota is set and now exhausted, update status
	if apiKey.Quota > 0 && newQuotaUsed >= apiKey.Quota {
		apiKey.Status = StatusAPIKeyQuotaExhausted
		// 只写 status：这条位于计费热路径，若整行回写会把刚刚原子递增的
		// quota_used 与限流用量按快照覆盖掉。
		if err := s.apiKeyRepo.Update(ctx, apiKey, APIKeyUpdateFields{Status: true}); err != nil {
			return nil // Don't fail the request
		}
		// Invalidate cache so next request sees the new status
		s.InvalidateAuthCacheByKey(ctx, apiKey.Key)
	}

	return nil
}

// GetRateLimitData returns rate limit usage and window state for an API key.
func (s *APIKeyService) GetRateLimitData(ctx context.Context, id int64) (*APIKeyRateLimitData, error) {
	return s.apiKeyRepo.GetRateLimitData(ctx, id)
}

// UpdateRateLimitUsage atomically increments rate limit usage counters in the DB.
func (s *APIKeyService) UpdateRateLimitUsage(ctx context.Context, apiKeyID int64, cost float64) error {
	if cost <= 0 {
		return nil
	}
	return s.apiKeyRepo.IncrementRateLimitUsage(ctx, apiKeyID, cost)
}
