//go:build unit

package service

import (
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/domain"
	"github.com/stretchr/testify/require"
)

// 8K is a flat billing tier outside the 1K/2K/4K resolution matrix. A non-nil
// group config without any price fields (the shape produced by
// imagePriceConfigFromAPIKey for an unpriced group) must still bill 8K at the
// default 8K price instead of failing dimension parsing and settling at zero.
func TestCalculateImageCost_8KWithEmptyGroupConfig_UsesDefault8KPrice(t *testing.T) {
	svc := &BillingService{}

	for _, size := range []string{"8K", "8k", "8192x8192", "7680x4320", "10880x6120"} {
		t.Run(size, func(t *testing.T) {
			cost := svc.CalculateImageCost("gemini-nano-banana-3", size, 1, &ImagePriceConfig{}, 1.0)
			require.InDelta(t, 0.3402, cost.TotalCost, 1e-6)
			require.InDelta(t, 0.3402, cost.ActualCost, 1e-6)
			require.Equal(t, string(BillingModeImage), cost.BillingMode)
		})
	}

	// Generic model keeps its existing 4x base 8K default.
	cost := svc.CalculateImageCost("gemini-3-pro-image", "8K", 1, &ImagePriceConfig{}, 1.0)
	require.InDelta(t, 0.536, cost.TotalCost, 1e-6)
}

func TestCalculateImageCost_8KWithEmptyGroupConfig_AppliesCountAndMultiplier(t *testing.T) {
	svc := &BillingService{}

	cost := svc.CalculateImageCost("gemini-nano-banana-3", "8K", 2, &ImagePriceConfig{}, 1.5)
	require.InDelta(t, 0.6804, cost.TotalCost, 1e-6)
	require.InDelta(t, 1.0206, cost.ActualCost, 1e-6)
}

func TestCalculateImageCost_8KGroupPriceOverridesDefaultWithEmptyOtherFields(t *testing.T) {
	svc := &BillingService{}
	price8K := 0.42

	cost := svc.CalculateImageCostWithQuality("gemini-nano-banana-3", "8K", "high", 2, &ImagePriceConfig{Price8K: &price8K}, 1.0)
	require.InDelta(t, 0.84, cost.TotalCost, 1e-9)
	require.InDelta(t, 0.84, cost.ActualCost, 1e-9)

	// Same path as gateway/OpenAI callers: config built from the API key group.
	cfg := imagePriceConfigFromAPIKey(&APIKey{Group: &Group{ImagePrice8K: &price8K}})
	require.NotNil(t, cfg)
	cost = svc.CalculateImageCost("gemini-nano-banana-3", "8K", 1, cfg, 1.0)
	require.InDelta(t, price8K, cost.TotalCost, 1e-9)
}

func TestCalculateImageCost_8KWithPricingMatrix_FallsBackToFlat8KPrice(t *testing.T) {
	svc := &BillingService{}
	matrix := makeMatrix()
	price8K := 0.42

	t.Run("explicit 8K dimensions use group Price8K", func(t *testing.T) {
		cfg := &ImagePriceConfig{
			PricingMatrix: matrix,
			RawWidth:      7680,
			RawHeight:     4320,
			Quality:       "high",
			Price8K:       &price8K,
		}
		cost := svc.CalculateImageCost("gemini-nano-banana-3", "7680x4320", 1, cfg, 1.0)
		require.InDelta(t, price8K, cost.TotalCost, 1e-9)
	})

	t.Run("explicit 8K dimensions without Price8K use default 8K price", func(t *testing.T) {
		for _, size := range []string{"7680x4320", "8192x8192"} {
			cfg := &ImagePriceConfig{
				PricingMatrix: matrix,
				RawWidth:      8192,
				RawHeight:     8192,
				Quality:       "high",
			}
			cost := svc.CalculateImageCost("gemini-nano-banana-3", size, 1, cfg, 1.0)
			require.InDelta(t, 0.3402, cost.TotalCost, 1e-6, size)
		}
	})

	t.Run("named 8K never hits a lower matrix row via stale raw pixels", func(t *testing.T) {
		cfg := &ImagePriceConfig{
			PricingMatrix: matrix,
			RawWidth:      1024,
			RawHeight:     1024,
			Quality:       "high",
		}
		cost := svc.CalculateImageCostWithQuality("gemini-nano-banana-3", "8K", "high", 1, cfg, 1.0)
		// Matrix 1K/high is 0.211; the 8K default is 0.3402.
		require.InDelta(t, 0.3402, cost.TotalCost, 1e-6)
		// Caller-owned config must not be mutated.
		require.Equal(t, 1024, cfg.RawWidth)
		require.Equal(t, 1024, cfg.RawHeight)
	})

	t.Run("4K matrix hit is unchanged when Price8K is also configured", func(t *testing.T) {
		cfg := &ImagePriceConfig{
			PricingMatrix: matrix,
			RawWidth:      3840,
			RawHeight:     2160,
			Quality:       "high",
			Price8K:       &price8K,
		}
		cost := svc.CalculateImageCost("gpt-image-2", "4K", 1, cfg, 1.0)
		require.InDelta(t, 0.401, cost.TotalCost, 1e-9)
	})
}

func TestLookupImagePricingMatrix_8KPixelsSkipMatrix(t *testing.T) {
	cfg := &ImagePriceConfig{
		PricingMatrix: makeMatrix(),
		RawWidth:      7680,
		RawHeight:     4320,
		Quality:       "high",
	}
	price, ok, err := lookupImagePricingMatrix(cfg)
	require.NoError(t, err)
	require.False(t, ok)
	require.Zero(t, price)

	// Non-8K dimensions with an invalid shape keep the existing strict error.
	_, _, err = lookupImagePricingMatrix(&ImagePriceConfig{
		PricingMatrix: makeMatrix(),
		RawWidth:      1000,
		RawHeight:     3001,
		Quality:       "high",
	})
	require.Error(t, err)
}

func TestCalculateImageCost_8KSeedreamStillRequiresExplicitPricing(t *testing.T) {
	svc := &BillingService{}

	_, err := svc.CalculateImageCostValidated(domain.SeedreamLayerModel, "8K", 1, &ImagePriceConfig{}, 1.0)
	require.Error(t, err)
	require.Contains(t, err.Error(), "image pricing is not configured")
}
