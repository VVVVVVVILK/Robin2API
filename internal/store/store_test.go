package store

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestStoreLifecycleAndPersistence(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, "secret-admin-pass")
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	if !s.VerifyAdminPassword("secret-admin-pass") {
		t.Fatal("VerifyAdminPassword failed for correct password")
	}
	if s.VerifyAdminPassword("wrong-pass") {
		t.Fatal("VerifyAdminPassword accepted wrong password")
	}

	keyRec, plain, err := s.CreateAPIKey("")
	if err != nil || keyRec.ID == "" || plain == "" {
		t.Fatalf("CreateAPIKey failed: %v", err)
	}
	if len(plain) < 4 || plain[:3] != "vk-" {
		t.Fatalf("expected vk- prefix, got %q", plain)
	}
	if keyRec.Name != "默认密钥" {
		t.Fatalf("expected default Chinese name 默认密钥, got %q", keyRec.Name)
	}
	if len(keyRec.CreatedAt) != 19 || keyRec.CreatedAt[10] != ' ' {
		t.Fatalf("expected local YYYY-MM-DD HH:mm:ss timestamp, got %q", keyRec.CreatedAt)
	}
	authed, ok := s.AuthenticateAPIKey(plain)
	if !ok || authed.ID != keyRec.ID {
		t.Fatalf("AuthenticateAPIKey failed: ok=%v, rec=%+v", ok, authed)
	}

	acc, err := s.UpsertAccount(&AccountRecord{
		Email:        "demo@example.com",
		Subject:      "sub_12345",
		Label:        "Demo Account",
		Enabled:      true,
		AccessToken:  "at_1",
		RefreshToken: "rt_1",
	})
	if err != nil || acc.ID == "" {
		t.Fatalf("UpsertAccount failed: %v", err)
	}

	// Re-open from disk and ensure persistence
	s2, err := Open(dir, "")
	if err != nil {
		t.Fatalf("Re-open failed: %v", err)
	}
	if _, ok := s2.AuthenticateAPIKey(plain); !ok {
		t.Fatal("API key did not persist across reload")
	}
	listed := s2.ListAPIKeys()
	if len(listed) != 1 || listed[0].Secret != plain {
		t.Fatalf("expected persisted key secret for local admin re-copy, got %+v", listed)
	}
	if err := s2.RevokeAPIKey(keyRec.ID); err != nil {
		t.Fatalf("RevokeAPIKey failed: %v", err)
	}
	if _, ok := s2.AuthenticateAPIKey(plain); ok {
		t.Fatal("revoked API key should be rejected")
	}
	views := s2.PublicAccounts()
	if len(views) != 1 || views[0].Email != "demo@example.com" {
		t.Fatalf("expected 1 persisted account, got %+v", views)
	}
}

func TestStoreLegacyStateBackwardCompatibility(t *testing.T) {
	dir := t.TempDir()
	// 模拟 v1.0.0 旧版 state.json（缺少 model_efforts、last_run_version、model_states、disabled_models）
	legacyJSON := `{
  "version": 1,
  "admin_password_salt": "abcd",
  "admin_password_hash": "efgh",
  "settings": {
    "host": "127.0.0.1",
    "port": 8787
  },
  "accounts": {
    "acc_old": {
      "id": "acc_old",
      "email": "pro-legacy@example.com",
      "subject": "sub_old",
      "label": "Old Pro",
      "enabled": true,
      "access_token": "at_old",
      "refresh_token": "rt_old",
      "subscription": {
        "source": "official",
        "rpc": "GetUserStatus",
        "status": "ok",
        "tier": "pro"
      }
    }
  },
  "api_keys": {
    "key_old": {
      "id": "key_old",
      "name": "旧密钥",
      "prefix": "vk-old",
      "hash": "hashval"
    }
  }
}`
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(legacyJSON), 0o600); err != nil {
		t.Fatalf("write legacy state.json: %v", err)
	}
	s, err := Open(dir, "")
	if err != nil {
		t.Fatalf("Open legacy state failed: %v", err)
	}
	acc, ok := s.GetAccount("acc_old")
	if !ok {
		t.Fatal("legacy account must be preserved")
	}
	if acc.Subscription.Tier != "pro" || acc.Subscription.Status != "ok" {
		t.Fatalf("legacy Pro subscription must not be clobbered: %+v", acc.Subscription)
	}
	if acc.ModelStates == nil {
		t.Fatal("legacy account ModelStates must be initialized non-nil")
	}
	if len(s.ListAPIKeys()) != 1 {
		t.Fatalf("legacy api_keys must be preserved, got %d", len(s.ListAPIKeys()))
	}
	if err := s.SetLastRunVersion("1.2.1"); err != nil {
		t.Fatalf("SetLastRunVersion: %v", err)
	}
	if s.LastRunVersion() != "1.2.1" {
		t.Fatalf("expected LastRunVersion=1.2.1, got %q", s.LastRunVersion())
	}
}

func TestStoreOpenHealsLegacyRejectedModelStates(t *testing.T) {
	dir := t.TempDir()
	dirtyJSON := `{
  "version": 1,
  "admin_password_salt": "abcd",
  "admin_password_hash": "efgh",
  "settings": { "host": "127.0.0.1", "port": 8787 },
  "accounts": {
    "acc_pro_dirty": {
      "id": "acc_pro_dirty",
      "email": "pro@example.com",
      "subject": "sub_pro_dirty",
      "enabled": true,
      "access_token": "at_1",
      "refresh_token": "rt_1",
      "subscription": {
        "source": "official",
        "rpc": "GetUserStatus",
        "status": "ok",
        "tier": "pro"
      },
      "model_states": {
        "gemini-neon": { "state": "rejected", "error_code": "ROBIN_UPSTREAM_PRECONDITION" },
        "gemini-hydrogen": { "state": "verified", "mode": 1 }
      }
    }
  },
  "api_keys": {}
}`
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(dirtyJSON), 0o600); err != nil {
		t.Fatalf("write dirty state.json: %v", err)
	}
	s, err := Open(dir, "")
	if err != nil {
		t.Fatalf("Open dirty state: %v", err)
	}
	acc, ok := s.GetAccount("acc_pro_dirty")
	if !ok {
		t.Fatal("missing account after Open")
	}
	if _, hasRejected := acc.ModelStates["gemini-neon"]; hasRejected {
		t.Fatalf("expected stale rejected state to be auto-cleaned, still present: %+v", acc.ModelStates)
	}
	if ms, ok := acc.ModelStates["gemini-hydrogen"]; !ok || ms.State != "verified" {
		t.Fatalf("expected verified state to be preserved, got %+v", acc.ModelStates)
	}
	if acc.Subscription.ConfirmedTier() != "pro" {
		t.Fatalf("expected Pro subscription intact, got %+v", acc.Subscription)
	}
	// 再次重新打开确认自愈结果已持久化落盘
	s2, err := Open(dir, "")
	if err != nil {
		t.Fatalf("Re-open healed state: %v", err)
	}
	acc2, _ := s2.GetAccount("acc_pro_dirty")
	if _, hasRejected := acc2.ModelStates["gemini-neon"]; hasRejected {
		t.Fatalf("healed state did not persist across reload: %+v", acc2.ModelStates)
	}
}

func TestUpdateSettingsNoopAfterNormalizationDoesNotWriteOrAudit(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, "admin-pass-123")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	statePath := filepath.Join(dir, "state.json")
	rawBefore, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("ReadFile state.json: %v", err)
	}
	auditBefore := len(s.AuditEvents())

	// 模拟重复启动时传入越界/无效环境变量值，归一化后与当前默认值等价，不应写盘或刷 audit_log
	for i := 0; i < 3; i++ {
		cfg, err := s.UpdateSettings(func(cfg *Settings) error {
			cfg.QueueWaitMs = 50            // < 100ms -> 归一化为 0
			cfg.QueueMaxPending = 999       // > 32 -> 归一化为默认 16
			cfg.PostTextIdleGraceMs = 500   // < 3000ms -> 归一化为默认 30000
			cfg.DowngradeBackoffRetries = 9 // > 2 -> 归一化为 0
			cfg.LogLevel = "INVALID_LEVEL"  // 非法值 -> 归一化为 info
			return nil
		})
		if err != nil {
			t.Fatalf("UpdateSettings noop #%d: %v", i, err)
		}
		if cfg.QueueWaitMs != 0 || cfg.PostTextIdleGraceMs != 30000 || cfg.LogLevel != "info" {
			t.Fatalf("unexpected normalized settings: %+v", cfg)
		}
	}
	if got := len(s.AuditEvents()); got != auditBefore {
		t.Fatalf("normalized noop UpdateSettings must not append audit_log: before=%d after=%d", auditBefore, got)
	}
	rawAfterNoop, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("ReadFile state.json after noop: %v", err)
	}
	if string(rawAfterNoop) != string(rawBefore) {
		t.Fatalf("normalized noop UpdateSettings unexpectedly rewrote state.json")
	}

	// 实质性变更应正常写盘并记录 1 条 settings.updated 审计事件
	updated, err := s.UpdateSettings(func(cfg *Settings) error {
		cfg.MaxConcurrent = 24
		return nil
	})
	if err != nil {
		t.Fatalf("UpdateSettings real change: %v", err)
	}
	if updated.MaxConcurrent != 24 {
		t.Fatalf("expected MaxConcurrent=24, got %d", updated.MaxConcurrent)
	}
	if got := len(s.AuditEvents()); got != auditBefore+1 {
		t.Fatalf("expected audit_log to grow by 1, before=%d after=%d", auditBefore, got)
	}
}

func TestUpdateAccountIfChangedAtomicRollbackAndAPIKeySecretPreserved(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, "admin-pass-123")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	acc, err := s.UpsertAccount(&AccountRecord{
		ID:           "acc_atomic_1",
		Email:        "atomic@example.test",
		Enabled:      true,
		AccessToken:  "tok-1",
		RefreshToken: "rt-1",
		Label:        "initial-label",
	})
	if err != nil {
		t.Fatalf("UpsertAccount: %v", err)
	}
	statePath := filepath.Join(dir, "state.json")
	rawBefore, _ := os.ReadFile(statePath)

	// 1. UpdateAccountIfChanged 返回 changed=false 时不写盘
	_, changed, err := s.UpdateAccountIfChanged(acc.ID, func(a *AccountRecord) (bool, error) {
		return false, nil
	})
	if err != nil || changed {
		t.Fatalf("expected changed=false err=nil, got changed=%v err=%v", changed, err)
	}
	rawAfterNoop, _ := os.ReadFile(statePath)
	if string(rawAfterNoop) != string(rawBefore) {
		t.Fatal("UpdateAccountIfChanged(false) unexpectedly rewrote state.json")
	}

	// 2. 注入写盘失败：commitLocked 失败后内存状态必须保持旧值不分裂
	s.SetWriteFailureForTest(func(string, []byte, os.FileMode) error {
		return errors.New("simulated disk full")
	})
	_, changed, err = s.UpdateAccountIfChanged(acc.ID, func(a *AccountRecord) (bool, error) {
		a.Label = "should-rollback"
		return true, nil
	})
	if err == nil || changed {
		t.Fatalf("expected write error and changed=false, got changed=%v err=%v", changed, err)
	}
	gotAcc, _ := s.GetAccount(acc.ID)
	if gotAcc.Label != "initial-label" {
		t.Fatalf("in-memory account mutated despite failed commit: label=%q", gotAcc.Label)
	}

	// 恢复正常写盘，确认 API Key 创建仍完整保留 Secret（一键复制功能不被破坏）
	s.SetWriteFailureForTest(nil)
	rec, plain, err := s.CreateAPIKey("copy-check")
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	if rec.Secret != plain || plain == "" {
		t.Fatalf("expected APIKeyRecord.Secret to preserve plaintext for copy button, got secret=%q plain=%q", rec.Secret, plain)
	}
	keys := s.ListAPIKeys()
	if len(keys) != 1 || keys[0].Secret != plain {
		t.Fatalf("ListAPIKeys lost Secret field: %+v", keys)
	}
}
