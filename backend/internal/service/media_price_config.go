package service

func imageBillingSizeOrTier(raw string) string {
	// Preserve explicit channel tier labels, including 8K and label-only HD, so
	// they reach label-based pricing instead of being normalized to 2K first.
	if label := imageIntervalTierLabel(raw); label != "" {
		return label
	}
	if _, err := ParseImageRequestDimensions(raw); err == nil {
		return raw
	}
	return NormalizeImageBillingTierOrDefault(raw)
}

// imageCountBillingEnabled 表示该分组强制按实际出图张数计费，即使渠道是 token 计费。
func imageCountBillingEnabled(apiKey *APIKey) bool {
	return apiKey != nil && apiKey.Group != nil && apiKey.Group.ImageCountBilling
}

// imageCountBillingApplies 判断分组按张计费开关是否作用于本次请求。
// 开关只影响专用图片端点；混合的 Responses/Chat/WS 请求即使带图片工具，
// 也必须保留 token 计费，避免整条请求被按图片单价结算而丢失文本 token 费用。
func imageCountBillingApplies(apiKey *APIKey, imageEndpoint bool) bool {
	return imageEndpoint && imageCountBillingEnabled(apiKey)
}

func imagePriceConfigFromAPIKey(apiKey *APIKey) *ImagePriceConfig {
	if apiKey == nil || apiKey.Group == nil {
		return nil
	}
	return &ImagePriceConfig{
		Price1K:       apiKey.Group.ImagePrice1K,
		Price2K:       apiKey.Group.ImagePrice2K,
		Price4K:       apiKey.Group.ImagePrice4K,
		Price8K:       apiKey.Group.ImagePrice8K,
		Resolution1K:  apiKey.Group.ImageResolution1K,
		Resolution2K:  apiKey.Group.ImageResolution2K,
		Resolution4K:  apiKey.Group.ImageResolution4K,
		PricingMatrix: apiKey.Group.ImagePricingMatrix,
	}
}

func apiKeyHasConfiguredImagePrice(apiKey *APIKey, imageSize string) bool {
	if apiKey == nil || apiKey.Group == nil {
		return false
	}
	// HD is a label-only tier with no legacy group flat price. Group.GetImagePrice
	// falls back to 2K for unknown sizes; treating that as an HD group price would
	// bill HD at 2K and shadow an explicit channel HD tier.
	if label := imageIntervalTierLabel(imageSize); label != "" {
		if label == imageIntervalTierHD {
			return false
		}
		return apiKey.Group.GetImagePrice(label) != nil
	}
	// Explicit 8K dimensions map to the flat 8K group price, not the legacy
	// unknown-size 2K fallback (which would also shadow a channel 8K tier).
	if tier, ok := ClassifyImageBillingTier(imageSize); ok && tier == ImageBillingSize8K {
		return apiKey.Group.GetImagePrice(tier) != nil
	}
	return apiKey.Group.GetImagePrice(imageSize) != nil
}

func videoPriceConfigFromAPIKey(apiKey *APIKey) *VideoPriceConfig {
	if apiKey == nil || apiKey.Group == nil {
		return nil
	}
	return &VideoPriceConfig{
		Price480P:   apiKey.Group.VideoPrice480P,
		Price720P:   apiKey.Group.VideoPrice720P,
		Price1080P:  apiKey.Group.VideoPrice1080P,
		ModelPrices: apiKey.Group.VideoModelPrices,
	}
}

func apiKeyHasConfiguredVideoPrice(apiKey *APIKey, model, resolution string) bool {
	return apiKey != nil && apiKey.Group != nil && apiKey.Group.GetVideoPriceForModel(model, resolution) != nil
}

func webSearchPricePerCallFromAPIKey(apiKey *APIKey) *float64 {
	if apiKey == nil || apiKey.Group == nil {
		return nil
	}
	return apiKey.Group.WebSearchPricePerCall
}

func groupSearchPricePer1kFromAPIKey(apiKey *APIKey) *float64 {
	if apiKey == nil || apiKey.Group == nil {
		return nil
	}
	return apiKey.Group.GetSearchPricePer1k()
}

func groupAudioPriceConfigFromAPIKey(apiKey *APIKey) *audioPriceConfig {
	if apiKey == nil || apiKey.Group == nil {
		return nil
	}
	g := apiKey.Group
	return &audioPriceConfig{
		RealtimePerMin: g.AudioRealtimePricePerMin,
		TTSPerMChars:   g.AudioTTSPricePerMillionChars,
		STTPerHour:     g.AudioSTTPricePerHour,
	}
}
