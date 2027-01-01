//go:build unit

package service

import (
	"sync"
	"testing"
)

func concurrentMappingReaderAccount() *Account {
	return &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{
		"model_mapping":              map[string]any{"public": "physical"},
		credKeyHeaderOverrideEnabled: true,
		credKeyHeaderOverrides:       map[string]any{"X-Lab": "test"},
	}}
}

func TestConcurrentAccountMappingReaders(t *testing.T) {
	for _, mode := range []string{"cold", "prepared", "replaced"} {
		t.Run(mode, func(t *testing.T) {
			account := concurrentMappingReaderAccount()
			if mode != "cold" {
				account.PrepareSharedSnapshot()
			}
			if mode == "replaced" {
				account.Credentials = concurrentMappingReaderAccount().Credentials
			}
			start := make(chan struct{})
			var wg sync.WaitGroup
			for range 16 {
				wg.Go(func() {
					<-start
					for range 64 {
						if got, ok := account.ResolveMappedModel("public"); !ok || got != "physical" {
							t.Errorf("bad model mapping: %q", got)
							return
						}
						if account.GetHeaderOverrides()["x-lab"] != "test" {
							t.Error("lost header mapping")
							return
						}
					}
				})
			}
			close(start)
			wg.Wait()
		})
	}
}

func TestConcurrentFalMappingReaders(t *testing.T) {
	account := &Account{Platform: PlatformFal, Credentials: map[string]any{
		"model_mapping": map[string]any{"Alias": "fal-ai/flux/edit"},
	}}
	check := func(account *Account, model, api string) {
		t.Helper()
		var wg sync.WaitGroup
		for range 16 {
			wg.Go(func() {
				capabilities := account.FalSupportedModelAPIs()
				for _, key := range []string{"alias", model} {
					if _, ok := capabilities[key][api]; !ok || len(capabilities[key]) != 1 {
						t.Errorf("unexpected APIs for %q: %v", key, capabilities)
					}
				}
			})
		}
		wg.Wait()
	}
	check(account, "flux", "edit")
	account.PrepareSharedSnapshot()
	clone := *account
	check(&clone, "flux", "edit")
	clone.Credentials = map[string]any{"model_mapping": map[string]any{"Alias": "fal-ai/other"}}
	check(&clone, "other", "")
	clone.Credentials["model_mapping"].(map[string]any)["Alias"] = "fal-ai/other/edit"
	check(&clone, "other", "edit")
	check(account, "flux", "edit")
}
