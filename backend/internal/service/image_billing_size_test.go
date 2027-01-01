package service

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestClassifyImageBillingTier(t *testing.T) {
	tests := []struct {
		name     string
		size     string
		wantTier string
		wantOK   bool
	}{
		{name: "long edge 1k square boundary", size: "2048x2048", wantTier: "1K", wantOK: true},
		{name: "long edge 1k landscape boundary", size: "2048x1152", wantTier: "1K", wantOK: true},
		{name: "explicit 4k landscape", size: "3840x2160", wantTier: "4K", wantOK: true},
		{name: "explicit 4k portrait", size: "2160x3840", wantTier: "4K", wantOK: true},
		{name: "long edge 1k landscape", size: "1024X768", wantTier: "1K", wantOK: true},
		{name: "long edge 1k wide custom", size: "1280x768", wantTier: "1K", wantOK: true},
		{name: "long edge 1k portrait", size: "1024x1536", wantTier: "1K", wantOK: true},
		{name: "long edge 2k boundary", size: "2560x1440", wantTier: "2K", wantOK: true},
		{name: "long edge 2k tall boundary", size: "1440x2560", wantTier: "2K", wantOK: true},
		{name: "long edge 2k below 4k boundary", size: "3839x2160", wantTier: "2K", wantOK: true},
		{name: "long edge 4k boundary", size: "3840x1024", wantTier: "4K", wantOK: true},
		{name: "explicit 8k landscape", size: "7680x4320", wantTier: "8K", wantOK: true},
		{name: "explicit 8k square", size: "8192x8192", wantTier: "8K", wantOK: true},
		{name: "long edge 8k", size: "10880x6120", wantTier: "8K", wantOK: true},
		{name: "tier string 8k", size: "8k", wantTier: "8K", wantOK: true},
		{name: "tier string 1k", size: "1k", wantTier: "1K", wantOK: true},
		{name: "Gemini 512 tier", size: "512", wantTier: "1K", wantOK: true},
		{name: "Gemini 0.5k alias", size: "0.5K", wantTier: "1K", wantOK: true},
		{name: "empty", size: "", wantOK: false},
		{name: "auto", size: "auto", wantOK: false},
		{name: "invalid", size: "not-a-size", wantOK: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotTier, gotOK := ClassifyImageBillingTier(tt.size)
			require.Equal(t, tt.wantOK, gotOK)
			require.Equal(t, tt.wantTier, gotTier)
		})
	}
}

func TestChannelImagePricingOptional8KTier(t *testing.T) {
	price := 0.34
	resolved := &ResolvedPricing{RequestTiers: []PricingInterval{{TierLabel: "8K", PerRequestPrice: &price}}}
	dimensions := ImageDimensions{Width: 7680, Height: 4320}
	resolver := &ModelPricingResolver{}
	require.NoError(t, validateImagePricingIntervals(resolved.RequestTiers))
	got, tier, err := resolver.GetImageTierPrice(resolved, dimensions, "")
	require.NoError(t, err)
	require.Equal(t, "8K", tier)
	require.Equal(t, price, got)
	resolved.RequestTiers[0].Resolution = "2048x2048"
	require.Error(t, validateImagePricingIntervals(resolved.RequestTiers))
	resolved.RequestTiers = nil
	_, _, err = resolver.GetImageTierPrice(resolved, dimensions, "")
	require.Error(t, err)
}

func TestResolveImageBillingSize(t *testing.T) {
	tests := []struct {
		name          string
		inputSize     string
		outputSizes   []string
		wantBilling   string
		wantOutput    string
		wantSource    string
		wantBreakdown map[string]int
	}{
		{
			name:          "output wins over input",
			inputSize:     "1024x1024",
			outputSizes:   []string{"3840x2160"},
			wantBilling:   "4K",
			wantOutput:    "3840x2160",
			wantSource:    ImageSizeSourceOutput,
			wantBreakdown: map[string]int{"4K": 1},
		},
		{
			name:        "input fallback",
			inputSize:   "1024x1024",
			wantBilling: "1K",
			wantSource:  ImageSizeSourceInput,
		},
		{
			name:        "auto defaults",
			inputSize:   "auto",
			wantBilling: "2K",
			wantSource:  ImageSizeSourceDefault,
		},
		{
			name:        "empty defaults",
			inputSize:   "",
			wantBilling: "2K",
			wantSource:  ImageSizeSourceDefault,
		},
		{
			name:        "invalid defaults",
			inputSize:   "largest",
			wantBilling: "2K",
			wantSource:  ImageSizeSourceDefault,
		},
		{
			name:          "mixed output chooses highest tier",
			inputSize:     "1024x1024",
			outputSizes:   []string{"1024x1024", "3840x2160", "1280x720"},
			wantBilling:   "4K",
			wantOutput:    "1024x1024",
			wantSource:    ImageSizeSourceOutput,
			wantBreakdown: map[string]int{"1K": 2, "4K": 1},
		},
		{
			name:        "unparseable output falls back to parseable input",
			inputSize:   "2048x1152",
			outputSizes: []string{"auto"},
			wantBilling: "1K",
			wantOutput:  "auto",
			wantSource:  ImageSizeSourceInput,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ResolveImageBillingSize(tt.inputSize, tt.outputSizes)
			require.Equal(t, tt.wantBilling, got.BillingSize)
			require.Equal(t, tt.inputSize, got.InputSize)
			require.Equal(t, tt.wantOutput, got.OutputSize)
			require.Equal(t, tt.wantSource, got.Source)
			require.Equal(t, tt.wantBreakdown, got.Breakdown)
		})
	}
}
