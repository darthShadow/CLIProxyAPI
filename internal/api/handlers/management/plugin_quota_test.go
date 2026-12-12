package management

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type mockQuotaProvider struct {
	identifier string
	supported  []string
	fetchFn    func(context.Context, pluginapi.QuotaFetchRequest) (pluginapi.QuotaFetchResponse, error)
	resetFn    func(context.Context, pluginapi.QuotaResetRequest) (pluginapi.QuotaResetResponse, error)
}

func (m *mockQuotaProvider) Identifier() string {
	return m.identifier
}

func (m *mockQuotaProvider) DescribeQuota(ctx context.Context, req pluginapi.QuotaDescribeRequest) (pluginapi.QuotaDescribeResponse, error) {
	supported := m.supported
	if supported == nil {
		supported = []string{m.identifier}
	}
	return pluginapi.QuotaDescribeResponse{
		SupportedProviders: supported,
		DisplayName:        "Mock Quota " + m.identifier,
		SupportsReset:      true,
	}, nil
}

func (m *mockQuotaProvider) FetchQuota(ctx context.Context, req pluginapi.QuotaFetchRequest) (pluginapi.QuotaFetchResponse, error) {
	if m.fetchFn != nil {
		return m.fetchFn(ctx, req)
	}
	return pluginapi.QuotaFetchResponse{
		Subscription: &pluginapi.QuotaSubscription{
			Plan:     "Pro",
			TierName: "Tier Pro",
			TierID:   "pro-tier",
		},
		ServerTimeOffsetMs: 42,
		Summary: []pluginapi.QuotaMetric{
			{Key: "credits_used", Label: "Credits used", Value: 1740.28, Unit: "credits"},
		},
		Groups: []pluginapi.QuotaGroup{
			{
				DisplayName: "Standard Limits",
				Buckets: []pluginapi.QuotaBucket{
					{
						Window:            "rolling",
						RemainingFraction: 0.9,
						ResetTime:         "2026-09-13T12:00:00Z",
						Description:       "90% remaining",
					},
				},
			},
		},
	}, nil
}

func (m *mockQuotaProvider) ResetQuota(ctx context.Context, req pluginapi.QuotaResetRequest) (pluginapi.QuotaResetResponse, error) {
	if m.resetFn != nil {
		return m.resetFn(ctx, req)
	}
	return pluginapi.QuotaResetResponse{
		Success: true,
		Message: "credits reset successfully",
	}, nil
}

func TestGetQuotaProviders_Endpoint(t *testing.T) {
	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, nil)

	// Case 1: No plugin host
	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/v0/management/quota/providers", nil)
	h.GetQuotaProviders(ctx)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", rec.Code)
	}
	var emptyResp map[string]any
	if errUnmarshal := json.Unmarshal(rec.Body.Bytes(), &emptyResp); errUnmarshal != nil {
		t.Fatalf("failed to decode json: %v", errUnmarshal)
	}
	providers, ok := emptyResp["providers"].([]any)
	if !ok || len(providers) != 0 {
		t.Fatalf("expected 0 providers, got %#v", emptyResp)
	}

	// Case 2: With quota plugin
	host := pluginhost.New()
	host.RegisterPluginForTest("opencode-plugin", pluginapi.Plugin{
		Metadata: pluginapi.Metadata{Name: "OpenCode Plugin"},
		Capabilities: pluginapi.Capabilities{
			QuotaProvider: &mockQuotaProvider{identifier: "opencode-go"},
		},
	})
	h.SetPluginHost(host)

	rec2 := httptest.NewRecorder()
	ctx2, _ := gin.CreateTestContext(rec2)
	ctx2.Request = httptest.NewRequest(http.MethodGet, "/v0/management/quota/providers", nil)
	h.GetQuotaProviders(ctx2)

	if rec2.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", rec2.Code)
	}
	var populatedResp map[string]any
	if errUnmarshal := json.Unmarshal(rec2.Body.Bytes(), &populatedResp); errUnmarshal != nil {
		t.Fatalf("failed to decode json: %v", errUnmarshal)
	}
	providers2, ok2 := populatedResp["providers"].([]any)
	if !ok2 || len(providers2) != 1 {
		t.Fatalf("expected 1 provider, got %#v", populatedResp)
	}
}

func TestFetchCredentialQuota_Endpoint(t *testing.T) {
	manager := coreauth.NewManager(nil, nil, nil)
	auth := &coreauth.Auth{
		ID:       "opencode-auth-1",
		FileName: "opencode-key.json",
		Provider: "opencode-go",
		Metadata: map[string]any{"token": "test-token"},
	}
	authIndex := auth.EnsureIndex()
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("failed to register auth: %v", errRegister)
	}

	host := pluginhost.New()
	host.RegisterPluginForTest("opencode-plugin", pluginapi.Plugin{
		Metadata: pluginapi.Metadata{Name: "OpenCode Plugin"},
		Capabilities: pluginapi.Capabilities{
			QuotaProvider: &mockQuotaProvider{identifier: "opencode-go"},
		},
	})

	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, manager)
	h.SetPluginHost(host)

	// Missing auth_index -> 400
	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v0/management/quota/fetch", strings.NewReader(`{}`))
	ctx.Request.Header.Set("Content-Type", "application/json")
	h.FetchCredentialQuota(ctx)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected status 400, got %d", rec.Code)
	}

	// Unknown auth_index -> 404
	recNotFound := httptest.NewRecorder()
	ctxNotFound, _ := gin.CreateTestContext(recNotFound)
	ctxNotFound.Request = httptest.NewRequest(http.MethodPost, "/v0/management/quota/fetch", strings.NewReader(`{"auth_index":"non-existent"}`))
	ctxNotFound.Request.Header.Set("Content-Type", "application/json")
	h.FetchCredentialQuota(ctxNotFound)
	if recNotFound.Code != http.StatusNotFound {
		t.Fatalf("expected status 404, got %d", recNotFound.Code)
	}

	// Valid auth_index -> 200 with normalized shape
	recSuccess := httptest.NewRecorder()
	ctxSuccess, _ := gin.CreateTestContext(recSuccess)
	ctxSuccess.Request = httptest.NewRequest(http.MethodPost, "/v0/management/quota/fetch", strings.NewReader(`{"auth_index":"`+authIndex+`"}`))
	ctxSuccess.Request.Header.Set("Content-Type", "application/json")
	h.FetchCredentialQuota(ctxSuccess)

	if recSuccess.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d: %s", recSuccess.Code, recSuccess.Body.String())
	}
	var quotaResp pluginapi.QuotaFetchResponse
	if errUnmarshal := json.Unmarshal(recSuccess.Body.Bytes(), &quotaResp); errUnmarshal != nil {
		t.Fatalf("failed to parse quota response: %v", errUnmarshal)
	}
	if quotaResp.Subscription == nil || quotaResp.Subscription.Plan != "Pro" {
		t.Fatalf("unexpected subscription: %+v", quotaResp.Subscription)
	}
	if len(quotaResp.Summary) != 1 || quotaResp.Summary[0].Key != "credits_used" || quotaResp.Summary[0].Value != 1740.28 {
		t.Fatalf("unexpected quota summary: %+v", quotaResp.Summary)
	}
	if len(quotaResp.Groups) != 1 || len(quotaResp.Groups[0].Buckets) != 1 {
		t.Fatalf("unexpected quota groups: %+v", quotaResp.Groups)
	}
	if quotaResp.Groups[0].Buckets[0].RemainingFraction != 0.9 {
		t.Fatalf("unexpected fraction: %f", quotaResp.Groups[0].Buckets[0].RemainingFraction)
	}
}

func TestResetCredentialQuota_Endpoint(t *testing.T) {
	manager := coreauth.NewManager(nil, nil, nil)
	next := time.Now().Add(time.Hour)
	auth := &coreauth.Auth{
		ID:             "opencode-auth-2",
		FileName:       "opencode-key-2.json",
		Provider:       "opencode-go",
		Status:         coreauth.StatusError,
		StatusMessage:  "exhausted",
		Unavailable:    true,
		NextRetryAfter: next,
		Quota:          coreauth.QuotaState{Exceeded: true, Reason: "quota"},
	}
	authIndex := auth.EnsureIndex()
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("failed to register auth: %v", errRegister)
	}

	host := pluginhost.New()
	host.RegisterPluginForTest("opencode-plugin", pluginapi.Plugin{
		Metadata: pluginapi.Metadata{Name: "OpenCode Plugin"},
		Capabilities: pluginapi.Capabilities{
			QuotaProvider: &mockQuotaProvider{identifier: "opencode-go"},
		},
	})

	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, manager)
	h.SetPluginHost(host)

	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v0/management/quota/reset", strings.NewReader(`{"auth_index":"`+authIndex+`"}`))
	ctx.Request.Header.Set("Content-Type", "application/json")
	h.ResetCredentialQuota(ctx)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var resetPayload map[string]any
	if errUnmarshal := json.Unmarshal(rec.Body.Bytes(), &resetPayload); errUnmarshal != nil {
		t.Fatalf("failed to parse reset response: %v", errUnmarshal)
	}
	if resetPayload["status"] != "ok" || resetPayload["auth_index"] != authIndex {
		t.Fatalf("unexpected reset payload: %+v", resetPayload)
	}

	// Verify coreauth manager quota is reset
	updated, ok := manager.GetByID(auth.ID)
	if !ok || updated.Unavailable || updated.Status == coreauth.StatusError {
		t.Fatalf("expected core auth quota to be cleared, got %+v", updated)
	}
}

func TestPluginSpecificQuotaEndpoints(t *testing.T) {
	manager := coreauth.NewManager(nil, nil, nil)
	auth := &coreauth.Auth{
		ID:       "workbuddy-auth",
		FileName: "workbuddy.json",
		Provider: "workbuddy",
	}
	authIndex := auth.EnsureIndex()
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("failed to register auth: %v", errRegister)
	}

	host := pluginhost.New()
	host.RegisterPluginForTest("workbuddy-plugin", pluginapi.Plugin{
		Metadata: pluginapi.Metadata{Name: "WorkBuddy Plugin"},
		Capabilities: pluginapi.Capabilities{
			QuotaProvider: &mockQuotaProvider{identifier: "workbuddy"},
		},
	})

	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, manager)
	h.SetPluginHost(host)

	// GET /v0/management/plugins/:id/quota?auth_index=...
	recGet := httptest.NewRecorder()
	ctxGet, _ := gin.CreateTestContext(recGet)
	ctxGet.Params = gin.Params{{Key: "id", Value: "workbuddy-plugin"}}
	ctxGet.Request = httptest.NewRequest(http.MethodGet, "/v0/management/plugins/workbuddy-plugin/quota?auth_index="+authIndex, nil)
	h.GetPluginQuota(ctxGet)
	if recGet.Code != http.StatusOK {
		t.Fatalf("expected GET status 200, got %d: %s", recGet.Code, recGet.Body.String())
	}

	// POST /v0/management/plugins/:id/quota
	recPost := httptest.NewRecorder()
	ctxPost, _ := gin.CreateTestContext(recPost)
	ctxPost.Params = gin.Params{{Key: "id", Value: "workbuddy-plugin"}}
	ctxPost.Request = httptest.NewRequest(http.MethodPost, "/v0/management/plugins/workbuddy-plugin/quota", strings.NewReader(`{"auth_index":"`+authIndex+`"}`))
	ctxPost.Request.Header.Set("Content-Type", "application/json")
	h.FetchPluginQuota(ctxPost)
	if recPost.Code != http.StatusOK {
		t.Fatalf("expected POST status 200, got %d: %s", recPost.Code, recPost.Body.String())
	}

	// DELETE /v0/management/plugins/:id/quota
	recDel := httptest.NewRecorder()
	ctxDel, _ := gin.CreateTestContext(recDel)
	ctxDel.Params = gin.Params{{Key: "id", Value: "workbuddy-plugin"}}
	ctxDel.Request = httptest.NewRequest(http.MethodDelete, "/v0/management/plugins/workbuddy-plugin/quota?auth_index="+authIndex, nil)
	h.ResetPluginQuota(ctxDel)
	if recDel.Code != http.StatusOK {
		t.Fatalf("expected DELETE status 200, got %d: %s", recDel.Code, recDel.Body.String())
	}
}

func TestAuthFilesList_IncludesQuotaSupport(t *testing.T) {
	manager := coreauth.NewManager(nil, nil, nil)
	authWithPlugin := &coreauth.Auth{
		ID:         "opencode-auth-list",
		FileName:   "opencode.json",
		Provider:   "opencode-go",
		Attributes: map[string]string{"runtime_only": "true"},
	}
	authWithProbe := &coreauth.Auth{
		ID:         "custom-auth-list",
		FileName:   "custom.json",
		Provider:   "custom",
		Attributes: map[string]string{"runtime_only": "true"},
		Metadata: map[string]any{
			"quota_probe": map[string]any{
				"url": "https://api.example.com/quota",
			},
		},
	}
	authNormal := &coreauth.Auth{
		ID:         "normal-auth-list",
		FileName:   "normal.json",
		Provider:   "openai",
		Attributes: map[string]string{"runtime_only": "true"},
	}
	_, _ = manager.Register(context.Background(), authWithPlugin)
	_, _ = manager.Register(context.Background(), authWithProbe)
	_, _ = manager.Register(context.Background(), authNormal)

	host := pluginhost.New()
	host.RegisterPluginForTest("opencode-plugin", pluginapi.Plugin{
		Metadata: pluginapi.Metadata{Name: "OpenCode Plugin"},
		Capabilities: pluginapi.Capabilities{
			QuotaProvider: &mockQuotaProvider{identifier: "opencode-go"},
		},
	})

	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, manager)
	h.SetPluginHost(host)

	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/v0/management/auth-files", nil)
	h.ListAuthFiles(ctx)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", rec.Code)
	}

	var resp struct {
		Files []map[string]any `json:"files"`
	}
	if errUnmarshal := json.Unmarshal(rec.Body.Bytes(), &resp); errUnmarshal != nil {
		t.Fatalf("failed to unmarshal files: %v", errUnmarshal)
	}

	var foundPlugin, foundProbe, foundNormal bool
	for _, f := range resp.Files {
		id, _ := f["id"].(string)
		switch id {
		case "opencode-auth-list":
			foundPlugin = true
			if supports, ok := f["supports_quota"].(bool); !ok || !supports {
				t.Fatalf("expected opencode auth to have supports_quota: true, got %#v", f["supports_quota"])
			}
			if qp, ok := f["quota_provider"].(string); !ok || qp != "opencode-go" {
				t.Fatalf("expected quota_provider: opencode-go, got %#v", f["quota_provider"])
			}
			if _, ok := f["quota_plugin_id"]; ok {
				t.Fatal("v0 auth files should not expose quota_plugin_id")
			}
		case "custom-auth-list":
			foundProbe = true
			if supports, ok := f["supports_quota"].(bool); !ok || !supports {
				t.Fatalf("expected probe auth to have supports_quota: true, got %#v", f["supports_quota"])
			}
			if f["quota_probe"] == nil {
				t.Fatal("expected quota_probe field to be present")
			}
		case "normal-auth-list":
			foundNormal = true
			if supports, ok := f["supports_quota"].(bool); ok && supports {
				t.Fatalf("expected normal auth to have supports_quota: false, got true")
			}
		}
	}
	if !foundPlugin || !foundProbe || !foundNormal {
		t.Fatalf("did not find all auth entries: plugin=%v probe=%v normal=%v", foundPlugin, foundProbe, foundNormal)
	}
}

func TestAuthFilesListV8_QuotaPluginIDAndNoQuotaProbe(t *testing.T) {
	manager := coreauth.NewManager(nil, nil, nil)
	auths := []*coreauth.Auth{
		{ID: "foo-auth", FileName: "foo.json", Provider: "foo"},
		{ID: "bar-auth", FileName: "bar.json", Provider: "bar"},
		{
			ID:       "probe-auth",
			FileName: "probe.json",
			Provider: "custom",
			Metadata: map[string]any{"quota_probe": map[string]any{"url": "https://api.example.com/quota"}},
		},
	}
	for _, auth := range auths {
		auth.Attributes = map[string]string{"runtime_only": "true"}
		if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
			t.Fatalf("failed to register auth %s: %v", auth.ID, errRegister)
		}
	}

	host := pluginhost.New()
	// "a-multi-quota" sorts first, but a first-pass identifier match must still win for "foo".
	host.RegisterPluginForTest("a-multi-quota", pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			QuotaProvider: &mockQuotaProvider{identifier: "multi-quota", supported: []string{"foo", "bar"}},
		},
	})
	host.RegisterPluginForTest("z-foo-quota", pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			QuotaProvider: &mockQuotaProvider{identifier: "foo"},
		},
	})

	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, manager)
	h.SetPluginHost(host)

	listFiles := func(v8 bool) map[string]map[string]any {
		t.Helper()
		rec := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(rec)
		ctx.Request = httptest.NewRequest(http.MethodGet, "/v8/management/credentials", nil)
		if v8 {
			ctx.Set(ConfigV8ContextKey, true)
		}
		h.ListAuthFiles(ctx)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected status 200, got %d: %s", rec.Code, rec.Body.String())
		}
		var resp struct {
			Files []map[string]any `json:"files"`
		}
		if errUnmarshal := json.Unmarshal(rec.Body.Bytes(), &resp); errUnmarshal != nil {
			t.Fatalf("failed to unmarshal files: %v", errUnmarshal)
		}
		out := make(map[string]map[string]any, len(resp.Files))
		for _, f := range resp.Files {
			id, _ := f["id"].(string)
			out[id] = f
		}
		return out
	}

	v8Files := listFiles(true)
	if got := v8Files["foo-auth"]["quota_plugin_id"]; got != "z-foo-quota" {
		t.Fatalf("foo quota_plugin_id = %#v, want z-foo-quota", got)
	}
	if got := v8Files["bar-auth"]["quota_plugin_id"]; got != "a-multi-quota" {
		t.Fatalf("bar quota_plugin_id = %#v, want a-multi-quota", got)
	}
	probeV8 := v8Files["probe-auth"]
	if probeV8 == nil {
		t.Fatal("probe auth missing from v8 list")
	}
	if _, ok := probeV8["supports_quota"]; ok {
		t.Fatalf("v8 probe auth should not advertise supports_quota, got %#v", probeV8["supports_quota"])
	}
	if _, ok := probeV8["quota_probe"]; ok {
		t.Fatal("v8 probe auth should not expose quota_probe")
	}

	v0Probe := listFiles(false)["probe-auth"]
	if supports, ok := v0Probe["supports_quota"].(bool); !ok || !supports {
		t.Fatalf("v0 probe auth should keep supports_quota: true, got %#v", v0Probe["supports_quota"])
	}
	if v0Probe["quota_probe"] == nil {
		t.Fatal("v0 probe auth should keep quota_probe")
	}
}

func TestResetCredentialQuota_FailureDoesNotClearCooldown(t *testing.T) {
	manager := coreauth.NewManager(nil, nil, nil)
	next := time.Now().Add(time.Hour)
	auth := &coreauth.Auth{
		ID:             "fail-reset-auth",
		FileName:       "fail-reset.json",
		Provider:       "fail-reset-provider",
		Status:         coreauth.StatusError,
		StatusMessage:  "exhausted",
		Unavailable:    true,
		NextRetryAfter: next,
		Quota:          coreauth.QuotaState{Exceeded: true, Reason: "quota"},
	}
	authIndex := auth.EnsureIndex()
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("failed to register auth: %v", errRegister)
	}

	host := pluginhost.New()
	host.RegisterPluginForTest("fail-plugin", pluginapi.Plugin{
		Metadata: pluginapi.Metadata{Name: "Fail Plugin"},
		Capabilities: pluginapi.Capabilities{
			QuotaProvider: &mockQuotaProvider{
				identifier: "fail-reset-provider",
				resetFn: func(context.Context, pluginapi.QuotaResetRequest) (pluginapi.QuotaResetResponse, error) {
					return pluginapi.QuotaResetResponse{
						Success: false,
						Message: "rate limit reset window has not arrived",
					}, nil
				},
			},
		},
	})

	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, manager)
	h.SetPluginHost(host)

	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v0/management/quota/reset", strings.NewReader(`{"auth_index":"`+authIndex+`"}`))
	ctx.Request.Header.Set("Content-Type", "application/json")
	h.ResetCredentialQuota(ctx)

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("expected status 502, got %d: %s", rec.Code, rec.Body.String())
	}

	// Verify local coreauth manager quota was NOT cleared
	record, ok := manager.GetByID(auth.ID)
	if !ok || !record.Unavailable || record.Status != coreauth.StatusError {
		t.Fatalf("expected quota cooldown to remain intact, got %+v", record)
	}
}

func TestFetchCredentialQuota_DeclarativeProbe(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"subscription": {"plan": "ProbePro"}}`))
	}))
	defer upstream.Close()

	manager := coreauth.NewManager(nil, nil, nil)
	auth := &coreauth.Auth{
		ID:       "probe-auth",
		FileName: "probe.json",
		Provider: "probe-provider",
		Metadata: map[string]any{
			"token": "secret-token",
			"quota_probe": map[string]any{
				"url":    upstream.URL + "/usage",
				"method": "GET",
				"header": map[string]any{
					"Authorization": "Bearer $TOKEN$",
				},
			},
		},
	}
	authIndex := auth.EnsureIndex()
	_, _ = manager.Register(context.Background(), auth)

	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, manager)
	h.SetPluginHost(pluginhost.New())

	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v0/management/quota/fetch", strings.NewReader(`{"auth_index":"`+authIndex+`"}`))
	ctx.Request.Header.Set("Content-Type", "application/json")
	h.FetchCredentialQuota(ctx)

	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("status=%d want=%d body=%s", rec.Code, http.StatusNotImplemented, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "no quota provider available for credential") {
		t.Fatalf("body=%s want it to contain %q", rec.Body.String(), "no quota provider available for credential")
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("quota_probe sent %d request(s) upstream, want 0", got)
	}
}
