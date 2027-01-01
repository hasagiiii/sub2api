package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"time"

	"entgo.io/ent/dialect"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/ent/organization"
	"github.com/Wei-Shaw/sub2api/ent/paymentauditlog"
	"github.com/Wei-Shaw/sub2api/ent/paymentorder"
	"github.com/Wei-Shaw/sub2api/internal/payment"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/servertiming"
	"github.com/shopspring/decimal"
)

// ErrOrderNotFound is returned by HandlePaymentNotification when the webhook
// references an out_trade_no that does not exist in our DB. Callers (webhook
// handlers) should treat this as a terminal, non-retryable condition and still
// respond with a 2xx success to the provider — otherwise the provider will keep
// retrying forever (e.g. when a foreign environment's webhook endpoint is
// misconfigured to point at us, or when our orders table has been wiped).
var ErrOrderNotFound = errors.New("payment order not found")

const paymentFulfillmentLeaseDuration = 5 * time.Minute

type paymentFulfillmentLease struct {
	version time.Time
}

// --- Payment Notification & Fulfillment ---

func (s *PaymentService) HandlePaymentNotification(ctx context.Context, n *payment.PaymentNotification, pk string) error {
	if n.Status != payment.NotificationStatusSuccess {
		return nil
	}
	// Look up order by out_trade_no (the external order ID we sent to the provider)
	order, err := s.entClient.PaymentOrder.Query().Where(paymentorder.OutTradeNo(n.OrderID)).Only(ctx)
	if err != nil {
		// Fallback only for true legacy "sub2_N" DB-ID payloads when the
		// current out_trade_no lookup genuinely did not find an order.
		if oid, ok := parseLegacyPaymentOrderID(n.OrderID, err); ok {
			return s.confirmPayment(ctx, oid, n.TradeNo, n.Amount, pk, n.Metadata)
		}
		if dbent.IsNotFound(err) {
			return fmt.Errorf("%w: out_trade_no=%s", ErrOrderNotFound, n.OrderID)
		}
		return fmt.Errorf("lookup order failed for out_trade_no %s: %w", n.OrderID, err)
	}
	return s.confirmPayment(ctx, order.ID, n.TradeNo, n.Amount, pk, n.Metadata)
}

// ConfirmNotificationUpstream asks providers that implement
// payment.NotificationConfirmer to confirm a verified success notification
// against the upstream order, using the same instance that verified it.
// Failures are recorded on the order's audit trail and returned so the webhook
// answers non-success and the gateway retries.
func (s *PaymentService) ConfirmNotificationUpstream(ctx context.Context, prov payment.Provider, n *payment.PaymentNotification) error {
	confirmer, ok := prov.(payment.NotificationConfirmer)
	if !ok || n == nil || n.Status != payment.NotificationStatusSuccess {
		return nil
	}
	notifiedTradeNo := n.TradeNo
	finishProviderCall := servertiming.ObserveDependency(ctx, "payment")
	err := confirmer.ConfirmNotification(ctx, n)
	finishProviderCall()
	if err == nil {
		return nil
	}
	if order, lookupErr := s.entClient.PaymentOrder.Query().Where(paymentorder.OutTradeNo(n.OrderID)).Only(ctx); lookupErr == nil {
		s.writeAuditLog(ctx, order.ID, "PAYMENT_UPSTREAM_UNCONFIRMED", prov.ProviderKey(), map[string]any{
			"detail":  err.Error(),
			"tradeNo": notifiedTradeNo,
			"amount":  n.Amount,
		})
	}
	return err
}

func parseLegacyPaymentOrderID(orderID string, lookupErr error) (int64, bool) {
	if !dbent.IsNotFound(lookupErr) {
		return 0, false
	}
	orderID = strings.TrimSpace(orderID)
	if !strings.HasPrefix(orderID, orderIDPrefix) {
		return 0, false
	}
	trimmed := strings.TrimPrefix(orderID, orderIDPrefix)
	if trimmed == "" || trimmed == orderID {
		return 0, false
	}
	oid, err := strconv.ParseInt(trimmed, 10, 64)
	if err != nil || oid <= 0 {
		return 0, false
	}
	return oid, true
}

func (s *PaymentService) confirmPayment(ctx context.Context, oid int64, tradeNo string, paid float64, pk string, metadata map[string]string) error {
	o, err := s.entClient.PaymentOrder.Get(ctx, oid)
	if err != nil {
		slog.Error("order not found", "orderID", oid)
		return nil
	}
	instanceProviderKey := ""
	if inst, instErr := s.getOrderProviderInstance(ctx, o); instErr == nil && inst != nil {
		instanceProviderKey = inst.ProviderKey
	}
	expectedProviderKey := expectedNotificationProviderKeyForOrder(s.registry, o, instanceProviderKey)
	if expectedProviderKey != "" && strings.TrimSpace(pk) != "" && !strings.EqualFold(expectedProviderKey, strings.TrimSpace(pk)) {
		s.writeAuditLog(ctx, o.ID, "PAYMENT_PROVIDER_MISMATCH", pk, map[string]any{
			"expectedProvider": expectedProviderKey,
			"actualProvider":   pk,
			"tradeNo":          tradeNo,
		})
		return fmt.Errorf("provider mismatch: expected %s, got %s", expectedProviderKey, pk)
	}
	if err := validateProviderNotificationMetadata(o, pk, metadata); err != nil {
		s.writeAuditLog(ctx, o.ID, "PAYMENT_PROVIDER_METADATA_MISMATCH", pk, map[string]any{
			"detail":  err.Error(),
			"tradeNo": tradeNo,
		})
		return err
	}
	if !isValidProviderAmount(paid) {
		s.writeAuditLog(ctx, o.ID, "PAYMENT_INVALID_AMOUNT", pk, map[string]any{
			"expected": o.PayAmount,
			"paid":     paid,
			"tradeNo":  tradeNo,
		})
		return fmt.Errorf("invalid paid amount from provider: %v", paid)
	}
	if paymentAmountDiffExceedsTolerance(paid, o.PayAmount, PaymentOrderCurrency(o)) {
		s.writeAuditLog(ctx, o.ID, "PAYMENT_AMOUNT_MISMATCH", pk, map[string]any{"expected": o.PayAmount, "paid": paid, "tradeNo": tradeNo})
		return fmt.Errorf("amount mismatch: expected %s, got %s", strconv.FormatFloat(o.PayAmount, 'f', -1, 64), strconv.FormatFloat(paid, 'f', -1, 64))
	}
	return s.toPaid(ctx, o, tradeNo, paid, pk)
}

func paymentAmountToleranceDecimalForCurrency(currency string) decimal.Decimal {
	minorUnit := payment.CurrencyMinorUnit(currency)
	if minorUnit <= 2 {
		return decimal.NewFromFloat(amountToleranceCNY)
	}
	return decimal.New(5, -int32(minorUnit+1))
}

func paymentAmountDiffExceedsTolerance(actual, expected float64, currency string) bool {
	if math.IsNaN(actual) || math.IsInf(actual, 0) || math.IsNaN(expected) || math.IsInf(expected, 0) {
		return true
	}
	return decimal.NewFromFloat(actual).
		Sub(decimal.NewFromFloat(expected)).
		Abs().
		GreaterThan(paymentAmountToleranceDecimalForCurrency(currency))
}

func paymentAmountExceedsByMoreThanTolerance(amount, limit float64, currency string) bool {
	if math.IsNaN(amount) || math.IsInf(amount, 0) || math.IsNaN(limit) || math.IsInf(limit, 0) {
		return true
	}
	return decimal.NewFromFloat(amount).
		Sub(decimal.NewFromFloat(limit)).
		GreaterThan(paymentAmountToleranceDecimalForCurrency(currency))
}

func isValidProviderAmount(amount float64) bool {
	return amount > 0 && !math.IsNaN(amount) && !math.IsInf(amount, 0)
}

func validateProviderNotificationMetadata(order *dbent.PaymentOrder, providerKey string, metadata map[string]string) error {
	return validateProviderSnapshotMetadata(order, providerKey, metadata)
}

func expectedNotificationProviderKey(registry *payment.Registry, orderPaymentType string, orderProviderKey string, instanceProviderKey string) string {
	if key := strings.TrimSpace(instanceProviderKey); key != "" {
		return key
	}
	if key := strings.TrimSpace(orderProviderKey); key != "" {
		return key
	}
	if registry != nil {
		if key := strings.TrimSpace(registry.GetProviderKey(payment.PaymentType(orderPaymentType))); key != "" {
			return key
		}
	}
	return strings.TrimSpace(orderPaymentType)
}

func (s *PaymentService) toPaid(ctx context.Context, o *dbent.PaymentOrder, tradeNo string, paid float64, pk string) error {
	previousStatus := o.Status
	now := time.Now()
	// A verified success notification means the money has already moved, so
	// an expired order is recovered no matter how long ago it expired, the
	// same as a cancelled one. Gateways such as EasyPay keep the hosted
	// cashier open after our local expiry, so late payments are normal.
	c, err := s.entClient.PaymentOrder.Update().Where(
		paymentorder.IDEQ(o.ID),
		paymentorder.StatusIn(OrderStatusPending, OrderStatusCancelled, OrderStatusExpired),
	).SetStatus(OrderStatusPaid).SetPayAmount(paid).SetPaymentTradeNo(tradeNo).SetPaidAt(now).ClearFailedAt().ClearFailedReason().Save(ctx)
	if err != nil {
		return fmt.Errorf("update to PAID: %w", err)
	}
	if c == 0 {
		return s.alreadyProcessed(ctx, o)
	}
	if previousStatus == OrderStatusCancelled || previousStatus == OrderStatusExpired {
		slog.Info("order recovered from webhook payment success",
			"orderID", o.ID,
			"previousStatus", previousStatus,
			"tradeNo", tradeNo,
			"provider", pk,
		)
		s.writeAuditLog(ctx, o.ID, "ORDER_RECOVERED", pk, map[string]any{
			"previous_status": previousStatus,
			"tradeNo":         tradeNo,
			"paidAmount":      paid,
			"reason":          "webhook payment success received after order " + previousStatus,
		})
	}
	s.writeAuditLog(ctx, o.ID, "ORDER_PAID", pk, map[string]any{"tradeNo": tradeNo, "paidAmount": paid})
	return s.executeFulfillment(ctx, o.ID)
}

func (s *PaymentService) alreadyProcessed(ctx context.Context, o *dbent.PaymentOrder) error {
	cur, err := s.entClient.PaymentOrder.Get(ctx, o.ID)
	if err != nil {
		return nil
	}
	switch cur.Status {
	case OrderStatusCompleted, OrderStatusRefunded:
		return nil
	case OrderStatusFailed, OrderStatusPaid, OrderStatusRecharging:
		return s.executeFulfillment(ctx, o.ID)
	default:
		return nil
	}
}

func (s *PaymentService) executeFulfillment(ctx context.Context, oid int64) error {
	o, err := s.entClient.PaymentOrder.Get(ctx, oid)
	if err != nil {
		return fmt.Errorf("get order: %w", err)
	}
	switch o.OrderType {
	case payment.OrderTypeSubscription:
		return s.ExecuteSubscriptionFulfillment(ctx, oid)
	case payment.OrderTypeBalance:
		return s.ExecuteBalanceFulfillment(ctx, oid)
	default:
		// 不支持的订单类型不履约：标记 FAILED 后正常返回，避免支付回调持续 500 重试。
		s.rejectUnsupportedOrderType(ctx, o)
		return nil
	}
}

func isSupportedPaymentOrderType(orderType string) bool {
	return orderType == payment.OrderTypeBalance || orderType == payment.OrderTypeSubscription
}

func (s *PaymentService) rejectUnsupportedOrderType(ctx context.Context, o *dbent.PaymentOrder) {
	reason := "unsupported order type: " + o.OrderType
	c, err := s.entClient.PaymentOrder.Update().
		Where(
			paymentorder.IDEQ(o.ID),
			paymentorder.StatusIn(OrderStatusPaid, OrderStatusRecharging),
		).
		SetStatus(OrderStatusFailed).SetFailedAt(time.Now()).SetFailedReason(reason).Save(ctx)
	if err != nil {
		slog.Error("mark unsupported order type FAILED", "orderID", o.ID, "error", err)
		return
	}
	if c > 0 {
		slog.Warn("payment order with unsupported order type not fulfilled", "orderID", o.ID, "orderType", o.OrderType)
		s.writeAuditLog(ctx, o.ID, "FULFILLMENT_FAILED", "system", map[string]any{"reason": reason})
	}
}

func (s *PaymentService) ExecuteBalanceFulfillment(ctx context.Context, oid int64) error {
	o, err := s.entClient.PaymentOrder.Get(ctx, oid)
	if err != nil {
		return infraerrors.NotFound("NOT_FOUND", "order not found")
	}
	if o.OrderType != payment.OrderTypeBalance {
		return infraerrors.BadRequest("INVALID_ORDER_TYPE", "order is not a balance order")
	}
	if o.Status == OrderStatusCompleted {
		return nil
	}
	if psIsRefundStatus(o.Status) {
		return infraerrors.BadRequest("INVALID_STATUS", "refund-related order cannot fulfill")
	}
	if o.Status != OrderStatusPaid && o.Status != OrderStatusFailed && o.Status != OrderStatusRecharging {
		return infraerrors.BadRequest("INVALID_STATUS", "order cannot fulfill in status "+o.Status)
	}
	lease, err := s.acquirePaymentFulfillmentLease(ctx, o)
	if err != nil {
		return err
	}
	if lease == nil {
		return nil
	}
	if err := s.doBalance(ctx, o, lease); err != nil {
		s.markFailed(ctx, oid, lease, err)
		return err
	}
	return nil
}

func (s *PaymentService) acquirePaymentFulfillmentLease(ctx context.Context, o *dbent.PaymentOrder) (*paymentFulfillmentLease, error) {
	if o == nil {
		return nil, infraerrors.BadRequest("INVALID_STATUS", "nil payment order")
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	staleBefore := now.Add(-paymentFulfillmentLeaseDuration)
	updated, err := s.entClient.PaymentOrder.Update().
		Where(
			paymentorder.IDEQ(o.ID),
			paymentorder.Or(
				paymentorder.StatusIn(OrderStatusPaid, OrderStatusFailed),
				paymentorder.And(
					paymentorder.StatusEQ(OrderStatusRecharging),
					paymentorder.UpdatedAtLTE(staleBefore),
				),
			),
		).
		SetStatus(OrderStatusRecharging).
		SetUpdatedAt(now).
		ClearFailedAt().
		ClearFailedReason().
		Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("acquire fulfillment lease: %w", err)
	}
	if updated == 0 {
		current, getErr := s.entClient.PaymentOrder.Get(ctx, o.ID)
		if getErr != nil {
			return nil, fmt.Errorf("reload fulfillment lease: %w", getErr)
		}
		if current.Status == OrderStatusCompleted {
			return nil, nil
		}
		if current.Status == OrderStatusRecharging {
			return nil, infraerrors.Conflict("CONFLICT", "order is being processed")
		}
		return nil, infraerrors.Conflict("CONFLICT", "order status changed while acquiring fulfillment lease")
	}

	// Reload the persisted timestamp instead of trusting application clock precision.
	claimed, err := s.entClient.PaymentOrder.Get(ctx, o.ID)
	if err != nil {
		return nil, fmt.Errorf("reload acquired fulfillment lease: %w", err)
	}
	if claimed.Status != OrderStatusRecharging {
		return nil, infraerrors.Conflict("CONFLICT", "fulfillment lease was lost")
	}
	return &paymentFulfillmentLease{version: claimed.UpdatedAt}, nil
}

// redeemAction represents the idempotency decision for balance fulfillment.
type redeemAction int

const (
	// redeemActionCreate: code does not exist — create it, then redeem.
	redeemActionCreate redeemAction = iota
	// redeemActionRedeem: code exists but is unused — skip creation, redeem only.
	redeemActionRedeem
	// redeemActionSkipCompleted: code exists and is already used — skip to mark completed.
	redeemActionSkipCompleted
)

// resolveRedeemAction decides the idempotency action based on an existing redeem code lookup.
// existing is the result of GetByCode; lookupErr is the error from that call.
func resolveRedeemAction(existing *RedeemCode, lookupErr error) (redeemAction, error) {
	if lookupErr != nil {
		if errors.Is(lookupErr, ErrRedeemCodeNotFound) {
			return redeemActionCreate, nil
		}
		return redeemActionCreate, fmt.Errorf("lookup payment redeem code: %w", lookupErr)
	}
	if existing == nil {
		return redeemActionCreate, nil
	}
	if existing.IsUsed() {
		return redeemActionSkipCompleted, nil
	}
	return redeemActionRedeem, nil
}

func validatePaymentRedeemCode(o *dbent.PaymentOrder, code *RedeemCode) error {
	if o == nil || code == nil {
		return errors.New("payment redeem code validation requires an order and code")
	}
	if code.Code != o.RechargeCode {
		return fmt.Errorf("payment redeem code mismatch for order %d", o.ID)
	}
	if code.Type != RedeemTypeBalance {
		return fmt.Errorf("payment redeem code type mismatch for order %d: got %s", o.ID, code.Type)
	}
	if math.IsNaN(code.Value) || math.IsInf(code.Value, 0) || math.Abs(code.Value-o.Amount) > 1e-8 {
		return fmt.Errorf("payment redeem code amount mismatch for order %d: expected %.8f, got %.8f", o.ID, o.Amount, code.Value)
	}
	switch code.Status {
	case StatusUnused:
		if code.UsedBy != nil {
			return fmt.Errorf("unused payment redeem code has a user for order %d", o.ID)
		}
	case StatusUsed:
		if code.UsedBy == nil || *code.UsedBy != o.UserID {
			return fmt.Errorf("payment redeem code user mismatch for order %d", o.ID)
		}
	default:
		return fmt.Errorf("payment redeem code has invalid status for order %d: %s", o.ID, code.Status)
	}
	return nil
}

func (s *PaymentService) doBalance(ctx context.Context, o *dbent.PaymentOrder, lease *paymentFulfillmentLease) error {
	// Idempotency: check if redeem code already exists (from a previous partial run)
	existing, lookupErr := s.redeemService.GetByCode(ctx, o.RechargeCode)
	action, err := resolveRedeemAction(existing, lookupErr)
	if err != nil {
		return err
	}
	if existing != nil {
		if err := validatePaymentRedeemCode(o, existing); err != nil {
			return err
		}
	}

	switch action {
	case redeemActionSkipCompleted:
		if err := s.applyAffiliateRebateForOrder(ctx, o); err != nil {
			return err
		}
		// Code already created and redeemed — just mark completed
		return s.markCompleted(ctx, o, lease, "RECHARGE_SUCCESS")
	case redeemActionCreate:
		rc := &RedeemCode{Code: o.RechargeCode, Type: RedeemTypeBalance, Value: o.Amount, Status: StatusUnused}
		if err := s.redeemService.CreateCode(ctx, rc); err != nil {
			return fmt.Errorf("create redeem code: %w", err)
		}
	case redeemActionRedeem:
		// Code exists but unused — skip creation, proceed to redeem
	}
	if _, err := s.redeemService.redeemForPaymentFulfillment(ctx, o.UserID, o.RechargeCode); err != nil {
		return fmt.Errorf("redeem balance: %w", err)
	}
	if err := s.applyAffiliateRebateForOrder(ctx, o); err != nil {
		return err
	}
	return s.markCompleted(ctx, o, lease, "RECHARGE_SUCCESS")
}

func (s *PaymentService) markCompleted(ctx context.Context, o *dbent.PaymentOrder, lease *paymentFulfillmentLease, auditAction string) error {
	if lease == nil {
		return errors.New("missing payment fulfillment lease")
	}
	now := time.Now()
	updated, err := s.entClient.PaymentOrder.Update().Where(
		paymentorder.IDEQ(o.ID),
		paymentorder.StatusEQ(OrderStatusRecharging),
		paymentorder.UpdatedAtEQ(lease.version),
	).SetStatus(OrderStatusCompleted).SetCompletedAt(now).Save(ctx)
	if err != nil {
		return fmt.Errorf("mark completed: %w", err)
	}
	if updated == 0 {
		current, getErr := s.entClient.PaymentOrder.Get(ctx, o.ID)
		if getErr == nil && current.Status == OrderStatusCompleted {
			return nil
		}
		return infraerrors.Conflict("CONFLICT", "fulfillment lease was lost before completion")
	}
	o.CompletedAt = &now
	if !s.hasAuditLog(ctx, o.ID, auditAction) {
		s.writeAuditLog(ctx, o.ID, auditAction, "system", map[string]any{
			"rechargeCode":   o.RechargeCode,
			"creditedAmount": o.Amount,
			"payAmount":      o.PayAmount,
		})
		s.dispatchPaymentFulfillmentNotification(o, auditAction)
	}
	if s.costCenter != nil {
		amount := o.Amount
		originalAmount := o.PayAmount
		currency := PaymentOrderCurrency(o)
		key := fmt.Sprintf("payment-order:%d:income", o.ID)
		_, _ = s.costCenter.CreateEvent(ctx, &CreateCostCenterEventInput{EventType: CostEventIncome, SourceType: "payment_order", SourceID: costCenterStringPtr(strconv.FormatInt(o.ID, 10)), IdempotencyKey: &key, UserID: &o.UserID, Category: o.OrderType, AmountUSD: amount, OriginalAmount: &originalAmount, OriginalCurrency: &currency, OccurredAt: o.CompletedAt, Note: "payment order settled"})
		if o.OrderType == payment.OrderTypeBalance && o.BonusAmount > 0 {
			bonusKey := fmt.Sprintf("payment-order:%d:recharge-bonus-expense", o.ID)
			_, _ = s.costCenter.CreateEvent(ctx, &CreateCostCenterEventInput{
				EventType:      CostEventExpense,
				Status:         "settled",
				SourceType:     "recharge_bonus",
				SourceID:       costCenterStringPtr(strconv.FormatInt(o.ID, 10)),
				IdempotencyKey: &bonusKey,
				UserID:         &o.UserID,
				Category:       "recharge_bonus",
				AmountUSD:      o.BonusAmount,
				OccurredAt:     o.CompletedAt,
				Note:           "recharge bonus granted",
			})
		}
		if o.OrderType == payment.OrderTypeSubscription && o.PlanID != nil && o.SubscriptionDays != nil {
			if plan, err := s.entClient.SubscriptionPlan.Get(ctx, *o.PlanID); err == nil {
				starts := now
				if o.CompletedAt != nil {
					starts = *o.CompletedAt
				}
				expires := starts.AddDate(0, 0, *o.SubscriptionDays)
				if snapshotter, ok := s.costCenter.(interface {
					SnapshotSubscriptionEntitlement(context.Context, *SubscriptionEntitlementSnapshot) error
				}); ok {
					// 打包授予：每个分组各记一条权益行（唯一键为 order_id + group_id）。
					// 价格与标准配额按分组数均摊，否则 N 个分组会各自按全额记账，
					// 把一笔订单的收入放大 N 倍、并压低成本中心的 realization_factor。
					groupIDs := OrderSubscriptionGroupIDs(o)
					if len(groupIDs) > 0 {
						share := amount / float64(len(groupIDs))
						quotaShare := plan.StandardQuotaTokens / int64(len(groupIDs))
						for _, gid := range groupIDs {
							groupID := gid
							_ = snapshotter.SnapshotSubscriptionEntitlement(ctx, &SubscriptionEntitlementSnapshot{OrderID: o.ID, UserID: o.UserID, PlanID: o.PlanID, GroupID: &groupID, PriceUSD: share, StandardQuotaTokens: quotaShare, StartsAt: starts, ExpiresAt: expires})
						}
					}
				}
			}
		}
	}
	return nil
}

func costCenterStringPtr(v string) *string { return &v }

func (s *PaymentService) dispatchPaymentFulfillmentNotification(o *dbent.PaymentOrder, auditAction string) {
	if s == nil || s.notificationEmailService == nil || o == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), emailSendTimeout)
		defer cancel()
		var err error
		switch auditAction {
		case "RECHARGE_SUCCESS":
			err = s.sendBalanceRechargeSuccessNotification(ctx, o)
		case "SUBSCRIPTION_SUCCESS":
			err = s.sendSubscriptionPurchaseSuccessNotification(ctx, o)
		default:
			return
		}
		if err != nil {
			slog.Warn("payment fulfillment notification email failed", "order_id", o.ID, "action", auditAction, "err", err.Error())
		}
	}()
}

func (s *PaymentService) sendBalanceRechargeSuccessNotification(ctx context.Context, o *dbent.PaymentOrder) error {
	currentBalance := ""
	if s.userRepo != nil {
		if user, err := s.userRepo.GetByID(ctx, o.UserID); err == nil && user != nil {
			currentBalance = fmt.Sprintf("%.2f", user.Balance)
		}
	}
	return s.notificationEmailService.Send(ctx, NotificationEmailSendInput{
		Event:          NotificationEmailEventBalanceRechargeSuccess,
		RecipientEmail: o.UserEmail,
		RecipientName:  firstNonEmpty(o.UserName, o.UserEmail),
		UserID:         o.UserID,
		SourceType:     "payment_order",
		SourceID:       strconv.FormatInt(o.ID, 10),
		Variables: map[string]string{
			"recharge_amount": fmt.Sprintf("%.2f", o.Amount),
			"current_balance": currentBalance,
			"order_id":        strconv.FormatInt(o.ID, 10),
		},
	})
}

func (s *PaymentService) sendSubscriptionPurchaseSuccessNotification(ctx context.Context, o *dbent.PaymentOrder) error {
	variables := map[string]string{
		"subscription_group": "Subscription",
		"subscription_days":  "",
		"expiry_time":        "",
		"order_id":           strconv.FormatInt(o.ID, 10),
	}
	if o.SubscriptionDays != nil {
		variables["subscription_days"] = strconv.Itoa(*o.SubscriptionDays)
	}
	// 打包授予：邮件列出全部分组名，到期时间取各分组订阅中最早的一个（最保守的
	// 口径，避免让用户以为所有权益都到最晚那个时间）。
	groupIDs := OrderSubscriptionGroupIDs(o)
	if len(groupIDs) > 0 {
		names := make([]string, 0, len(groupIDs))
		var earliest *time.Time
		for _, gid := range groupIDs {
			if s.groupRepo != nil {
				if group, err := s.groupRepo.GetByID(ctx, gid); err == nil && group != nil && strings.TrimSpace(group.Name) != "" {
					names = append(names, group.Name)
				}
			}
			if s.subscriptionSvc != nil {
				if sub, err := s.subscriptionSvc.GetActiveSubscription(ctx, o.UserID, gid); err == nil && sub != nil {
					if earliest == nil || sub.ExpiresAt.Before(*earliest) {
						expiresAt := sub.ExpiresAt
						earliest = &expiresAt
					}
				}
			}
		}
		if len(names) > 0 {
			variables["subscription_group"] = strings.Join(names, ", ")
		}
		if earliest != nil {
			variables["expiry_time"] = earliest.Format("2006-01-02 15:04")
		}
	}
	return s.notificationEmailService.Send(ctx, NotificationEmailSendInput{
		Event:          NotificationEmailEventSubscriptionPurchaseSuccess,
		RecipientEmail: o.UserEmail,
		RecipientName:  firstNonEmpty(o.UserName, o.UserEmail),
		UserID:         o.UserID,
		SourceType:     "payment_order",
		SourceID:       strconv.FormatInt(o.ID, 10),
		Variables:      variables,
	})
}

func (s *PaymentService) ExecuteSubscriptionFulfillment(ctx context.Context, oid int64) error {
	o, err := s.entClient.PaymentOrder.Get(ctx, oid)
	if err != nil {
		return infraerrors.NotFound("NOT_FOUND", "order not found")
	}
	if o.Status == OrderStatusCompleted {
		return nil
	}
	if psIsRefundStatus(o.Status) {
		return infraerrors.BadRequest("INVALID_STATUS", "refund-related order cannot fulfill")
	}
	if o.Status != OrderStatusPaid && o.Status != OrderStatusFailed && o.Status != OrderStatusRecharging {
		return infraerrors.BadRequest("INVALID_STATUS", "order cannot fulfill in status "+o.Status)
	}
	if len(OrderSubscriptionGroupIDs(o)) == 0 || o.SubscriptionDays == nil {
		return infraerrors.BadRequest("INVALID_STATUS", "missing subscription info")
	}
	lease, err := s.acquirePaymentFulfillmentLease(ctx, o)
	if err != nil {
		return err
	}
	if lease == nil {
		return nil
	}
	if err := s.doSub(ctx, o, lease); err != nil {
		s.markFailed(ctx, oid, lease, err)
		return err
	}
	return nil
}

func (s *PaymentService) doSub(ctx context.Context, o *dbent.PaymentOrder, lease *paymentFulfillmentLease) error {
	// 以订单快照为准遍历全部分组：套餐可能已被改绑/删除，已付款订单的履约范围
	// 必须固定在下单那一刻。
	groupIDs := OrderSubscriptionGroupIDs(o)
	days := *o.SubscriptionDays
	// 先整体校验：任一分组失效就整单不发放，避免用户付了全款只拿到部分权益。
	for _, gid := range groupIDs {
		g, err := s.groupRepo.GetByID(ctx, gid)
		if err != nil || g.Status != payment.EntityStatusActive {
			return fmt.Errorf("group %d no longer exists or inactive", gid)
		}
	}

	// 个人订阅：一笔订单只发【一条】覆盖全部分组的订阅，这些分组共享它的那一
	// 份额度池。绝不能按分组各发一条——限额是套餐级的，每组一条会让用户用一份
	// 钱拿到分组数倍的额度。
	//
	// 企业订阅是另一套模型：仍按分组逐条发放以保留 API Key 绑定入口，但带
	// plan_id 的行会按套餐限额规则共享套餐额度；完全未配置套餐限额时才按分组独立。
	if o.OrganizationID != nil {
		for _, gid := range groupIDs {
			if err := s.ensurePaymentOrganizationSubscriptionAssigned(ctx, o, *o.OrganizationID, gid, days); err != nil {
				return err
			}
		}
	} else if err := s.ensurePaymentSubscriptionAssigned(ctx, o, groupIDs, days); err != nil {
		return err
	}
	// 订阅成功后结算邀请返利。
	// 返利按订单 ID + 金额做审计去重，重复调用是安全的。
	if err := s.applyAffiliateRebateForOrder(ctx, o); err != nil {
		return err
	}
	return s.markCompleted(ctx, o, lease, "SUBSCRIPTION_SUCCESS")
}

// ensurePaymentOrganizationSubscriptionAssigned provisions/extends the
// company subscription for a paid enterprise subscription order. It mirrors the
// idempotency guarantees of ensurePaymentSubscriptionAssigned: the
// SUBSCRIPTION_ASSIGNED audit log gates re-entry, and the underlying fulfiller
// is itself idempotent on orderID.
func (s *PaymentService) ensurePaymentOrganizationSubscriptionAssigned(ctx context.Context, o *dbent.PaymentOrder, orgID, groupID int64, days int) error {
	if s.orgSubFulfiller == nil {
		return errors.New("organization subscription fulfiller is unavailable")
	}
	alreadyAssigned, err := hasPaymentSubscriptionAssignmentAudit(ctx, s.entClient, o.ID, groupID)
	if err != nil {
		return fmt.Errorf("check subscription assignment audit: %w", err)
	}
	if alreadyAssigned {
		slog.Info("organization subscription already assigned for order, skipping", "orderID", o.ID, "orgID", orgID, "groupID", groupID)
		return nil
	}
	if planFulfiller, ok := s.orgSubFulfiller.(OrganizationSubscriptionPlanFulfiller); ok && o.PlanID != nil && *o.PlanID > 0 {
		if err := planFulfiller.FulfillOrganizationSubscriptionPlanOrder(ctx, orgID, groupID, *o.PlanID, days, o.ID); err != nil {
			return fmt.Errorf("assign organization subscription plan: %w", err)
		}
	} else if err := s.orgSubFulfiller.FulfillOrganizationSubscriptionOrder(ctx, orgID, groupID, days, o.ID); err != nil {
		return fmt.Errorf("assign organization subscription: %w", err)
	}
	detail, _ := json.Marshal(map[string]any{
		"organizationID": orgID,
		"groupID":        groupID,
		"validityDays":   days,
	})
	if _, err := s.entClient.PaymentAuditLog.Create().
		SetOrderID(strconv.FormatInt(o.ID, 10)).
		SetAction(paymentSubscriptionAssignedAction(groupID)).
		SetDetail(string(detail)).
		SetOperator("system").
		Save(ctx); err != nil {
		if dbent.IsConstraintError(err) {
			claimed, checkErr := hasPaymentSubscriptionAssignmentAudit(ctx, s.entClient, o.ID, groupID)
			if checkErr == nil && claimed {
				return nil
			}
		}
		return fmt.Errorf("record subscription assignment audit: %w", err)
	}
	return nil
}

// ensurePaymentSubscriptionAssigned 为一笔已付款订单发放【一条】覆盖全部分组的
// 个人订阅。
//
// 这些分组共享该订阅的同一份额度池，所以这里绝不按分组循环发放：套餐限额是整
// 体的一份，每组一条订阅会让用户用一份钱拿到分组数倍的额度。
func (s *PaymentService) ensurePaymentSubscriptionAssigned(ctx context.Context, o *dbent.PaymentOrder, groupIDs []int64, days int) error {
	if s.subscriptionSvc == nil {
		return errors.New("subscription service is unavailable")
	}
	if len(groupIDs) == 0 {
		return errors.New("subscription order has no groups to fulfill")
	}
	// 主分组取快照首元素，与套餐的主分组语义一致（展示用代表分组）。
	primaryGroupID := groupIDs[0]

	tx, err := s.entClient.Tx(ctx)
	if err != nil {
		return fmt.Errorf("begin subscription fulfillment tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	txCtx := dbent.NewTxContext(ctx, tx)
	txClient := tx.Client()
	alreadyAssigned, err := hasPaymentSubscriptionAssignmentAudit(txCtx, txClient, o.ID, primaryGroupID)
	if err != nil {
		return fmt.Errorf("check subscription assignment audit: %w", err)
	}

	var assigned *UserSubscription
	recoveredFromNote := false
	if !alreadyAssigned {
		orderNote := paymentSubscriptionOrderNote(o.ID)
		existing, lookupErr := s.subscriptionSvc.userSubRepo.GetByUserIDAndGroupID(txCtx, o.UserID, primaryGroupID)
		switch {
		case lookupErr == nil && existing != nil && hasPaymentSubscriptionOrderNote(existing.Notes, orderNote):
			recoveredFromNote = true
			assigned = existing
		case lookupErr != nil && !errors.Is(lookupErr, ErrSubscriptionNotFound):
			return fmt.Errorf("check existing subscription assignment: %w", lookupErr)
		default:
			sub, _, err := s.subscriptionSvc.assignOrExtendSubscription(txCtx, &AssignSubscriptionInput{
				UserID:       o.UserID,
				GroupID:      primaryGroupID,
				GroupIDs:     groupIDs,
				PlanID:       o.PlanID,
				ValidityDays: days,
				AssignedBy:   0,
				Notes:        orderNote,
			}, true)
			if err != nil {
				return fmt.Errorf("assign subscription: %w", err)
			}
			assigned = sub
		}

		detail, _ := json.Marshal(map[string]any{
			"groupID":           primaryGroupID,
			"groupIDs":          groupIDs,
			"validityDays":      days,
			"recoveredFromNote": recoveredFromNote,
		})
		if _, err := txClient.PaymentAuditLog.Create().
			SetOrderID(strconv.FormatInt(o.ID, 10)).
			SetAction(paymentSubscriptionAssignedAction(primaryGroupID)).
			SetDetail(string(detail)).
			SetOperator("system").
			Save(txCtx); err != nil {
			if dbent.IsConstraintError(err) {
				_ = tx.Rollback()
				claimed, checkErr := hasPaymentSubscriptionAssignmentAudit(ctx, s.entClient, o.ID, primaryGroupID)
				if checkErr == nil && claimed {
					// 另一个执行者已抢到发放，它会自行完成失效；这里只补清本
					// 进程的 L1 索引入口，不必再查库。
					s.subscriptionSvc.invalidateCoveredGroupLookups(o.UserID, groupIDs)
					return nil
				}
			}
			return fmt.Errorf("record subscription assignment audit: %w", err)
		}
	} else {
		slog.Info("subscription already assigned for order, skipping", "orderID", o.ID, "groupIDs", groupIDs)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit subscription fulfillment tx: %w", err)
	}
	// Assignment cache invalidation is deferred while this transaction is open,
	// then performed synchronously against the committed subscription.
	//
	// 必须按订阅失效：它覆盖的每个分组都有一个 L1 查找入口，漏掉任何一个都会让
	// 该分组继续命中旧的（或不存在的）订阅。
	if assigned != nil {
		if err := s.subscriptionSvc.invalidateSubscriptionCaches(assigned); err != nil {
			return fmt.Errorf("invalidate subscription cache after fulfillment: %w", err)
		}
		return nil
	}
	// 跳过分支：本单此前已发放并在当时完成过失效，这里只补清 L1 索引入口。
	s.subscriptionSvc.invalidateCoveredGroupLookups(o.UserID, groupIDs)
	return nil
}

// paymentSubscriptionAssignedAction 返回某个分组的发放审计动作名。
//
// 多分组打包授予需要 per-group 幂等：payment_audit_logs 上有 (order_id, action)
// 唯一索引，沿用单一的 "SUBSCRIPTION_ASSIGNED" 会让一笔订单只能记录一次发放，
// 第二个分组既写不进审计、又会被"已发放"判定挡住而静默跳过。动作名带上分组后，
// 每个分组各占一行，中途失败重试时已完成的分组被正确跳过、未完成的继续发放。
//
// 长度：前缀 22 字符 + int64 最多 19 位 = 41，未超过 action 列的 50 上限。
func paymentSubscriptionAssignedAction(groupID int64) string {
	return "SUBSCRIPTION_ASSIGNED:" + strconv.FormatInt(groupID, 10)
}

// hasPaymentSubscriptionAssignmentAudit 判断某订单的某个分组是否已发放。
//
// 除 per-group 动作外还认以下两种历史标记，避免升级后重复发放：
//   - 裸 "SUBSCRIPTION_ASSIGNED"：本次改动之前的存量订单（必然是单分组）；
//   - "SUBSCRIPTION_SUCCESS"：整单已完成，所有分组都已发放。
func hasPaymentSubscriptionAssignmentAudit(ctx context.Context, client *dbent.Client, orderID, groupID int64) (bool, error) {
	count, err := client.PaymentAuditLog.Query().
		Where(
			paymentauditlog.OrderIDEQ(strconv.FormatInt(orderID, 10)),
			paymentauditlog.ActionIn(
				paymentSubscriptionAssignedAction(groupID),
				"SUBSCRIPTION_ASSIGNED",
				"SUBSCRIPTION_SUCCESS",
			),
		).
		Limit(1).
		Count(ctx)
	return count > 0, err
}

func paymentSubscriptionOrderNote(orderID int64) string {
	return fmt.Sprintf("payment order %d", orderID)
}

func hasPaymentSubscriptionOrderNote(notes string, orderNote string) bool {
	for _, line := range strings.Split(strings.ReplaceAll(notes, "\r\n", "\n"), "\n") {
		if strings.TrimSpace(line) == orderNote {
			return true
		}
	}
	return false
}

func (s *PaymentService) hasAuditLog(ctx context.Context, orderID int64, action string) bool {
	oid := strconv.FormatInt(orderID, 10)
	c, _ := s.entClient.PaymentAuditLog.Query().
		Where(paymentauditlog.OrderIDEQ(oid), paymentauditlog.ActionEQ(action)).
		Limit(1).Count(ctx)
	return c > 0
}

func (s *PaymentService) affiliateRebateInviteeUserID(ctx context.Context, o *dbent.PaymentOrder) (int64, error) {
	if o == nil || o.OrganizationID == nil || *o.OrganizationID <= 0 {
		if o == nil {
			return 0, nil
		}
		return o.UserID, nil
	}
	org, err := s.entClient.Organization.Query().
		Where(organization.IDEQ(*o.OrganizationID)).
		Only(ctx)
	if err != nil {
		// Keep legacy payer-based behavior for stale orders whose organization
		// has been deleted; an affiliate rebate must not make fulfillment fail.
		if dbent.IsNotFound(err) {
			return o.UserID, nil
		}
		return 0, fmt.Errorf("resolve organization owner for affiliate rebate: %w", err)
	}
	if org.OwnerUserID <= 0 {
		return o.UserID, nil
	}
	return org.OwnerUserID, nil
}

func (s *PaymentService) applyAffiliateRebateForOrder(ctx context.Context, o *dbent.PaymentOrder) error {
	baseAmount := affiliateRebateBaseAmount(o)
	if o == nil || baseAmount <= 0 {
		return nil
	}
	if s.affiliateService == nil {
		return nil
	}
	switch o.OrderType {
	case payment.OrderTypeBalance, payment.OrderTypeSubscription:
		// eligible
	default:
		return nil
	}
	inviteeUserID, err := s.affiliateRebateInviteeUserID(ctx, o)
	if err != nil {
		return err
	}

	tx, err := s.entClient.Tx(ctx)
	if err != nil {
		s.writeAuditLog(ctx, o.ID, "AFFILIATE_REBATE_FAILED", "system", map[string]any{
			"error": fmt.Sprintf("begin affiliate rebate tx: %v", err),
		})
		return fmt.Errorf("begin affiliate rebate tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	txCtx := dbent.NewTxContext(ctx, tx)
	claimed, err := s.tryClaimAffiliateRebateAudit(txCtx, tx.Client(), o.ID, baseAmount)
	if err != nil {
		s.writeAuditLog(ctx, o.ID, "AFFILIATE_REBATE_FAILED", "system", map[string]any{
			"error": err.Error(),
		})
		return fmt.Errorf("claim affiliate rebate audit: %w", err)
	}
	if !claimed {
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit affiliate rebate dedup check: %w", err)
		}
		s.recoverAffiliateRebateCostCenterExpense(ctx, o)
		return nil
	}

	sourceOrderID := o.ID
	rebateAmount, inviterID, err := s.affiliateService.AccrueInviteRebateForOrder(txCtx, inviteeUserID, baseAmount, &sourceOrderID)
	if err != nil {
		s.writeAuditLog(ctx, o.ID, "AFFILIATE_REBATE_FAILED", "system", map[string]any{
			"error": err.Error(),
		})
		return fmt.Errorf("accrue affiliate rebate: %w", err)
	}

	if rebateAmount <= 0 {
		if err := s.updateClaimedAffiliateRebateAudit(txCtx, tx.Client(), o.ID, "AFFILIATE_REBATE_SKIPPED", map[string]any{
			"baseAmount": baseAmount,
			"reason":     "no inviter bound or rebate amount <= 0",
		}); err != nil {
			s.writeAuditLog(ctx, o.ID, "AFFILIATE_REBATE_FAILED", "system", map[string]any{
				"error": err.Error(),
			})
			return fmt.Errorf("update affiliate rebate skipped audit: %w", err)
		}
		if err := tx.Commit(); err != nil {
			s.writeAuditLog(ctx, o.ID, "AFFILIATE_REBATE_FAILED", "system", map[string]any{
				"error": fmt.Sprintf("commit affiliate rebate tx: %v", err),
			})
			return fmt.Errorf("commit affiliate rebate tx: %w", err)
		}
		return nil
	}

	if err := s.updateClaimedAffiliateRebateAudit(txCtx, tx.Client(), o.ID, "AFFILIATE_REBATE_APPLIED", map[string]any{
		"baseAmount":   baseAmount,
		"rebateAmount": rebateAmount,
		"inviterID":    inviterID,
	}); err != nil {
		s.writeAuditLog(ctx, o.ID, "AFFILIATE_REBATE_FAILED", "system", map[string]any{
			"error": err.Error(),
		})
		return fmt.Errorf("update affiliate rebate applied audit: %w", err)
	}

	if err := tx.Commit(); err != nil {
		s.writeAuditLog(ctx, o.ID, "AFFILIATE_REBATE_FAILED", "system", map[string]any{
			"error": fmt.Sprintf("commit affiliate rebate tx: %v", err),
		})
		return fmt.Errorf("commit affiliate rebate tx: %w", err)
	}

	s.recordAffiliateRebateCostCenterExpense(ctx, o, inviteeUserID, inviterID, baseAmount, rebateAmount)

	// 返利入账成功后，给邀请人发一条通用信箱通知（被邀请人有新充值）。
	// 用外层 ctx（事务已提交）；fail-open，不影响充值主流程。
	s.affiliateService.publishInviteeRechargeToInviter(ctx, inviterID, inviteeUserID, o.ID, baseAmount, rebateAmount)
	return nil
}

func (s *PaymentService) recordAffiliateRebateCostCenterExpense(ctx context.Context, o *dbent.PaymentOrder, inviteeUserID, inviterID int64, baseAmount, rebateAmount float64) {
	if s.costCenter == nil || o == nil || rebateAmount <= 0 {
		return
	}
	key := fmt.Sprintf("payment-order:%d:affiliate-rebate-expense", o.ID)
	metadata := map[string]any{
		"base_amount":     baseAmount,
		"invitee_user_id": inviteeUserID,
		"order_type":      o.OrderType,
	}
	var userID *int64
	if inviterID > 0 {
		userID = &inviterID
		metadata["inviter_user_id"] = inviterID
	}
	if _, err := s.costCenter.CreateEvent(ctx, &CreateCostCenterEventInput{
		EventType:      CostEventExpense,
		Status:         "settled",
		SourceType:     "affiliate_grant",
		SourceID:       costCenterStringPtr(strconv.FormatInt(o.ID, 10)),
		IdempotencyKey: &key,
		UserID:         userID,
		Category:       "rebate",
		AmountUSD:      rebateAmount,
		OccurredAt:     o.CompletedAt,
		Note:           "affiliate recharge rebate granted",
		Metadata:       metadata,
	}); err != nil {
		slog.Warn("record affiliate rebate cost-center expense", "orderID", o.ID, "error", err)
	}
}

func (s *PaymentService) recoverAffiliateRebateCostCenterExpense(ctx context.Context, o *dbent.PaymentOrder) {
	if s.costCenter == nil || o == nil {
		return
	}
	audit, err := s.entClient.PaymentAuditLog.Query().
		Where(
			paymentauditlog.OrderIDEQ(strconv.FormatInt(o.ID, 10)),
			paymentauditlog.ActionEQ("AFFILIATE_REBATE_APPLIED"),
		).
		Only(ctx)
	if err != nil {
		return
	}
	var detail struct {
		BaseAmount   float64 `json:"baseAmount"`
		RebateAmount float64 `json:"rebateAmount"`
		InviterID    int64   `json:"inviterID"`
	}
	if err := json.Unmarshal([]byte(audit.Detail), &detail); err != nil {
		slog.Warn("decode affiliate rebate audit for cost center", "orderID", o.ID, "error", err)
		return
	}
	inviteeUserID, err := s.affiliateRebateInviteeUserID(ctx, o)
	if err != nil {
		return
	}
	s.recordAffiliateRebateCostCenterExpense(ctx, o, inviteeUserID, detail.InviterID, detail.BaseAmount, detail.RebateAmount)
}

func affiliateRebateBaseAmount(o *dbent.PaymentOrder) float64 {
	if o == nil {
		return 0
	}
	switch o.OrderType {
	case payment.OrderTypeBalance:
		// 返利只按实充部分计算，赠送额度不参与
		return paymentOrderAmountWithoutBonus(o)
	case payment.OrderTypeSubscription:
		return o.Amount
	default:
		return 0
	}
}

func (s *PaymentService) tryClaimAffiliateRebateAudit(ctx context.Context, client *dbent.Client, orderID int64, baseAmount float64) (bool, error) {
	if client == nil {
		return false, errors.New("nil payment client")
	}
	oid := strconv.FormatInt(orderID, 10)
	detail, _ := json.Marshal(map[string]any{
		"baseAmount": baseAmount,
		"status":     "reserved",
	})
	query, args := buildAffiliateRebateAuditClaimQuery(client, oid, string(detail))
	rows, err := client.QueryContext(ctx, query, args...)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return false, err
		}
		return false, nil
	}
	var claimID int64
	if err := rows.Scan(&claimID); err != nil {
		return false, err
	}
	return true, nil
}

func buildAffiliateRebateAuditClaimQuery(client *dbent.Client, orderID, detail string) (string, []any) {
	nowExpr := paymentAuditCurrentTimestampExpr(client)
	if paymentAuditDialect(client) == dialect.Postgres {
		return fmt.Sprintf(`
INSERT INTO payment_audit_logs (order_id, action, detail, operator, created_at)
SELECT $1::text, 'AFFILIATE_REBATE_APPLIED', $2::text, 'system', %s
WHERE NOT EXISTS (
	SELECT 1
	FROM payment_audit_logs
	WHERE order_id = $1::text
	  AND action IN ('AFFILIATE_REBATE_APPLIED', 'AFFILIATE_REBATE_SKIPPED')
)
ON CONFLICT (order_id, action) DO NOTHING
RETURNING id`, nowExpr), []any{orderID, detail}
	}
	return fmt.Sprintf(`
INSERT INTO payment_audit_logs (order_id, action, detail, operator, created_at)
SELECT ?, 'AFFILIATE_REBATE_APPLIED', ?, 'system', %s
WHERE NOT EXISTS (
	SELECT 1
	FROM payment_audit_logs
	WHERE order_id = ?
	  AND action IN ('AFFILIATE_REBATE_APPLIED', 'AFFILIATE_REBATE_SKIPPED')
)
ON CONFLICT (order_id, action) DO NOTHING
RETURNING id`, nowExpr), []any{orderID, detail, orderID}
}

func paymentAuditCurrentTimestampExpr(client *dbent.Client) string {
	if paymentAuditDialect(client) == dialect.Postgres {
		return "NOW()"
	}
	return "CURRENT_TIMESTAMP"
}

func paymentAuditDialect(client *dbent.Client) string {
	if client == nil || client.Driver() == nil {
		return ""
	}
	return client.Driver().Dialect()
}

func (s *PaymentService) updateClaimedAffiliateRebateAudit(ctx context.Context, client *dbent.Client, orderID int64, action string, detail map[string]any) error {
	if client == nil {
		return errors.New("nil payment client")
	}
	oid := strconv.FormatInt(orderID, 10)
	detailJSON, _ := json.Marshal(detail)
	updated, err := client.PaymentAuditLog.Update().
		Where(
			paymentauditlog.OrderIDEQ(oid),
			paymentauditlog.ActionEQ("AFFILIATE_REBATE_APPLIED"),
		).
		SetAction(action).
		SetDetail(string(detailJSON)).
		SetOperator("system").
		Save(ctx)
	if err != nil {
		return err
	}
	if updated == 0 {
		return errors.New("affiliate rebate claim log not found")
	}
	return nil
}

func (s *PaymentService) markFailed(ctx context.Context, oid int64, lease *paymentFulfillmentLease, cause error) {
	if lease == nil {
		slog.Error("mark FAILED without fulfillment lease", "orderID", oid)
		return
	}
	now := time.Now()
	r := psErrMsg(cause)
	// The lease version prevents a stale worker from overwriting a newer owner.
	c, e := s.entClient.PaymentOrder.Update().
		Where(
			paymentorder.IDEQ(oid),
			paymentorder.StatusEQ(OrderStatusRecharging),
			paymentorder.UpdatedAtEQ(lease.version),
		).
		SetStatus(OrderStatusFailed).SetFailedAt(now).SetFailedReason(r).Save(ctx)
	if e != nil {
		slog.Error("mark FAILED", "orderID", oid, "error", e)
	}
	if c > 0 {
		s.writeAuditLog(ctx, oid, "FULFILLMENT_FAILED", "system", map[string]any{"reason": r})
	}
}

func (s *PaymentService) RetryFulfillment(ctx context.Context, oid int64) error {
	o, err := s.entClient.PaymentOrder.Get(ctx, oid)
	if err != nil {
		return infraerrors.NotFound("NOT_FOUND", "order not found")
	}
	if o.PaidAt == nil {
		return infraerrors.BadRequest("INVALID_STATUS", "order is not paid")
	}
	if psIsRefundStatus(o.Status) {
		return infraerrors.BadRequest("INVALID_STATUS", "refund-related order cannot retry")
	}
	if o.Status == OrderStatusCompleted {
		return infraerrors.BadRequest("INVALID_STATUS", "order already completed")
	}
	if o.Status != OrderStatusFailed && o.Status != OrderStatusPaid && o.Status != OrderStatusRecharging {
		return infraerrors.BadRequest("INVALID_STATUS", "only paid, failed, and recoverable recharging orders can retry")
	}
	if !isSupportedPaymentOrderType(o.OrderType) {
		return infraerrors.BadRequest("INVALID_ORDER_TYPE", "unsupported order type")
	}
	s.writeAuditLog(ctx, oid, "RECHARGE_RETRY", "admin", map[string]any{"detail": "admin manual retry"})
	return s.executeFulfillment(ctx, oid)
}
