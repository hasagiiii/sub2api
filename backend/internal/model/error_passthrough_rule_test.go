package model

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAllPlatformsIncludesEveryConcretePlatform(t *testing.T) {
	require.ElementsMatch(t, []string{
		"anthropic",
		"openai",
		"gemini",
		"antigravity",
		"grok",
		"kimi",
		"zhipu",
		"deepseek",
		"kiro",
		"fal",
		"leonardo",
		"atlascloud",
		"apiz",
		"higgsfield",
		"bytedance",
		"minimax",
		"opencode_go",
		"typesafe",
		"command_code",
		"cline",
		"ollama_cloud",
	}, AllPlatforms())
}
