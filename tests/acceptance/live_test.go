//go:build acceptance

package acceptance

import (
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestLiveDefaultSwitches(t *testing.T) {
	h := newHarness(t)
	resp := h.do(t, http.MethodGet, "/api/console/settings", nil, requestOptions{admin: true})
	var settings map[string]any
	decodeResponseJSON(t, resp, &settings)
	defaults := map[string]any{
		"dc_enabled": false, "usage_query_enabled": false,
		"usage_read_only_credentials_enabled": false,
		"quota_background_refresh_enabled":    false,
		"quota_refresh_interval_seconds":      float64(900),
		"quota_cache_ttl_seconds":             float64(300),
		"business_shared_pool_visible":        false,
		"conversation_cleanup_enabled":        false,
		"conversation_schedule_enabled":       false,
		"conversation_min_idle_seconds":       float64(3600),
		"conversation_audit_retention_days":   float64(30),
		"conversation_all_enabled":            false,
	}
	missing := make([]string, 0)
	for key, want := range defaults {
		got, present := settings[key]
		if !present {
			missing = append(missing, key)
			continue
		}
		if got != want {
			t.Errorf("默认设置 %s=%v，要求 %v", key, got, want)
		}
	}
	if len(missing) > 0 {
		blocked(t, "默认设置字段尚未接线：%v", missing)
	}

	for _, path := range []string{"/v1/usage", "/v1/usage/history", "/v1/usage/quota"} {
		disabled := h.do(t, http.MethodGet, path, nil, requestOptions{key: "alpha"})
		// 默认关闭时 503 ROBIN_FEATURE_DISABLED 是契约预期，不是路由未接线；
		// gateWired 仅用于识别 404 ROBIN_ROUTE_MISSING 或真正的未接线错误。
		if disabled.Status == http.StatusServiceUnavailable && responseErrorCode(disabled) == "ROBIN_FEATURE_DISABLED" {
			// expected disabled path
		} else {
			gateWired(t, disabled)
		}
		if disabled.Status != http.StatusServiceUnavailable || responseErrorCode(disabled) != "ROBIN_FEATURE_DISABLED" {
			t.Errorf("默认关闭 %s：status=%d code=%s", path, disabled.Status, responseErrorCode(disabled))
		}
		requireNoStore(t, disabled)
	}
	capabilities := h.do(t, http.MethodGet, "/api/admin/conversations/capabilities", nil, requestOptions{admin: true})
	gateWired(t, capabilities)
	if capabilities.Status != http.StatusOK {
		t.Fatalf("总开关关闭时 capabilities 应可读，status=%d body=%s", capabilities.Status, capabilities.Body)
	}
	if h.upstream != nil {
		before := h.upstream.count("/assistant.mobile.robin.RobinService/GetUsageInfo")
		time.Sleep(100 * time.Millisecond)
		if after := h.upstream.count("/assistant.mobile.robin.RobinService/GetUsageInfo"); after != before {
			t.Errorf("默认后台刷新产生了上游调用：before=%d after=%d", before, after)
		}
	}
}

func TestLiveReadOnlyNoMeteringAndPermissionIsolation(t *testing.T) {
	h := newHarness(t)
	h.enableFeatures(t)
	h.chat(t, "alpha")
	beforeUsage := h.adminUsageRequests(t)
	beforeInference := h.processQueryCalls()

	for _, key := range []string{"alpha", "beta"} {
		for _, path := range []string{"/v1/usage?days=7", "/v1/usage/history?days=7", "/v1/usage/quota"} {
			resp := h.do(t, http.MethodGet, path, nil, requestOptions{key: key})
			gateWired(t, resp)
			if path == "/v1/usage/quota" && resp.Status == http.StatusServiceUnavailable && responseErrorCode(resp) == "ROBIN_QUOTA_UNAVAILABLE" {
				requireNoStore(t, resp)
				continue
			}
			if resp.Status != http.StatusOK {
				t.Fatalf("只读查询 %s key=%s：status=%d body=%s", path, key, resp.Status, resp.Body)
			}
			requireNoStore(t, resp)
			if strings.Contains(string(resp.Body), "acc_demo_") || strings.Contains(string(resp.Body), "synthetic-token-") {
				t.Errorf("业务响应泄露账号或凭据：%s", resp.Body)
			}
		}
	}

	alpha := h.do(t, http.MethodGet, "/v1/usage?days=30", nil, requestOptions{key: "alpha"})
	beta := h.do(t, http.MethodGet, "/v1/usage?days=30", nil, requestOptions{key: "beta"})
	var alphaBody, betaBody struct {
		Scope  string `json:"scope"`
		Totals struct {
			Requests int64 `json:"requests"`
		} `json:"totals"`
	}
	decodeResponseJSON(t, alpha, &alphaBody)
	decodeResponseJSON(t, beta, &betaBody)
	if alphaBody.Scope != "current_key" || betaBody.Scope != "current_key" || alphaBody.Totals.Requests <= betaBody.Totals.Requests {
		t.Errorf("Key 隔离不成立：alpha=%+v beta=%+v", alphaBody, betaBody)
	}

	for _, query := range []string{"key_id=" + h.keyIDs["beta"], "account_id=acc_demo_b", "scope=shared_pool", "subject=sub_demo_b"} {
		resp := h.do(t, http.MethodGet, "/v1/usage?"+query, nil, requestOptions{key: "alpha"})
		if resp.Status != http.StatusBadRequest || responseErrorCode(resp) != "ROBIN_PARAM_INVALID" {
			t.Errorf("自报范围参数 %s 未被拒绝：status=%d code=%s", query, resp.Status, responseErrorCode(resp))
		}
	}
	unauthenticated := h.do(t, http.MethodGet, "/v1/usage", nil, requestOptions{})
	if unauthenticated.Status != http.StatusUnauthorized || responseErrorCode(unauthenticated) != "ROBIN_APIKEY_INVALID" {
		t.Errorf("无业务凭据查询：status=%d code=%s", unauthenticated.Status, responseErrorCode(unauthenticated))
	}
	cookieOnly := h.do(t, http.MethodGet, "/v1/usage", nil, requestOptions{admin: true})
	if cookieOnly.Status != http.StatusUnauthorized || responseErrorCode(cookieOnly) != "ROBIN_APIKEY_INVALID" {
		t.Errorf("管理 Cookie 不得用于 /v1：status=%d code=%s", cookieOnly.Status, responseErrorCode(cookieOnly))
	}

	if after := h.adminUsageRequests(t); after != beforeUsage {
		t.Errorf("只读查询改变成功用量：before=%d after=%d", beforeUsage, after)
	}
	if beforeInference >= 0 {
		if after := h.processQueryCalls(); after != beforeInference {
			t.Errorf("只读查询触发推理：before=%d after=%d", beforeInference, after)
		}
	}
	t.Run("专用只读凭据不得推理或管理", func(t *testing.T) {
		created := h.do(t, http.MethodPost, "/api/console/keys", map[string]any{
			"name": "acceptance-ro", "read_only": true, "usage_key_id": h.keyIDs["alpha"],
		}, requestOptions{admin: true})
		gateWired(t, created)
		if created.Status != http.StatusCreated {
			t.Fatalf("创建只读凭据 status=%d body=%s", created.Status, created.Body)
		}
		var createdBody struct {
			Plaintext string `json:"plaintext"`
		}
		decodeResponseJSON(t, created, &createdBody)
		if createdBody.Plaintext == "" {
			t.Fatalf("只读凭据缺少本次明文：%s", created.Body)
		}
		roKey := createdBody.Plaintext
		usage := h.do(t, http.MethodGet, "/v1/usage?days=7", nil, requestOptions{key: roKey})
		if usage.Status != http.StatusOK {
			t.Errorf("只读凭据查询 status=%d body=%s", usage.Status, usage.Body)
		}
		requireNoStore(t, usage)
		for _, path := range []string{"/v1/chat/completions", "/v1/responses", "/v1/messages", "/mcp"} {
			var body map[string]any
			if path == "/v1/chat/completions" {
				body = map[string]any{"model": "gemini-neon", "messages": []map[string]string{{"role": "user", "content": "x"}}}
			} else if path == "/v1/responses" {
				body = map[string]any{"model": "gemini-neon", "input": "x"}
			} else if path == "/v1/messages" {
				body = map[string]any{"model": "gemini-neon", "max_tokens": 16, "messages": []map[string]string{{"role": "user", "content": "x"}}}
			} else {
				body = map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"}
			}
			resp := h.do(t, http.MethodPost, path, body, requestOptions{key: roKey})
			if resp.Status != http.StatusUnauthorized {
				t.Errorf("只读凭据 %s 应 401，status=%d body=%s", path, resp.Status, resp.Body)
			}
		}
		adminList := h.do(t, http.MethodGet, "/api/console/keys", nil, requestOptions{admin: true})
		if adminList.Status != http.StatusOK || strings.Contains(string(adminList.Body), roKey) {
			t.Errorf("管理列表泄露只读凭据明文：status=%d body=%s", adminList.Status, adminList.Body)
		}
		// 关闭只读凭据开关后该凭据失效
		if resp := h.patchSettings(t, map[string]any{"usage_read_only_credentials_enabled": false}); resp.Status != http.StatusOK {
			t.Fatalf("关闭只读凭据开关失败：status=%d body=%s", resp.Status, resp.Body)
		}
		disabled := h.do(t, http.MethodGet, "/v1/usage?days=7", nil, requestOptions{key: roKey})
		if disabled.Status != http.StatusUnauthorized {
			t.Errorf("关闭开关后只读凭据应 401，status=%d body=%s", disabled.Status, disabled.Body)
		}
	})
}

func TestLiveC2ServerSideReject(t *testing.T) {
	h := newHarness(t)
	h.enableFeatures(t)
	fixture := loadConversationFixture(t)
	requests := []struct {
		name string
		path string
		body map[string]any
	}{
		{name: "preview", path: "/api/admin/conversations/preview", body: map[string]any{"mode": "all", "account_ids": []string{"acc_demo_a"}}},
		{name: "jobs", path: "/api/admin/conversations/jobs", body: map[string]any{"mode": "all", "preview_id": "prev_demo_001"}},
		{name: "retry", path: "/api/admin/conversations/jobs/job_synthetic/retry", body: map[string]any{"mode": "all"}},
	}
	for _, item := range requests {
		t.Run(item.name, func(t *testing.T) {
			resp := h.do(t, http.MethodPost, item.path, item.body, requestOptions{admin: true, headers: map[string]string{"Idempotency-Key": "acceptance-c2-server-side-001"}})
			gateWired(t, resp)
			if resp.Status != fixture.AllMode.ServerStatus || responseErrorCode(resp) != fixture.AllMode.ReasonCode {
				t.Fatalf("C2 服务端未统一拒绝：status=%d code=%s body=%s", resp.Status, responseErrorCode(resp), resp.Body)
			}
			requireNoStore(t, resp)
		})
	}
	capabilities := h.do(t, http.MethodGet, "/api/admin/conversations/capabilities", nil, requestOptions{admin: true})
	gateWired(t, capabilities)
	var body map[string]any
	decodeResponseJSON(t, capabilities, &body)
	all := mapField(t, body, "all")
	if enabled, ok := all["enabled"].(bool); !ok || enabled || all["reason_code"] != fixture.AllMode.ReasonCode {
		t.Errorf("C2 能力标志错误：%+v", all)
	}
}

func TestLivePreviewZeroDeleteAndProtection(t *testing.T) {
	h := newHarness(t)
	if h.upstream == nil {
		blocked(t, "外部候选未提供隔离上游删除观察器，不能用服务端自报 delete_calls=0 代替")
	}
	h.enableFeatures(t)
	if h.seedSyntheticLedger != nil {
		h.seedSyntheticLedger(t)
	}
	before := h.deleteCalls()
	preview := h.createPreview(t)
	if complete, ok := preview["complete"].(bool); !ok || !complete {
		t.Fatalf("合成完整台账预览 complete=%v", preview["complete"])
	}
	if calls, ok := numericField(preview, "delete_calls"); !ok || calls != 0 {
		t.Errorf("预览响应 delete_calls=%v", preview["delete_calls"])
	}
	if after := h.deleteCalls(); after != before {
		t.Fatalf("预览触发上游删除：before=%d after=%d", before, after)
	}
	for _, field := range []string{"candidates", "protected", "excluded"} {
		if _, present := preview[field]; !present {
			t.Errorf("预览缺少字段 %s", field)
		}
	}
}

func TestLiveJobIdempotencyCancelAndRetry(t *testing.T) {
	h := newHarness(t)
	if h.upstream == nil {
		blocked(t, "任务删除去重必须绑定隔离上游观察器")
	}
	h.enableFeatures(t)
	if h.seedSyntheticLedger != nil {
		h.seedSyntheticLedger(t)
	}
	preview := h.createPreview(t)
	candidates, ok := preview["candidates"].([]any)
	if !ok || len(candidates) == 0 {
		blocked(t, "隔离台账未形成可执行候选；需要受控 seed，不能把空预览当任务验收通过")
	}
	accountSet := make(map[string]bool)
	for _, raw := range candidates {
		candidate, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("候选格式错误：%+v", raw)
		}
		accountID, _ := candidate["account_id"].(string)
		if accountID == "" {
			t.Fatalf("候选缺少 account_id：%+v", candidate)
		}
		accountSet[accountID] = true
	}
	accounts := make([]string, 0, len(accountSet))
	for accountID := range accountSet {
		accounts = append(accounts, accountID)
	}
	previewID, _ := preview["preview_id"].(string)
	if previewID == "" {
		t.Fatalf("预览缺少 preview_id：%+v", preview)
	}
	createBody := map[string]any{
		"preview_id": previewID,
		"confirm": map[string]any{
			"mode": "gateway", "candidate_count": len(candidates), "account_ids": sortedStrings(accounts),
			"acknowledge": "DELETE_GATEWAY_CONVERSATIONS",
		},
	}
	idempotency := "acceptance-job-0000000001"
	first := h.do(t, http.MethodPost, "/api/admin/conversations/jobs", createBody, requestOptions{admin: true, headers: map[string]string{"Idempotency-Key": idempotency}})
	gateWired(t, first)
	if first.Status != http.StatusAccepted {
		t.Fatalf("创建任务 status=%d body=%s", first.Status, first.Body)
	}
	var firstBody map[string]any
	decodeResponseJSON(t, first, &firstBody)
	id := jobID(t, firstBody)
	// 幂等语义：重放同键同正文返回同一任务 202，不新建第二个任务；
	// 首个任务已异步派发新项（最多 1 个逻辑项被实际执行，重复派发不产生第二次同一会话删除）。
	firstDeleteCalls := h.deleteCalls()
	second := h.do(t, http.MethodPost, "/api/admin/conversations/jobs", createBody, requestOptions{admin: true, headers: map[string]string{"Idempotency-Key": idempotency}})
	if second.Status != http.StatusAccepted {
		t.Fatalf("重复创建 status=%d body=%s", second.Status, second.Body)
	}
	var secondBody map[string]any
	decodeResponseJSON(t, second, &secondBody)
	if jobID(t, secondBody) != id || h.deleteCalls() < firstDeleteCalls {
		t.Errorf("幂等重复创建产生新任务或回滚删除：first=%s second=%s deletes=%d/%d", id, jobID(t, secondBody), firstDeleteCalls, h.deleteCalls())
	}

	t.Run("同键不同正文", func(t *testing.T) {
		conflictBody := map[string]any{"preview_id": previewID, "confirm": map[string]any{
			"mode": "gateway", "candidate_count": len(candidates) + 1, "account_ids": sortedStrings(accounts), "acknowledge": "DELETE_GATEWAY_CONVERSATIONS",
		}}
		resp := h.do(t, http.MethodPost, "/api/admin/conversations/jobs", conflictBody, requestOptions{admin: true, headers: map[string]string{"Idempotency-Key": idempotency}})
		if resp.Status != http.StatusConflict || responseErrorCode(resp) != "ROBIN_CONVERSATION_IDEMPOTENCY_CONFLICT" {
			t.Errorf("幂等冲突：status=%d code=%s", resp.Status, responseErrorCode(resp))
		}
	})

	t.Run("取消且终态幂等", func(t *testing.T) {
		path := "/api/admin/conversations/jobs/" + id + "/cancel"
		resp := h.do(t, http.MethodPost, path, map[string]any{}, requestOptions{admin: true})
		if resp.Status != http.StatusAccepted && resp.Status != http.StatusOK {
			t.Fatalf("取消 status=%d body=%s", resp.Status, resp.Body)
		}
		again := h.do(t, http.MethodPost, path, map[string]any{}, requestOptions{admin: true})
		if again.Status != http.StatusOK && again.Status != http.StatusAccepted {
			t.Errorf("重复取消必须为终态 200 或推进中 202：status=%d body=%s", again.Status, again.Body)
		}
	})

	t.Run("重试仅失败子集", func(t *testing.T) {
		// 任务已篡改台账状态，新的预览/任务需要在独立隔离 harness 上验证，避免共享已执行任务。
		retryHarness := newHarness(t)
		if retryHarness.upstream == nil {
			blocked(t, "任务删除去重必须绑定隔离上游观察器")
		}
		retryHarness.enableFeatures(t)
		if retryHarness.seedSyntheticLedger != nil {
			retryHarness.seedSyntheticLedger(t)
		}
		retryPreview := retryHarness.createPreview(t)
		retryPreviewID, _ := retryPreview["preview_id"].(string)
		retryCandidatesRaw, _ := retryPreview["candidates"].([]any)
		if retryPreviewID == "" || len(retryCandidatesRaw) == 0 {
			blocked(t, "隔离台账未形成可执行候选；需要受控 seed，不能把空预览当任务验收通过")
		}
		retryAccountsSet := make(map[string]bool)
		for _, raw := range retryCandidatesRaw {
			if candidate, ok := raw.(map[string]any); ok {
				if accountID, _ := candidate["account_id"].(string); accountID != "" {
					retryAccountsSet[accountID] = true
				}
			}
		}
		retryAccounts := make([]string, 0, len(retryAccountsSet))
		for accountID := range retryAccountsSet {
			retryAccounts = append(retryAccounts, accountID)
		}
		retryCreateBody := map[string]any{
			"preview_id": retryPreviewID,
			"confirm": map[string]any{
				"mode": "gateway", "candidate_count": len(retryCandidatesRaw),
				"account_ids": sortedStrings(retryAccounts), "acknowledge": "DELETE_GATEWAY_CONVERSATIONS",
			},
		}
		retryIdempotency := idempotency + "-retry"
		created := retryHarness.do(t, http.MethodPost, "/api/admin/conversations/jobs", retryCreateBody, requestOptions{
			admin: true, headers: map[string]string{"Idempotency-Key": retryIdempotency},
		})
		if created.Status != http.StatusAccepted {
			t.Fatalf("重试测试任务创建 status=%d body=%s", created.Status, created.Body)
		}
		createdBody := map[string]any{}
		decodeResponseJSON(t, created, &createdBody)
		retryJobID := jobID(t, createdBody)
		job := retryHarness.do(t, http.MethodGet, "/api/admin/conversations/jobs/"+retryJobID, nil, requestOptions{admin: true})
		var jobBody map[string]any
		decodeResponseJSON(t, job, &jobBody)
		counts := jobBody
		if nested, ok := jobBody["counts"].(map[string]any); ok {
			counts = nested
		}
		retryable, _ := numericField(counts, "failed_retryable")
		resp := retryHarness.do(t, http.MethodPost, "/api/admin/conversations/jobs/"+retryJobID+"/retry", map[string]any{}, requestOptions{admin: true})
		if resp.Status != http.StatusCreated && resp.Status != http.StatusAccepted && resp.Status != http.StatusConflict {
			t.Fatalf("重试预览 status=%d body=%s", resp.Status, resp.Body)
		}
		if resp.Status == http.StatusConflict {
			// mock 上游删除恒 accepted，无失败项时 Retry 返回状态冲突是确定性行为；
			// “仅失败子集且范围不扩大”由 internal/conversations 单元测试覆盖。
			return
		}
		var retryResult map[string]any
		decodeResponseJSON(t, resp, &retryResult)
		retryCandidates, _ := retryResult["candidates"].([]any)
		if retryable > 0 && len(retryCandidates) != int(retryable) {
			t.Errorf("重试候选=%d，failed_retryable=%d", len(retryCandidates), int(retryable))
		}
	})
}

func TestLiveQuotaUnknownAndPartial(t *testing.T) {
	h := newHarness(t)
	h.enableFeatures(t)
	resp := h.do(t, http.MethodPost, "/api/admin/usage/quota/refresh", map[string]any{
		"account_ids": []string{"acc_demo_a", "acc_demo_b"}, "all_enabled": false,
	}, requestOptions{admin: true})
	gateWired(t, resp)
	if resp.Status != http.StatusOK {
		t.Fatalf("额度刷新 status=%d body=%s", resp.Status, resp.Body)
	}
	requireNoStore(t, resp)
	var report struct {
		Total   int  `json:"total"`
		Partial bool `json:"partial"`
		Results []struct {
			AccountID string          `json:"account_id"`
			Status    string          `json:"status"`
			Snapshot  any             `json:"snapshot"`
			Error     *stableErrorRef `json:"error"`
		} `json:"results"`
	}
	decodeResponseJSON(t, resp, &report)
	if report.Total != 2 || len(report.Results) != 2 || !report.Partial {
		t.Fatalf("部分额度刷新未保留分项：%+v", report)
	}
	for _, result := range report.Results {
		if result.AccountID != "acc_demo_a" && result.AccountID != "acc_demo_b" {
			t.Errorf("未知账号分项：%+v", result)
		}
		if result.Status == "error" && result.Error == nil {
			t.Errorf("失败分项缺少稳定 error.code：%+v", result)
		}
	}
}

type stableErrorRef struct {
	Code      string `json:"code"`
	Retryable bool   `json:"retryable"`
}

func TestLiveResourceWorkload(t *testing.T) {
	h := newHarness(t)
	h.enableFeatures(t)
	probe := h.do(t, http.MethodGet, "/v1/usage?days=7", nil, requestOptions{key: "alpha"})
	gateWired(t, probe)
	if probe.Status != http.StatusOK {
		t.Fatalf("资源负载探针 status=%d body=%s", probe.Status, probe.Body)
	}
	requests := envPositiveInt(t, "ROBIN_ACCEPTANCE_LOAD_REQUESTS", 200, 5000)
	concurrency := envPositiveInt(t, "ROBIN_ACCEPTANCE_LOAD_CONCURRENCY", 8, 32)
	beforeUsage := h.adminUsageRequests(t)
	var index atomic.Int64
	var workers sync.WaitGroup
	errors := make(chan error, requests)
	workers.Add(concurrency)
	for worker := 0; worker < concurrency; worker++ {
		go func() {
			defer workers.Done()
			for {
				i := int(index.Add(1)) - 1
				if i >= requests {
					return
				}
				paths := []string{"/v1/usage?days=7", "/v1/usage/history?days=7", "/v1/usage/quota"}
				path := paths[i%len(paths)]
				keys := []string{"alpha", "beta"}
				resp := h.do(t, http.MethodGet, path, nil, requestOptions{key: keys[i%len(keys)], recordMetric: true})
				validStatus := resp.Status == http.StatusOK
				if path == "/v1/usage/quota" && resp.Status == http.StatusServiceUnavailable && responseErrorCode(resp) == "ROBIN_QUOTA_UNAVAILABLE" {
					validStatus = true
				}
				if !validStatus {
					errors <- fmt.Errorf("第 %d 次 %s status=%d code=%s", i, path, resp.Status, responseErrorCode(resp))
				}
				if !strings.Contains(strings.ToLower(resp.Header.Get("Cache-Control")), "no-store") {
					errors <- fmt.Errorf("第 %d 次 %s 缺少 no-store", i, path)
				}
			}
		}()
	}
	workers.Wait()
	close(errors)
	for err := range errors {
		t.Error(err)
	}
	if after := h.adminUsageRequests(t); after != beforeUsage {
		t.Errorf("资源只读负载改变用量：before=%d after=%d", beforeUsage, after)
	}
	if os.Getenv("ROBIN_ACCEPTANCE_METRICS_FILE") == "" && os.Getenv("ROBIN_ACCEPTANCE_REQUIRE_RESOURCE_METRICS") == "1" {
		t.Fatal("资源验收要求 ROBIN_ACCEPTANCE_METRICS_FILE")
	}
	t.Logf("完成相同负载签名：TestLiveResourceWorkload requests=%d concurrency=%d", requests, concurrency)
}
