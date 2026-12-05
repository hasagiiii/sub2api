package service

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func TestOpenAIWSConnectionIdentityRejectsChangedRoute(t *testing.T) {
	for name, change := range map[string]func(*Account){
		"parent":           func(a *Account) { id := int64(22); a.ParentAccountID = &id },
		"base URL":         func(a *Account) { a.Credentials["base_url"] = "https://other.example" },
		"ChatGPT identity": func(a *Account) { a.Credentials["chatgpt_account_id"] = "other" },
	} {
		t.Run(name, func(t *testing.T) {
			account := &Account{ID: 7, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "original"}}
			identity := newOpenAIWSConnectionIdentity(account)
			require.NoError(t, identity.check(account))
			change(account)
			require.Error(t, identity.check(account))
		})
	}
}

func TestOpenAIWSConnectionIdentityAgeAndTokenRefresh(t *testing.T) {
	account := &Account{ID: 7, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"access_token": "old"}}
	identity := newOpenAIWSConnectionIdentity(account)
	account.Credentials["access_token"] = "refreshed"
	require.NoError(t, identity.check(account), "credential refresh preserves routing identity")
	identity.createdAt = time.Now().Add(-openAIWSConnMaxAge)
	require.Error(t, identity.check(account), "the age limit applies even to a leased or dedicated connection")
	var absent *openAIWSConnectionIdentity
	require.Error(t, absent.check(account))
}

func TestOpenAIWSConnPoolRejectsOldConnectionIdentity(t *testing.T) {
	for _, change := range []string{"same route", "parent", "base URL", "ChatGPT identity", "age"} {
		t.Run(change, func(t *testing.T) {
			cfg := &config.Config{}
			cfg.Gateway.OpenAIWS.MaxConnsPerAccount = 1
			cfg.Gateway.OpenAIWS.MaxIdlePerAccount = 1
			pool := newOpenAIWSConnPool(cfg)
			dialer := &openAIWSCountingDialer{}
			pool.setClientDialerForTest(dialer)
			account := &Account{ID: 7, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "original"}}
			defer pool.ClearAccount(account.ID)
			req := openAIWSAcquireRequest{
				Account: account,
				WSURL:   "wss://example.com/v1/responses",
				CheckAdmission: func(_ context.Context, identity *openAIWSConnectionIdentity) error {
					return identity.check(account)
				},
			}
			lease, err := pool.Acquire(context.Background(), req)
			require.NoError(t, err)
			conn := lease.conn
			lease.Release()
			switch change {
			case "parent":
				id := int64(22)
				account.ParentAccountID = &id
			case "base URL":
				account.Credentials["base_url"] = "https://other.example"
			case "ChatGPT identity":
				account.Credentials["chatgpt_account_id"] = "other"
			case "age":
				conn.connectionIdentity.createdAt = time.Now().Add(-openAIWSConnMaxAge)
			}
			lease, err = pool.Acquire(context.Background(), req)
			if change == "same route" {
				require.NoError(t, err)
				require.Same(t, conn, lease.conn)
				lease.Release()
			} else {
				require.Error(t, err)
				require.Nil(t, lease)
			}
			require.Equal(t, 1, dialer.DialCount(), "must check the identity of the reused socket")
		})
	}
}
