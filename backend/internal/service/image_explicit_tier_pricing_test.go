//go:build unit

package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func explicitTierIntervals() []PricingInterval {
	return []PricingInterval{
		{TierLabel: "1K", Resolution: "1024x1024", Quality: "low", PerRequestPrice: testPtrFloat64(0.01)},
		{TierLabel: "2K", Resolution: "2048x2048", Quality: "low", PerRequestPrice: testPtrFloat64(0.02)},
		{TierLabel: "4K", Resolution: "4096x4096", Quality: "low", PerRequestPrice: testPtrFloat64(0.04)},
		{TierLabel: "8K", Resolution: "8192x8192", Quality: "low", PerRequestPrice: testPtrFloat64(0.08)},
		{TierLabel: "HD", Resolution: "", Quality: "low", PerRequestPrice: testPtrFloat64(0.12)},
		{TierLabel: "HD", Resolution: "", Quality: "high", PerRequestPrice: testPtrFloat64(0.24)},
	}
}

func TestValidateIntervals_ImageExplicitStandardTiersIncluding8KAndHD(t *testing.T) {
	// Mirrors the upstream admin template rows: 1K/2K/4K/8K plus label-only HD
	// with a blank resolution and a priced per-request/per-image amount.
	require.NoError(t, ValidateIntervals(explicitTierIntervals(), BillingModeImage))

	// 8K may rely on its explicit-tier default (8192x8192) and HD metadata is ignored.
	intervals := []PricingInterval{
		{TierLabel: "8K", Quality: "low", PerRequestPrice: testPtrFloat64(0.08)},
		{TierLabel: "hd", Resolution: "1280x720", Quality: "high", PerRequestPrice: testPtrFloat64(0.24)},
	}
	require.NoError(t, ValidateIntervals(intervals, BillingModeImage))

	// Per-request mode accepts the same explicit labels without image validation.
	require.NoError(t, ValidateIntervals([]PricingInterval{
		{TierLabel: "8K", PerRequestPrice: testPtrFloat64(0.08)},
		{TierLabel: "HD", PerRequestPrice: testPtrFloat64(0.12)},
	}, BillingModePerRequest))
}

func TestValidateIntervals_ImageExplicit8KValidation(t *testing.T) {
	t.Run("8K bounds must stay above 4K", func(t *testing.T) {
		err := ValidateIntervals([]PricingInterval{
			{TierLabel: "1K", Resolution: "1024x1024", PerRequestPrice: testPtrFloat64(0.01)},
			{TierLabel: "2K", Resolution: "2048x2048", PerRequestPrice: testPtrFloat64(0.02)},
			{TierLabel: "4K", Resolution: "4096x4096", PerRequestPrice: testPtrFloat64(0.04)},
			{TierLabel: "8K", Resolution: "4096x4096", PerRequestPrice: testPtrFloat64(0.08)},
		}, BillingModeImage)
		require.Error(t, err)
		require.Contains(t, err.Error(), "total pixels must increase")
	})
	t.Run("duplicate 8K quality cell", func(t *testing.T) {
		err := ValidateIntervals([]PricingInterval{
			{TierLabel: "8K", Resolution: "8192x8192", Quality: "low", PerRequestPrice: testPtrFloat64(0.08)},
			{TierLabel: "8k", Resolution: "8192x8192", Quality: "LOW", PerRequestPrice: testPtrFloat64(0.09)},
		}, BillingModeImage)
		require.Error(t, err)
		require.Contains(t, err.Error(), "duplicate image pricing tier 8K")
	})
	t.Run("inconsistent 8K resolutions", func(t *testing.T) {
		err := ValidateIntervals([]PricingInterval{
			{TierLabel: "8K", Resolution: "8192x8192", Quality: "low", PerRequestPrice: testPtrFloat64(0.08)},
			{TierLabel: "8K", Resolution: "7680x4320", Quality: "high", PerRequestPrice: testPtrFloat64(0.09)},
		}, BillingModeImage)
		require.Error(t, err)
		require.Contains(t, err.Error(), "must use one consistent resolution")
	})
	t.Run("unknown labels still rejected", func(t *testing.T) {
		err := ValidateIntervals([]PricingInterval{
			{TierLabel: "16K", PerRequestPrice: testPtrFloat64(0.5)},
		}, BillingModeImage)
		require.Error(t, err)
		require.Contains(t, err.Error(), "1K, 2K, 4K, 8K, or HD")
	})
	t.Run("pixel and HD labels cannot mix", func(t *testing.T) {
		maxPixels := int64(1_000_000)
		err := ValidateIntervals([]PricingInterval{
			{TierLabel: "P1", MaxPixels: &maxPixels, PerRequestPrice: testPtrFloat64(0.04)},
			{TierLabel: "HD", PerRequestPrice: testPtrFloat64(0.12)},
		}, BillingModeImage)
		require.Error(t, err)
		require.Contains(t, err.Error(), "cannot be mixed")
	})
	t.Run("group matrix helper stays limited to 1K-4K", func(t *testing.T) {
		_, err := normalizeImagePricingTiers([]ImagePricingTier{
			{Label: "1K", Resolution: "1024x1024"},
			{Label: "2K", Resolution: "2048x2048"},
			{Label: "4K", Resolution: "4096x4096"},
			{Label: "8K", Resolution: "8192x8192"},
		})
		require.Error(t, err)
		require.Contains(t, err.Error(), "1K, 2K, or 4K")
	})
}

func TestModelPricingResolverGetImageTierPriceExplicit8K(t *testing.T) {
	price1K, price2K, price4K, price8K := 0.01, 0.02, 0.04, 0.08
	resolved := &ResolvedPricing{Mode: BillingModeImage, RequestTiers: []PricingInterval{
		{TierLabel: "1K", Resolution: "1024x1024", PerRequestPrice: &price1K},
		{TierLabel: "2K", Resolution: "2048x2048", PerRequestPrice: &price2K},
		{TierLabel: "4K", Resolution: "4096x4096", PerRequestPrice: &price4K},
		// Blank 8K resolution uses the explicit-tier default 8192x8192.
		{TierLabel: "8K", Resolution: "", Quality: "low", PerRequestPrice: &price8K},
	}}
	resolver := &ModelPricingResolver{}
	for _, dims := range []ImageDimensions{{Width: 7680, Height: 4320}, {Width: 8192, Height: 8192}, {Width: 8192, Height: 6144}} {
		price, label, err := resolver.GetImageTierPrice(resolved, dims, "low")
		require.NoError(t, err, "dims=%s", dims.String())
		require.Equal(t, "8K", label)
		require.InDelta(t, price8K, price, 1e-12)
	}
	price, label, err := resolver.GetImageTierPrice(resolved, ImageDimensions{Width: 4096, Height: 4096}, "low")
	require.NoError(t, err)
	require.Equal(t, "4K", label)
	require.InDelta(t, price4K, price, 1e-12)

	// Without an explicit 8K interval the numeric ladder still stops at 4K.
	without8K := &ResolvedPricing{Mode: BillingModeImage, RequestTiers: resolved.RequestTiers[:3]}
	_, _, err = resolver.GetImageTierPrice(without8K, ImageDimensions{Width: 7680, Height: 4320}, "low")
	require.Error(t, err)

	// HD never participates in dimension matching, even if metadata was stored.
	withHD := &ResolvedPricing{Mode: BillingModeImage, RequestTiers: append(append([]PricingInterval{}, resolved.RequestTiers...),
		PricingInterval{TierLabel: "HD", Resolution: "1280x720", Quality: "low", PerRequestPrice: testPtrFloat64(0.12)})}
	_, hdLabel, err := resolver.GetImageTierPrice(withHD, ImageDimensions{Width: 1280, Height: 720}, "low")
	require.NoError(t, err)
	require.NotEqual(t, "HD", hdLabel)
	require.InDelta(t, 0.12, resolver.GetRequestTierPriceWithQuality(withHD, "HD", "low"), 1e-12)
	require.InDelta(t, 0.12, resolver.GetRequestTierPriceWithQuality(withHD, "hd", "LOW"), 1e-12)
	require.InDelta(t, price8K, resolver.GetRequestTierPriceWithQuality(withHD, "8K", "low"), 1e-12)
}

func TestCalculateCostUnified_ImageExplicit8KAndHDUseConfiguredTierPrice(t *testing.T) {
	bs := newTestBillingService()
	resolver := NewModelPricingResolver(nil, bs)
	resolved := &ResolvedPricing{
		Mode: BillingModeImage, Source: PricingSourceChannel,
		RequestTiers: explicitTierIntervals(), DefaultPerRequestPrice: 0.99,
	}
	require.False(t, imagePricingUsesPixels(resolved.RequestTiers), "HD/8K label tiers must not be treated as pixel tiers")

	cases := []struct {
		name, size, quality string
		want                float64
	}{
		{"HD low exact", "HD", "low", 0.12},
		{"HD high exact case-insensitive", "hd", "HIGH", 0.24},
		{"8K low exact", "8K", "low", 0.08},
		{"8K dims explicit", "7680x4320", "low", 0.08},
		{"2K low unchanged", "2K", "low", 0.02},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cost, err := bs.CalculateCostUnified(CostInput{Ctx: context.Background(), Model: "gpt-image-2", RequestCount: 2, SizeTier: tc.size, Quality: tc.quality, RateMultiplier: 1.0, Resolver: resolver, Resolved: resolved})
			require.NoError(t, err)
			require.InDelta(t, 2*tc.want, cost.TotalCost, 1e-12)
			require.InDelta(t, 2*tc.want, cost.ActualCost, 1e-12)
			require.Equal(t, string(BillingModeImage), cost.BillingMode)
		})
	}

	// Explicit dimensions above 4K must not silently fall back to a default price.
	without8K := &ResolvedPricing{Mode: BillingModeImage, RequestTiers: explicitTierIntervals()[:3], DefaultPerRequestPrice: 0.99}
	_, err := bs.CalculateCostUnified(CostInput{Ctx: context.Background(), Model: "gpt-image-2", RequestCount: 1, SizeTier: "7680x4320", Quality: "low", RateMultiplier: 1.0, Resolver: resolver, Resolved: without8K})
	require.Error(t, err)

	require.False(t, imagePricingUsesPixels([]PricingInterval{{TierLabel: "HD", Quality: "low", PerRequestPrice: testPtrFloat64(0.12)}}))
	require.False(t, imagePricingUsesPixels([]PricingInterval{{TierLabel: "8K", PerRequestPrice: testPtrFloat64(0.08)}}))
}

func TestImageBillingSizeOrTierPreservesExplicitLabels(t *testing.T) {
	require.Equal(t, "HD", imageBillingSizeOrTier("HD"))
	require.Equal(t, "HD", imageBillingSizeOrTier(" hd "))
	require.Equal(t, "8K", imageBillingSizeOrTier("8k"))
	require.Equal(t, "8K", imageBillingSizeOrTier("8K"))
	require.Equal(t, "7680x4320", imageBillingSizeOrTier("7680x4320"))
	require.Equal(t, "2K", imageBillingSizeOrTier("3K"))
}

func TestGatewayCalculateImageCost_ExplicitChannelHDAnd8KNotShadowedByGroup2K(t *testing.T) {
	for _, tc := range []struct {
		size string
		want float64
	}{
		{"HD", 0.12},
		{"8K", 0.08},
		{"8192x8192", 0.08},
	} {
		t.Run(tc.size, func(t *testing.T) {
			groupID := int64(801)
			model := "explicit-tier-image-model"
			resolver := newOpenAIImageChannelPricingResolverForTest(t, groupID, model, 0.99)
			cache := resolver.channelService.cache.Load().(*channelCache)
			pricing := cache.pricingByGroupModel[channelModelKey{groupID: groupID, model: model}]
			pricing.Intervals = []PricingInterval{
				{TierLabel: "1K", Resolution: "1024x1024", PerRequestPrice: testPtrFloat64(0.01)},
				{TierLabel: "2K", Resolution: "2048x2048", PerRequestPrice: testPtrFloat64(0.02)},
				{TierLabel: "4K", Resolution: "4096x4096", PerRequestPrice: testPtrFloat64(0.04)},
				{TierLabel: "8K", Resolution: "8192x8192", PerRequestPrice: testPtrFloat64(0.08)},
				{TierLabel: "HD", PerRequestPrice: testPtrFloat64(0.12)},
			}
			group := &Group{ID: groupID, Platform: PlatformOpenAI, Hydrated: true, ImagePrice2K: testPtrFloat64(0.55)}
			apiKey := &APIKey{GroupID: &groupID, Group: group}
			svc := &GatewayService{billingService: resolver.billingService, resolver: resolver}
			cost := svc.calculateImageCost(context.Background(), &ForwardResult{ImageCount: 2, ImageSize: tc.size}, apiKey, model, 1.0)
			require.NotNil(t, cost)
			require.InDelta(t, 2*tc.want, cost.TotalCost, 1e-12, "explicit channel tier must win over legacy group 2K fallback")
			require.InDelta(t, 2*tc.want, cost.ActualCost, 1e-12)
		})
	}
	// HD has no legacy group flat price; the unknown-size 2K fallback must not look configured.
	require.False(t, apiKeyHasConfiguredImagePrice(&APIKey{Group: &Group{ImagePrice2K: testPtrFloat64(0.55)}}, "HD"))
	require.True(t, apiKeyHasConfiguredImagePrice(&APIKey{Group: &Group{ImagePrice2K: testPtrFloat64(0.55)}}, "2K"))
}
