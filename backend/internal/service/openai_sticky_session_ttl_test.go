package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

// Every OpenAI session-hash sticky write/refresh on the HTTP scheduling paths
// must honour gateway.openai_ws.sticky_session_ttl_seconds instead of the
// hard-coded one-hour constant, so operators can shorten the idle window.

const testOpenAIStickyTTL = 10 * time.Minute

func newOpenAIStickyTTLTestService(cache *stubGatewayCache, concurrency stubConcurrencyCache, loadBatch bool, accounts ...Account) *OpenAIGatewayService {
	cfg := &config.Config{}
	cfg.Gateway.OpenAIWS.StickySessionTTLSeconds = int(testOpenAIStickyTTL / time.Second)
	cfg.Gateway.Scheduling = config.GatewaySchedulingConfig{
		StickySessionMaxWaiting:  3,
		StickySessionWaitTimeout: 45 * time.Second,
		FallbackWaitTimeout:      30 * time.Second,
		FallbackMaxWaiting:       100,
		LoadBatchEnabled:         loadBatch,
		SlotCleanupInterval:      30 * time.Second,
	}
	return &OpenAIGatewayService{
		accountRepo:        stubOpenAIAccountRepo{accounts: accounts},
		cache:              cache,
		cfg:                cfg,
		concurrencyService: NewConcurrencyService(concurrency),
	}
}

func openAIStickyTTLTestAccount(id int64, priority int) Account {
	return Account{ID: id, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true, Concurrency: 1, Priority: priority, GroupIDs: []int64{1}}
}

func releaseSelection(selection *AccountSelectionResult) {
	if selection != nil && selection.ReleaseFunc != nil {
		selection.ReleaseFunc()
	}
}

func TestOpenAIStickyTTL_LoadAwareNewBindingUsesConfiguredTTL(t *testing.T) {
	groupID := int64(1)
	cache := &stubGatewayCache{}
	svc := newOpenAIStickyTTLTestService(cache, stubConcurrencyCache{}, true, openAIStickyTTLTestAccount(1, 1))

	selection, err := svc.SelectAccountWithLoadAwareness(context.Background(), &groupID, "new-session", "gpt-5.2", nil)
	require.NoError(t, err)
	require.NotNil(t, selection)
	defer releaseSelection(selection)
	require.Equal(t, int64(1), cache.sessionBindings["openai:new-session"])
	require.Equal(t, testOpenAIStickyTTL, cache.setTTLs["openai:new-session"])
}

func TestOpenAIStickyTTL_LoadAwareStickyHitRefreshesWithConfiguredTTL(t *testing.T) {
	groupID := int64(1)
	cache := &stubGatewayCache{sessionBindings: map[string]int64{"openai:hit-session": 1}}
	svc := newOpenAIStickyTTLTestService(cache, stubConcurrencyCache{}, true, openAIStickyTTLTestAccount(1, 1))

	selection, err := svc.SelectAccountWithLoadAwareness(context.Background(), &groupID, "hit-session", "gpt-5.2", nil)
	require.NoError(t, err)
	require.NotNil(t, selection)
	defer releaseSelection(selection)
	require.Equal(t, int64(1), selection.Account.ID)
	require.Equal(t, testOpenAIStickyTTL, cache.refreshTTLs["openai:hit-session"])
}

func TestOpenAIStickyTTL_LoadBatchErrorFallbackUsesConfiguredTTL(t *testing.T) {
	groupID := int64(1)
	cache := &stubGatewayCache{}
	concurrency := stubConcurrencyCache{loadBatchErr: errors.New("load batch failed")}
	svc := newOpenAIStickyTTLTestService(cache, concurrency, true, openAIStickyTTLTestAccount(1, 1))

	selection, err := svc.SelectAccountWithLoadAwareness(context.Background(), &groupID, "fallback-session", "gpt-5.2", nil)
	require.NoError(t, err)
	require.NotNil(t, selection)
	defer releaseSelection(selection)
	require.Equal(t, testOpenAIStickyTTL, cache.setTTLs["openai:fallback-session"])
}

func TestOpenAIStickyTTL_NonBatchPathUsesConfiguredTTL(t *testing.T) {
	groupID := int64(1)
	cache := &stubGatewayCache{}
	svc := newOpenAIStickyTTLTestService(cache, stubConcurrencyCache{}, false, openAIStickyTTLTestAccount(1, 1))

	selection, err := svc.SelectAccountWithLoadAwareness(context.Background(), &groupID, "plain-session", "gpt-5.2", nil)
	require.NoError(t, err)
	require.NotNil(t, selection)
	releaseSelection(selection)
	require.Equal(t, testOpenAIStickyTTL, cache.setTTLs["openai:plain-session"])

	selection, err = svc.SelectAccountWithLoadAwareness(context.Background(), &groupID, "plain-session", "gpt-5.2", nil)
	require.NoError(t, err)
	require.NotNil(t, selection)
	releaseSelection(selection)
	require.Equal(t, testOpenAIStickyTTL, cache.refreshTTLs["openai:plain-session"])
}

func TestOpenAIStickyTTL_BindStickySessionUsesConfiguredTTL(t *testing.T) {
	groupID := int64(1)
	cache := &stubGatewayCache{}
	svc := newOpenAIStickyTTLTestService(cache, stubConcurrencyCache{}, true)

	require.NoError(t, svc.BindStickySession(context.Background(), &groupID, "bind-session", 7))
	require.Equal(t, testOpenAIStickyTTL, cache.setTTLs["openai:bind-session"])
}

func TestOpenAIStickyTTL_DefaultsToOneHourWithoutConfig(t *testing.T) {
	groupID := int64(1)
	cache := &stubGatewayCache{}
	svc := &OpenAIGatewayService{cache: cache}

	require.NoError(t, svc.BindStickySession(context.Background(), &groupID, "default-session", 7))
	require.Equal(t, time.Hour, cache.setTTLs["openai:default-session"])
}
